package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"
)

type EnrollInput struct {
	CredentialsDir, Key, SlackAppTokenFile, SlackBotTokenFile, SlackBotUser string
	AppID, InstallationID                                                   int64
}

type EnrollmentRecord struct {
	Host         string `json:"host,omitempty"`
	Role         string `json:"role"`
	Runtime      string `json:"runtime"`
	Sandbox      string `json:"sandbox,omitempty"`
	SandboxID    string `json:"sandboxId,omitempty"`
	Repository   string `json:"repository"`
	GitHubApp    string `json:"githubApp"`
	SlackBotUser string `json:"slackBotUser"`
}

type enrollmentSignature struct {
	Root           string       `json:"root"`
	Workspace      string       `json:"workspace"`
	Role           string       `json:"role"`
	Runtime        string       `json:"runtime"`
	Config         GitHubConfig `json:"config"`
	SlackWorkspace string       `json:"slackWorkspace"`
	SlackChannel   string       `json:"slackChannel"`
	SlackBotUser   string       `json:"slackBotUser"`
}

type enrollmentJournal struct {
	Signature enrollmentSignature `json:"signature"`
	SandboxID string              `json:"sandboxId,omitempty"`
}

var slackAppSecret = regexp.MustCompile(`^xapp-[A-Za-z0-9-]+$`)
var slackBotSecret = regexp.MustCompile(`^xoxb-[A-Za-z0-9-]+$`)

