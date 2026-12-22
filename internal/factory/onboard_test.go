package factory

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func onboardFixture(t *testing.T) (string, string, Deps) {
	t.Helper()
	team, _, deps, _ := setupFixture(t)
	workspace := filepath.Join(filepath.Dir(team), "product")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, relative := range []string{"github/examples/provider.json", "slack/manifests/example.json"} {
		data, err := os.ReadFile(filepath.Join("../..", relative))
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(deps.FactoryRoot, relative)
		if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(dest, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, deps, []string{"setup", team, "--github-org=example", "--slack-workspace=T123", "--slack-channel=C123"}, 0, "Wrote factory.json with upstream revision "+setupTestPin+"\n", "")
	runner := deps.Runner
	deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "git" && args[1] == workspace {
			switch args[2] {
			case "rev-parse":
				return []byte(workspace), nil
			case "remote":
				return []byte("git@GitHub.com:EXAMPLE/service.git"), nil
			}
		}
		if program == "git" && args[1] == deps.FactoryRoot {
			switch args[2] {
			case "rev-parse":
				return []byte(setupTestPin), nil
			case "ls-tree":
				return []byte("LOOPS.md\nNORMS.md\n"), nil
			case "show":
				return []byte("Test context\n"), nil
			}
		}
		return runner.Run(ctx, program, args, options)
	})
	return team, workspace, deps
}

