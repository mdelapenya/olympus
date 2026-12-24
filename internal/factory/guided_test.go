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
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProvisionDotenv(t *testing.T) {
	input := "# comment\r\nexport A = first\r\nA=second # comment\n" +
		"B='a#b\r\nc'\nC=\"a\\nb\\tc\" trailing\nD=\x60a\nb\x60\n" +
		"E=$(command)\nF=\nG=\"$HOME\"\nH=value # final"
	want := map[string]string{
		"A": "second", "B": "a#b\nc", "C": "a\nb\\tc", "D": "a\nb", "E": "$(command)",
		"F": "", "G": "$HOME", "H": "value # final",
	}
	if got := parseProvisionEnv(input); !maps.Equal(got, want) {
		t.Fatalf("parsed %+v, want %+v", got, want)
	}
}

func TestProvisionCLI(t *testing.T) {
	var help bytes.Buffer
	if code := Run(context.Background(), []string{"help"}, nil, &help, io.Discard, Deps{}); code != 0 ||
		!strings.Contains(help.String(), "\n  provision TEAM NAME --env-file FILE\n") {
		t.Fatalf("help exit %d: %s", code, &help)
	}
	runCLI(t, Deps{}, []string{"provision", "team", "builder", "--env-file="}, 1, "", "factory: Missing options --env-file\n")
	runCLI(t, Deps{}, []string{"provision", "team", "builder", "--apply"}, 1, "", "factory: "+unknownOption("--apply").Error()+"\n")
	runCLI(t, Deps{}, []string{"provision", "--", "team", "builder", "--env-file=file"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	unconfigured, _, unconfiguredDeps, _ := setupFixture(t)
	runtimeFile := filepath.Join(filepath.Dir(unconfigured), "empty-runtime.env")
	if err := os.WriteFile(runtimeFile, []byte("FACTORY_RUNTIME=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, unconfiguredDeps, []string{"provision", unconfigured, "builder", "--env-file", runtimeFile}, 1, "",
		"factory: Choose a coding agent in the env file: FACTORY_RUNTIME=codex or FACTORY_RUNTIME=claude.\n")
	if _, err := os.Stat(filepath.Join(unconfigured, "factory.json")); !os.IsNotExist(err) {
		t.Fatal("missing runtime must leave team configuration unwritten")
	}
	team, workspace, deps := onboardFixture(t)
	file := filepath.Join(team, "enrollment.env")
	env := fmt.Sprintf("FACTORY_RUNTIME=codex\nFACTORY_GITHUB_OWNER=example\nFACTORY_REPO=service\nFACTORY_WORKSPACE=%q\nFACTORY_CREDENTIALS_DIR=/unused\nFACTORY_SLACK_WORKSPACE=T123\n", workspace)
	if err := os.WriteFile(file, []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"provision", team, "--env-file=" + file, "builder"}
	runCLI(t, deps, args, 1, "", "factory: file must be owner-only\n")
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 1, "", "factory: Keep all private inputs outside sandbox workspaces.\n")
}

func TestGuidedProvisionPausesResumesAndVerifies(t *testing.T) {
	t.Run("organization", func(t *testing.T) { testGuidedProvision(t, "Organization") })
	t.Run("personal", func(t *testing.T) { testGuidedProvision(t, "User") })
}

func testGuidedProvision(t *testing.T, accountType string) {
	team, workspace, deps := onboardFixture(t)
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	state := filepath.Join(credentials, "builder-apps")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(state, "github.pem"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	write(filepath.Join(state, "github.json"), []byte(`{"appId":5,"slug":"example-builder","repository":"example/service"}`))
	file := filepath.Join(credentials, "enrollment.env")
	base := fmt.Sprintf("FACTORY_RUNTIME=codex\nFACTORY_GITHUB_OWNER=example\nFACTORY_REPO=service\nFACTORY_WORKSPACE='%s'\nFACTORY_CREDENTIALS_DIR='%s'\nFACTORY_SLACK_WORKSPACE=T123\n", workspace, credentials)
	write(file, []byte(base))
	p, err := (Service{FactoryRoot: deps.FactoryRoot, Runner: deps.Runner}).Plan(context.Background(), team, "builder", PlanInput{Repo: "service", Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	deps.Clock = func() time.Time { return now }
	grants, _ := json.Marshal(p.Permissions)
	installed := false
	calls := 0
	deps.HTTPClient = &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		status, body := 200, `{"ok":true}`
		switch req.URL.Path {
		case "/users/example":
			if req.Method != "GET" || req.Header.Values("Authorization") != nil {
				t.Fatal("owner lookup must be a public GET")
			}
			body = `{"login":"Example","type":"` + accountType + `"}`
		case "/repos/example/service/installation":
			body = `{"app_id":5,"id":6}`
			if !installed {
				status = 404
			}
		case "/api/apps.manifest.create":
			body = `{"ok":true,"app_id":"A123"}`
		case "/api/auth.test":
			if req.Header.Get("Authorization") != "Bearer xoxb-test" {
				t.Fatal("bot identity lookup used the wrong token")
			}
			body = `{"ok":true,"team_id":"T123","bot_id":"B123","user_id":"U123"}`
		case "/api/conversations.history", "/api/apps.connections.open":
		case "/app":
			body = `{"id":5,"slug":"example-builder"}`
		case "/app/installations/6":
			body = `{"id":6,"app_id":5,"app_slug":"example-builder","repository_selection":"selected","suspended_at":null,"account":{"type":"` + accountType + `","login":"example"}}`
		case "/app/installations/6/access_tokens":
			body = fmt.Sprintf(`{"token":"ghs_testInstallationToken","expires_at":%q,"permissions":%s}`, now.Add(time.Hour).Format(time.RFC3339), grants)
		case "/installation/repositories":
			body = `{"total_count":1,"repositories":[{"full_name":"example/service"}]}`
		default:
			t.Fatalf("unexpected API endpoint %s", req.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	runner := deps.Runner
	creates := 0
	var attemptTemplate string
	deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program == "git" {
			return runner.Run(ctx, program, args, options)
		}
		if program != "sbx" {
			t.Fatalf("unexpected command %s", program)
		}
		switch args[0] {
		case "ls":
			if creates == 0 {
				return []byte("[]"), nil
			}
			return []byte(`[{"name":"builder","id":"sandbox-original"}]`), nil
		case "env":
			attemptTemplate = args[len(args)-1]
			// Interleave a competing preview write after Enroll has handed
			// the file path to sbx and before the fake sbx reads it.
			replacement := p
			replacement.Runtime = "claude"
			replacement.Workspace = filepath.Join(filepath.Dir(workspace), "other-product")
			if err := os.Mkdir(replacement.Workspace, 0o700); err != nil {
				t.Fatal(err)
			}
			preview, err := WriteSandboxEnvironment(replacement, credentials)
			if err != nil {
				t.Fatal(err)
			}
			if attemptTemplate == preview || filepath.Dir(attemptTemplate) != filepath.Dir(preview) {
				t.Fatalf("creation template %q must be separate from preview %q and share its directory", attemptTemplate, preview)
			}
			var received struct{ Agent, Workspace string }
			if err := readEnrollmentJSON(attemptTemplate, &received); err != nil || received.Agent != "codex" || received.Workspace != workspace {
				t.Fatalf("creation read the wrong template: %+v (%v)", received, err)
			}
			creates++
		case "secret":
			if args[1] == "ls" {
				return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-bot"}]}`), nil
			}
		case "exec", "policy":
		default:
			t.Fatalf("unexpected sandbox arguments %q", args)
		}
		return nil, nil
	})
	args := []string{"provision", team, "--env-file", file, "builder"}
	template := "Sandbox template: " + filepath.Join(credentials, "builder-sandbox", "sbxenv.yaml") + "\n"
	const retry = "Run the same provision command again after completing these steps.\n"
	runCLI(t, deps, args, 0, template+
		"Install the GitHub App on only example/service at https://github.com/apps/example-builder/installations/new\n"+
		"Generate a token under Your App Configuration Tokens at https://api.slack.com/apps. Save it in a mode-600 file and set SLACK_CONFIG_TOKEN_FILE.\n"+retry, "")
	inventory := filepath.Join(team, "team", "agents.json")
	if _, err := os.Stat(inventory); !errors.Is(err, os.ErrNotExist) || creates != 0 {
		t.Fatal("pending approval should leave the sandbox and inventory untouched")
	}
	config, app, bot := filepath.Join(credentials, "config"), filepath.Join(credentials, "app"), filepath.Join(credentials, "bot")
	write(config, []byte("config-token"))
	write(app, []byte("xapp-test"))
	write(bot, []byte("xoxb-test"))
	installed = true
	withConfig := base + "SLACK_CONFIG_TOKEN_FILE=" + config + "\n"
	write(file, []byte(withConfig))
	runCLI(t, deps, args, 0, template+
		"Install the Slack App in your workspace at https://api.slack.com/apps/A123\n"+
		"Create an App-Level Token with connections:write in Basic Information. Set SLACK_APP_TOKEN_FILE and SLACK_BOT_TOKEN_FILE to private mode-600 files.\n"+
		"Invite the bot to the channel and set FACTORY_SLACK_CHANNEL to that channel ID.\n"+retry, "")
	write(file, []byte(base+"FACTORY_SLACK_CHANNEL=C123\nSLACK_APP_TOKEN_FILE="+app+"\nSLACK_BOT_TOKEN_FILE="+bot+"\n"))
	if accountType == "User" {
		// Missing startup instructions must surface as a repairable readiness failure after
		// enrollment, without creating the sandbox again on retry.
		canonical := []string{"agent", "provision", "builder", "--team", team, "--env-file", file}
		var out, diag bytes.Buffer
		if status := RunCanonical(context.Background(), canonical, nil, &out, &diag, deps); status != 1 || !strings.Contains(diag.String(), "olympus agent prepare builder") {
			t.Fatalf("expected repair guidance after enrollment: %d %s", status, diag.String())
		}
		kit := filepath.Join(deps.FactoryRoot, "kits", "team-context")
		if err := os.MkdirAll(kit, 0700); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(kit, "olympus-agent"), []byte("kit"))
		if err := os.Chmod(filepath.Join(kit, "olympus-agent"), 0700); err != nil {
			t.Fatal(err)
		}
		initial := deps.Runner
		deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
			if program == "sbx" && args[0] == "exec" {
				for _, arg := range args {
					switch arg {
					case "olympus-identity", "olympus-automation":
						return []byte("ready"), nil
					case "olympus-install":
						return []byte("installed"), nil
					}
				}
			}
			return initial.Run(ctx, program, args, opts)
		})
		diag.Reset()
		out.Reset()
		if status := RunCanonical(context.Background(), canonical, nil, &out, &diag, deps); status != 0 || !strings.Contains(out.String(), "Slack and GitHub watchers verified") {
			t.Fatalf("repair failed: %d %s", status, diag.String())
		}
	} else {
		runCLI(t, deps, args, 0, template+"Verified GitHub and Slack in builder (codex) and wrote team/agents.json. Use factory run to attach.\n", "")
	}
	before := calls
	runCLI(t, deps, args, 0, template+"Enrollment is complete and verified. Use factory run to attach to the sandbox.\n", "")
	if _, err := readEnrollmentFile(attemptTemplate, true); err != nil {
		t.Fatalf("sandbox creation file must stay private and available after enrollment: %v", err)
	}
	if creates != 1 || calls != before {
		t.Fatalf("unexpected work after enrollment: %d creations, %d extra API calls", creates, calls-before)
	}
	var records map[string]EnrollmentRecord
	if err := readEnrollmentJSON(inventory, &records); err != nil || records["builder"].SlackBotUser != "U123" {
		t.Fatalf("unexpected inventory %v (%v)", records, err)
	}
	write(file, []byte(strings.Replace(base, "codex", "claude", 1)))
	runCLI(t, deps, args, 1, "", "factory: The engineer is already enrolled with the codex runtime.\n")
}

func TestOwnerLookupRejectsUnverifiedAccounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"not found", 404, "{}"},
		{"rate limited", 403, "{}"},
		{"wrong login", 200, `{"login":"another","type":"Organization"}`},
		{"unsupported type", 200, `{"login":"example","type":"Bot"}`},
		{"missing type", 200, `{"login":"example"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Service{HTTPClient: &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}}
			if _, err := s.personalOwner(context.Background(), "example"); err == nil || !strings.Contains(err.Error(), "FACTORY_GITHUB_OWNER") {
				t.Fatalf("expected owner lookup failure, got %v", err)
			}
		})
	}
}