func (s Service) Enroll(ctx context.Context, p EnrollmentPlan, input EnrollInput) (EnrollmentRecord, error) {
	var record EnrollmentRecord
	credentials, err := PrivateCredentialDirectory(input.CredentialsDir, p)
	if err != nil {
		return record, err
	}
	paths := []string{input.Key, input.SlackAppTokenFile, input.SlackBotTokenFile}
	data := make([][]byte, len(paths))
	for i, path := range paths {
		paths[i], err = PrivateInput(path, p.mounts())
		if err != nil {
			return record, err
		}
		data[i], err = readEnrollmentFile(paths[i], true)
		if err != nil {
			return record, err
		}
	}
	appSecret, botSecret := strings.TrimSpace(string(data[1])), strings.TrimSpace(string(data[2]))
	if !slackAppSecret.MatchString(appSecret) || !slackBotSecret.MatchString(botSecret) {
		return record, errors.New("Expected private files containing the Slack app-level and bot tokens.")
	}
	config := GitHubConfig{Personal: p.Personal, Organization: p.Organization, AppID: input.AppID, InstallationID: input.InstallationID, Slug: p.GitHubApp, Repositories: []string{p.Repo}, Permissions: p.Permissions}
	if err = validateGitHubConfig(config); err != nil {
		return record, err
	}
	root, err := s.openTeamRoot(ctx, p.Root)
	if err != nil {
		return record, err
	}
	defer root.Close()
	err = s.WithTeamLock(ctx, root, func() error {
		saved, err := ReadSettings(root)
		if err != nil {
			return err
		}
		settings, err := parseVerifySettings(saved)
		if err != nil {
			return err
		}
		if settings.Personal != p.Personal || settings.GitHubOrganization != p.Organization || settings.SlackWorkspaceID != p.SlackWorkspace || settings.SlackChannelID != p.SlackChannel {
			return errors.New("Team settings changed. Regenerate the enrollment plan.")
		}
		if verifyString(saved, "upstreamCommit") != p.Pin {
			return errors.New("Team settings changed. Regenerate the enrollment plan.")
		}
		inventory, err := ReadAgents(root)
		if err != nil {
			return err
		}
		if _, ok := inventory[p.Name]; ok {
			return errors.New("Engineer is already enrolled.")
		}
		for _, entry := range inventory {
			if verifyString(metadataObject(entry), "githubApp") == p.GitHubApp {
				return errors.New("GitHub App already belongs to an enrolled engineer.")
			}
		}
		bot, err := s.Slack(ctx, "auth.test", botSecret, nil)
		if err != nil {
			return err
		}
		botUser := verifyString(bot, "user_id")
		if verifyString(bot, "team_id") != p.SlackWorkspace || verifyString(bot, "bot_id") == "" || !verifyBot.MatchString(botUser) || botUser != input.SlackBotUser {
			return errors.New("Slack bot identity or workspace mismatch.")
		}
		for _, entry := range inventory {
			if verifyString(metadataObject(entry), "slackBotUser") == botUser {
				return errors.New("Slack bot already belongs to an enrolled engineer.")
			}
		}
		if _, err = s.Slack(ctx, "conversations.history", botSecret, url.Values{"channel": {p.SlackChannel}, "limit": {"1"}}); err != nil {
			return err
		}
		if _, err = s.Slack(ctx, "apps.connections.open", appSecret, nil); err != nil {
			return err
		}
		if _, err = s.IssueToken(ctx, config, data[0]); err != nil {
			return err
		}

		state := filepath.Join(credentials, p.Name)
		journalFile := filepath.Join(state, "enrollment.json")
		if !outsideMounts(state, p.mounts()) || !outsideMounts(journalFile, p.mounts()) {
			return errors.New("Keep all private inputs outside sandbox workspaces.")
		}
		journal := enrollmentJournal{Signature: enrollmentSignature{Root: p.Root, Workspace: p.Workspace, Role: p.Role, Runtime: p.Runtime, Config: config,
			SlackWorkspace: p.SlackWorkspace, SlackChannel: p.SlackChannel, SlackBotUser: botUser}}
		instance, err := s.enrollmentSandbox(ctx, p.Name)
		if err != nil {
			return err
		}
		if _, err = os.Lstat(state); errors.Is(err, os.ErrNotExist) {
			if instance != "" {
				return errors.New("Sandbox name already exists. Choose a new name.")
			}
			if err = os.Mkdir(state, 0o700); err != nil {
				return err
			}
			if err = writeEnrollmentJSON(journalFile, journal); err != nil {
				_ = os.Remove(state)
				return err
			}
		} else {
			if err != nil {
				return err
			}
			canonical, err := PrivateCredentialDirectory(state, p)
			if err != nil || canonical != state {
				return errors.New("Use a regular private state directory.")
			}
			var previous enrollmentJournal
			raw, err := readEnrollmentFile(journalFile, true)
			if err != nil {
				return err
			}
			if json.Unmarshal(raw, &previous) != nil || !reflect.DeepEqual(previous.Signature, journal.Signature) {
				return errors.New("Existing enrollment belongs to a different configuration.")
			}
			if instance != "" && previous.SandboxID != instance {
				return errors.New("Sandbox identity differs from the journal. Verify and reconcile it before retrying.")
			}
		}
		provider, err := installNativeProvider(state, config, data[0], p.mounts())
		if err != nil {
			return err
		}
		if instance == "" {
			preview, err := WriteSandboxEnvironment(p, credentials)
			if err != nil {
				return err
			}
			template, err := writeSandboxAttempt(p, preview)
			if err != nil {
				return err
			}
			if err = s.enrollmentCommand(ctx, ExecOptions{Timeout: 900 * time.Second, Failure: "Sandbox creation failed. Check the local kit build and sandbox inventory before retrying."}, "env", "create", "--skip-host-commands", "--force", template); err != nil {
				return err
			}
			instance, err = s.enrollmentSandbox(ctx, p.Name)
			if err != nil {
				return err
			}
			if instance == "" {
				return errors.New("New sandbox is missing from inventory. Inspect it before retrying.")
			}
			journal.SandboxID = instance
			if err = writeEnrollmentJSON(journalFile, journal); err != nil {
				return err
			}
		}
		args := []string{"exec", p.Name, "--", "sh", "-c", `for file do test ! -e "$file" && test ! -L "$file" && test ! -e "/mnt/host$file" && test ! -L "/mnt/host$file" || exit 1; done`, "sh", credentials}
		args = append(args, paths...)
		args = append(args, filepath.Dir(provider))
		if err = s.enrollmentCommand(ctx, ExecOptions{Failure: "Could not verify that private files are outside the sandbox. Inspect mounts before retrying."}, args...); err != nil {
			return err
		}
		if err = s.enrollmentCommand(ctx, ExecOptions{Failure: "Pinned team context could not load inside the sandbox. Check the team and upstream mounts."},
			"exec", p.Name, "--", "sh", "-c", enrollmentContextProbe, "factory-context", p.Pin, p.Role, p.Name); err != nil {
			return err
		}
		if err = s.enrollmentCommand(ctx, ExecOptions{Failure: "sbx policy failed. Check ENROLLMENT.md for recovery."},
			"policy", "allow", "network", "--sandbox", p.Name, "github.com,api.github.com"); err != nil {
			return err
		}
		if err = s.enrollmentCommand(ctx, ExecOptions{Failure: "GitHub credential binding failed. Check ENROLLMENT.md for recovery."},
			"secret", "set", "github", "--sandbox", p.Name, "--command", provider, "--refresh", "45m"); err != nil {
			return err
		}
		if err = s.verifyGitHub(ctx, p.Name, p.GitHubApp, p.Repository); err != nil {
			return err
		}
		if err = s.bindSlackTokens(ctx, p.Name, data[1], data[2]); err != nil {
			return err
		}
		if err = s.verifySlack(ctx, p.Name, settings, botUser); err != nil {
			return err
		}
		if err = s.verifySandboxID(ctx, p.Name, instance); err != nil {
			return err
		}

		if err := (verificationSnapshot{inventory: inventory, settings: saved}).unchanged(root); err != nil {
			return err
		}
		record = EnrollmentRecord{Role: p.Role, Runtime: p.Runtime, Sandbox: p.Name, SandboxID: instance, Repository: p.Repository, GitHubApp: p.GitHubApp, SlackBotUser: botUser}
		inventory[p.Name], _ = json.Marshal(record)
		team := filepath.Join(p.Root, "team")
		if err = os.Mkdir(team, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		resolved, err := canonicalPath(team)
		if err != nil || resolved != team {
			return errors.New("Metadata directory must be a regular directory.")
		}
		return writeEnrollmentJSON(filepath.Join(team, "agents.json"), inventory)
	})
	if err == nil && s.afterEnrollment != nil {
		err = s.afterEnrollment(record)
	}
	return record, err
}

func (s Service) bindSlackTokens(ctx context.Context, sandbox string, app, bot []byte) error {
	for i, token := range [][]byte{app, bot} {
		key := [2]string{"SLACK_APP_TOKEN", "SLACK_BOT_TOKEN"}[i]
		if err := s.enrollmentCommand(ctx, ExecOptions{Stdin: bytes.NewReader(token), Failure: "Slack credential binding failed. Check ENROLLMENT.md for recovery."},
			"secret", "set-custom", "--sandbox", sandbox, "--host", "slack.com", "--header", "Authorization", "--env", key, "--value-stdin"); err != nil {
			return err
		}
	}
	return nil
}

func (s Service) enrollmentCommand(ctx context.Context, options ExecOptions, args ...string) error {
	runner := s.Runner
	if runner == nil {
		runner = commandRunner{}
	}
	if _, err := runner.Run(ctx, "sbx", args, options); err != nil {
		return errors.New(options.Failure)
	}
	return nil
}

func installNativeProvider(state string, config GitHubConfig, key []byte, mounts []string) (string, error) {
	return installProviderDirectory(filepath.Join(state, "github"), config, key, true, false, mounts)
}

func installProviderDirectory(dir string, config GitHubConfig, key []byte, allowLegacy, exclusive bool, mounts []string) (string, error) {
	provider := filepath.Join(dir, "provider")
	fail := errors.New("Provider setup failed. Use private input files and a new private destination outside sandbox mounts.")
	for _, path := range []string{dir, provider, filepath.Join(dir, "config.json"), filepath.Join(dir, "app.pem"), filepath.Join(dir, "olympus"), filepath.Join(dir, "provider.mjs")} {
		if !outsideMounts(path, mounts) {
			return "", fail
		}
	}
	existing, err := os.Lstat(dir)
	if err == nil {
		if exclusive || !existing.IsDir() || !ownedPrivate(existing) {
			return "", fail
		}
		if info, err := os.Lstat(provider); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o100 != 0 {
			launcher, err := readEnrollmentFile(provider, true)
			if err != nil {
				return "", fail
			}
			if bytes.Contains(launcher, []byte("factory-github-provider")) {
				if err = checkNativeProvider(dir, config, key); err != nil {
					return "", err
				}
				return provider, nil
			}
			if allowLegacy && bytes.Contains(launcher, []byte("/usr/bin/env -i ")) && bytes.Contains(launcher, []byte("/provider.mjs")) {
				if err := checkProviderConfig(dir, config, key); err != nil {
					return "", err
				}
				if _, err := readEnrollmentFile(filepath.Join(dir, "provider.mjs"), true); err != nil {
					return "", err
				}
				// Leave the legacy path available to any sandbox still using it until binding succeeds.
				return installProviderDirectory(filepath.Join(filepath.Dir(dir), "github-native"), config, key, false, false, mounts)
			}
			return "", errors.New("Existing enrollment uses an unrecognized provider. Reconcile the private provider before retrying.")
		}
		return "", fail
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fail
	}
	executable, err := os.Executable()
	if err != nil {
		return "", fail
	}
	stage, err := os.MkdirTemp(filepath.Dir(dir), ".github-provider-")
	if err != nil {
		return "", fail
	}
	defer os.RemoveAll(stage)
	if !outsideMounts(stage, mounts) {
		return "", fail
	}
	binary, err := os.Open(executable)
	if err != nil {
		return "", fail
	}
	defer binary.Close()
	destination, err := os.OpenFile(filepath.Join(stage, "olympus"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return "", fail
	}
	_, copyErr := io.Copy(destination, binary)
	closeErr := destination.Close()
	if copyErr != nil || closeErr != nil {
		return "", fail
	}
	if writeEnrollmentJSON(filepath.Join(stage, "config.json"), config) != nil || os.WriteFile(filepath.Join(stage, "app.pem"), key, 0o600) != nil {
		return "", fail
	}
	quote := func(path string) string { return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'" }
	launcher := "#!/bin/sh\nexec /usr/bin/env -i " + quote(filepath.Join(dir, "olympus")) + " factory-github-provider " + quote(filepath.Join(dir, "config.json")) + " " + quote(filepath.Join(dir, "app.pem")) + "\n"
	if os.WriteFile(filepath.Join(stage, "provider"), []byte(launcher), 0o700) != nil {
		return "", fail
	}
	if exclusive {
		if err := os.Mkdir(dir, 0o700); err != nil {
			return "", fail
		}
		for _, name := range []string{"olympus", "config.json", "app.pem", "provider"} {
			if err := os.Rename(filepath.Join(stage, name), filepath.Join(dir, name)); err != nil {
				_ = os.RemoveAll(dir)
				return "", fail
			}
		}
	} else if os.Rename(stage, dir) != nil {
		return "", fail
	}
	return provider, nil
}

func checkProviderConfig(dir string, config GitHubConfig, key []byte) error {
	data, err := readEnrollmentFile(filepath.Join(dir, "config.json"), true)
	var saved GitHubConfig
	if err != nil || json.Unmarshal(data, &saved) != nil || !reflect.DeepEqual(saved, config) {
		return errors.New("Existing provider belongs to a different configuration.")
	}
	savedKey, err := readEnrollmentFile(filepath.Join(dir, "app.pem"), true)
	if err != nil {
		return err
	}
	if !bytes.Equal(savedKey, key) {
		return errors.New("Existing provider uses a different private key. Reconcile the private provider before retrying.")
	}
	return nil
}

func checkNativeProvider(dir string, config GitHubConfig, key []byte) error {
	if err := checkProviderConfig(dir, config, key); err != nil {
		return err
	}
	binary := filepath.Join(dir, "olympus")
	info, err := os.Lstat(binary)
	if err != nil || !info.Mode().IsRegular() || !ownedPrivate(info) || info.Mode().Perm()&0o100 == 0 {
		return errors.New("Missing or invalid native provider executable.")
	}
	return nil
}

// Validate context inside the actual guest mounts using the pinned host inputs.
const enrollmentContextProbe = `
set -eu
pin=$1 role=$2 member=$3
base=/workspace/factory-base
team=/workspace/factory-team
jq -e --arg pin "$pin" '.version == 1 and .upstreamCommit == $pin' "$team/factory.json" >/dev/null
test "$(git -C "$base" rev-parse --verify "$pin^{commit}")" = "$pin"
for path in ORG.md ACCOUNTS.md CHANNELS.md NORMS.md LOOPS.md "roles/$role.md" "team/$member/README.md" "team/$member/soul.md"; do
    if size=$(git -C "$base" cat-file -s "$pin:$path" 2>/dev/null); then
        test "$size" -le 262144
        git -C "$base" cat-file blob "$pin:$path" >/dev/null
    elif [ "$path" = NORMS.md ] || [ "$path" = LOOPS.md ]; then
        exit 1
    fi
    if [ -e "$team/$path" ] || [ -L "$team/$path" ]; then
        test "$(realpath "$team/$path")" = "$team/$path"
        test -f "$team/$path"
        test "$(wc -c < "$team/$path")" -le 262144
    fi
done
`