func TestOnboardPlanReadOnly(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	var out, stderr bytes.Buffer
	args := []string{"onboard", "--repo=service", team, "builder", "--workspace", workspace}
	if code := Run(context.Background(), args, nil, &out, &stderr, deps); code != 0 || stderr.Len() != 0 {
		t.Fatalf("plan failed with code %d, %s", code, stderr.String())
	}
	p := struct {
		Name, Role, Runtime, Repository, SlackChannel, GitHubRegistration string
		SlackManifest                                                     struct {
			Features struct {
				BotUser struct {
					DisplayName string `json:"display_name"`
				} `json:"bot_user"`
			}
		}
	}{}
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	registration, err := url.Parse(p.GitHubRegistration)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "builder" || p.Role != "engineer" || p.Runtime != "codex" || p.Repository != "example/service" || p.SlackChannel != "C123" ||
		registration.Path != "/organizations/example/settings/apps/new" || registration.Query().Get("contents") != "write" ||
		registration.Query().Has("metadata") || p.SlackManifest.Features.BotUser.DisplayName != "builder" {
		t.Fatalf("unexpected plan %s", out.String())
	}
	if _, err = os.Stat(filepath.Join(team, "team", "agents.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("plan wrote inventory")
	}
	runCLI(t, deps, append(slices.Clone(args), "--repo=wrong"), 1, "", "factory: The workspace origin must match the requested repository.\n")
	runCLI(t, deps, append(slices.Clone(args), "--apply"), 1, "", "factory: Missing apply options --credentials-dir, --slack-app-token-file, --slack-bot-token-file, --slack-bot-user\n")
}

type onboardTransport func(*http.Request) (*http.Response, error)

func (f onboardTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestOnboardRetryAndJournalIdentity(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	creds := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(creds, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := (Service{FactoryRoot: deps.FactoryRoot, Runner: deps.Runner}).Plan(context.Background(), team, "builder", PlanInput{Repo: "service", Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(creds, "app.pem")
	appFile, botFile := filepath.Join(creds, "app.txt"), filepath.Join(creds, "bot.txt")
	tokens := map[string]string{"SLACK_APP_TOKEN": "xapp-test", "SLACK_BOT_TOKEN": "xoxb-test"}
	for path, data := range map[string][]byte{keyFile: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		appFile: []byte(tokens["SLACK_APP_TOKEN"]), botFile: []byte(tokens["SLACK_BOT_TOKEN"])} {
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	deps.Clock = func() time.Time { return now }
	grants, _ := json.Marshal(p.Permissions)
	unexpectedGrants := true
	slackWorkspace := "T999"
	deps.HTTPClient = &http.Client{Transport: onboardTransport(func(r *http.Request) (*http.Response, error) {
		var payload string
		switch r.URL.Path {
		case "/api/auth.test":
			payload = fmt.Sprintf(`{"ok":true,"team_id":%q,"bot_id":"B123","user_id":"U123"}`, slackWorkspace)
		case "/api/conversations.history", "/api/apps.connections.open":
			payload = `{"ok":true}`
		case "/repos/example/service/installation":
			payload = `{"app_id":5,"id":6}`
		case "/app":
			payload = `{"id":5,"slug":"example-builder"}`
		case "/app/installations/6":
			payload = `{"id":6,"app_id":5,"app_slug":"example-builder","repository_selection":"selected","suspended_at":null,"account":{"type":"Organization","login":"example"}}`
		case "/app/installations/6/access_tokens":
			permissions := string(grants)
			if unexpectedGrants {
				permissions = `{"metadata":"read","administration":"write"}`
			}
			payload = fmt.Sprintf(`{"token":"ghs_testInstallationToken","expires_at":%q,"permissions":%s}`, now.Add(time.Hour).Format(time.RFC3339), permissions)
		case "/installation/repositories":
			payload = `{"total_count":1,"repositories":[{"full_name":"example/service"}]}`
		default:
			t.Fatalf("unexpected API endpoint %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})}
	sandboxID := ""
	creates := 0
	guestFails := true
	runner := deps.Runner
	deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "git" {
			return runner.Run(ctx, program, args, options)
		}
		if program != "sbx" {
			t.Fatalf("unexpected command %s", program)
		}
		for _, arg := range args {
			for _, token := range tokens {
				if strings.Contains(arg, token) {
					t.Fatal("token in command arguments")
				}
			}
		}
		switch args[0] {
		case "ls":
			if sandboxID == "" {
				return []byte("[]"), nil
			}
			return fmt.Appendf(nil, `[{"name":"builder","id":%q}]`, sandboxID), nil
		case "env":
			creates++
			sandboxID = "sandbox-original"
			if options.Timeout != 900*time.Second {
				t.Fatalf("unexpected creation deadline %v", options.Timeout)
			}
		case "secret":
			switch args[1] {
			case "ls":
				return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-bot"}]}`), nil
			case "set-custom":
				data, err := io.ReadAll(options.Stdin)
				if err != nil || string(data) != tokens[args[len(args)-2]] {
					t.Fatal("missing private stdin binding")
				}
			}
		case "exec":
			if guestFails && slices.Contains(args, "factory-slack-verify") {
				return nil, errors.New("private guest output")
			}
		}
		return nil, nil
	})
	args := []string{"onboard", team, "builder", "--repo=service", "--workspace", workspace, "--apply", "--app-id=5", "--key", keyFile,
		"--credentials-dir", creds, "--slack-app-token-file", appFile, "--slack-bot-token-file", botFile, "--slack-bot-user=U123"}
	runCLI(t, deps, args, 1, "", "factory: Slack bot identity or workspace mismatch.\n")
	if creates != 0 {
		t.Fatal("sandbox created before Slack identity verification")
	}
	slackWorkspace = "T123"
	runCLI(t, deps, args, 1, "", "factory: token permission mismatch\n")
	if creates != 0 {
		t.Fatal("sandbox created before host grant verification")
	}
	unexpectedGrants = false
	runCLI(t, deps, args, 1, "", "factory: Slack bot verification failed inside the sandbox. Check the scoped binding and effective Slack identity.\n")
	inventory := filepath.Join(team, "team", "agents.json")
	if _, err = os.Stat(inventory); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed verification wrote inventory")
	}
	sandboxID = "replacement"
	runCLI(t, deps, args, 1, "", "factory: Sandbox identity differs from the journal. Verify and reconcile it before retrying.\n")
	legacyPath := filepath.Join(creds, "builder", "github")
	if err = os.WriteFile(filepath.Join(legacyPath, "provider"), []byte("#!/bin/sh\nexec /usr/bin/env -i /usr/local/bin/node "+filepath.Join(legacyPath, "provider.mjs")+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(legacyPath, "provider.mjs"), []byte("// Legacy provider fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	journalPath := filepath.Join(creds, "builder", "enrollment.json")
	var journal map[string]any
	if err = readEnrollmentJSON(journalPath, &journal); err != nil {
		t.Fatal(err)
	}
	if err = writeEnrollmentJSON(journalPath, journal); err != nil {
		t.Fatal(err)
	}
	sandboxID = "sandbox-original"
	guestFails = false
	runCLI(t, deps, args, 0, "Verified GitHub and Slack in builder and wrote team/agents.json.\n", "")
	if creates != 1 {
		t.Fatalf("sandbox created %d times", creates)
	}
	var records map[string]EnrollmentRecord
	if err = readEnrollmentJSON(inventory, &records); err != nil || records["builder"].SandboxID != "sandbox-original" {
		t.Fatalf("invalid inventory %v, %v", records, err)
	}
	for _, relative := range []string{"builder/enrollment.json", "builder/github/provider", "builder/github-native/olympus", "builder/github-native/app.pem"} {
		info, err := os.Stat(filepath.Join(creds, relative))
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("private artifact %s mode: %v, %v", relative, info, err)
		}
	}
}

func TestOnboardReadsSavedGitHubCredentials(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	plan, err := (Service{FactoryRoot: deps.FactoryRoot, Runner: deps.Runner}).Plan(context.Background(), team, "builder", PlanInput{Repo: "service", Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	if err = os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	saved, err := GitHubCredentials(plan, credentials)
	if err != nil || saved != (SavedGitHubCredentials{}) {
		t.Fatalf("missing metadata = %+v, %v", saved, err)
	}
	state := filepath.Join(credentials, "builder-apps")
	file := filepath.Join(state, "github.json")
	data := []byte(`{"appId":5,"slug":"example-builder","repository":"example/service","extension":true}`)
	if err = os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err = GitHubCredentials(plan, credentials)
	if err != nil || saved.AppID != 5 || saved.Key != filepath.Join(state, "github.pem") {
		t.Fatalf("saved credentials = %+v, %v", saved, err)
	}
	if err = os.Chmod(file, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err = GitHubCredentials(plan, credentials); err == nil || err.Error() != "file must be owner-only" {
		t.Fatalf("public state error = %v", err)
	}
	if err = os.Rename(file, file+".real"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(file+".real", file); err != nil {
		t.Fatal(err)
	}
	if _, err = GitHubCredentials(plan, credentials); err == nil {
		t.Fatal("symlinked credentials metadata accepted")
	}
}

func TestOnboardRejectsCredentialsInMountedAncestors(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	plan := EnrollmentPlan{Root: team, Workspace: workspace, FactoryRoot: deps.FactoryRoot, Name: "builder"}
	for _, base := range plan.mounts() {
		dir := filepath.Join(base, "MixedCaseCredentials")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, "test.pem")
		if err := os.WriteFile(key, []byte("synthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := PrivateCredentialDirectory(dir, plan); err == nil {
			t.Fatalf("accepted directory in mount %s", base)
		}
		if _, err := PrivateInput(key, plan.mounts()); err == nil {
			t.Fatalf("accepted file in mount %s", base)
		}
		if outsideMounts(filepath.Join(dir, "missing", "test.pem"), plan.mounts()) {
			t.Fatalf("accepted missing destination in mount %s", base)
		}
	}
}

func TestOnboardRejectsCaseAliasIntoMount(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	plan := EnrollmentPlan{Root: team, Workspace: workspace, FactoryRoot: deps.FactoryRoot, Name: "builder"}
	// Start with non-overlapping lexical spellings so a prefix check cannot
	// identify the alias even when both names address the same directory.
	mounted := filepath.Join(team, "MountedCheckout")
	if err := os.Mkdir(mounted, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(team, "mountedcheckout")
	mountedInfo, err := os.Stat(mounted)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Stat(alias)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("filesystem is case-sensitive")
	}
	if err != nil || !os.SameFile(mountedInfo, aliasInfo) {
		t.Fatalf("case alias fixture: %v", err)
	}
	plan.Root = mounted
	dir := filepath.Join(alias, "Private")
	if err = os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "synthetic.pem")
	if err = os.WriteFile(key, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = PrivateCredentialDirectory(dir, plan); err == nil {
		t.Fatal("accepted credentials through case alias")
	}
	if _, err = PrivateInput(key, plan.mounts()); err == nil {
		t.Fatal("accepted private file through case alias")
	}
	if outsideMounts(filepath.Join(dir, "not-created", "synthetic.pem"), plan.mounts()) {
		t.Fatal("accepted missing destination through case alias")
	}
}

func TestOnboardRejectsMountedTargetOfPrivateSymlink(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	plan := EnrollmentPlan{Root: team, Workspace: workspace, FactoryRoot: deps.FactoryRoot, Name: "builder"}
	private := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(workspace, "missing"), filepath.Join(private, "builder-sandbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteSandboxEnvironment(plan, private); err == nil {
		t.Fatal("accepted dangling symlink for private state")
	}
	if _, err := os.Stat(filepath.Join(workspace, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created target inside mount: %v", err)
	}
}

func TestSandboxTemplateCLI(t *testing.T) {
	team, workspace, deps := onboardFixture(t)
	state := filepath.Join(filepath.Dir(team), "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	template := filepath.Join(state, "builder-sandbox", "sbxenv.yaml")
	runCLI(t, deps, []string{"sandbox-template", team, "builder", "--repo", "service",
		"--workspace", workspace, "--runtime", "codex", "--github-app", "example-builder",
		"--credentials-dir", state}, 0, template+"\n", "")
	var env struct {
		Name, Agent, Workspace string
		Env                    map[string]string
	}
	if err := readEnrollmentJSON(template, &env); err != nil {
		t.Fatal(err)
	}
	if env.Name != "builder" || env.Agent != "codex" || env.Workspace != workspace ||
		env.Env["FACTORY_SLACK_CHANNEL"] != "C123" || env.Env["FACTORY_ROLE"] != "engineer" {
		t.Fatalf("unexpected template: %+v", env)
	}
}
