package factory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/mdelapenya/olympus/internal/sandboxinventory"
)

var (
	verifyCommit           = regexp.MustCompile(`^([a-f0-9]{40}|[a-f0-9]{64})$`)
	verifyWorkspace        = regexp.MustCompile(`^T[A-Z0-9]+$`)
	verifyChannel          = regexp.MustCompile(`^[CG][A-Z0-9]+$`)
	verifyBot              = regexp.MustCompile(`^U[A-Z0-9]+$`)
	verifyRepo             = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)
	scopedSlackPlaceholder = regexp.MustCompile(`^sbx-cs-[A-Za-z0-9_-]+$`)
)

type verifySettings struct {
	GitHubOrganization string
	Personal           bool
	SlackWorkspaceID   string
	SlackChannelID     string
}

func verifyString(object map[string]json.RawMessage, key string) string {
	var value string
	_ = json.Unmarshal(object[key], &value)
	return value
}

func readVerifySettings(root *os.File) (verifySettings, error) {
	var settings verifySettings
	invalid := errors.New("Invalid metadata file: " + root.Name() + "/factory.json")
	fd, err := unix.Openat(int(root.Fd()), "factory.json", readFlags, 0)
	if err != nil {
		return settings, invalid
	}
	file := os.NewFile(uintptr(fd), "factory.json")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadata {
		return settings, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	var config map[string]json.RawMessage
	if err != nil || len(data) > maxMetadata || json.Unmarshal(data, &config) != nil {
		return settings, invalid
	}
	return parseVerifySettings(config)
}

// An ambiguous owner is invalid even when both names match.
func githubOwner(team Metadata) (string, bool) {
	if _, user := team["githubUser"]; user {
		if _, org := team["githubOrganization"]; org {
			return "", false
		}
		return verifyString(team, "githubUser"), true
	}
	return verifyString(team, "githubOrganization"), false
}

func parseVerifySettings(config Metadata) (verifySettings, error) {
	var settings verifySettings
	var version float64
	if json.Unmarshal(config["version"], &version) != nil || version != 1 || !verifyCommit.MatchString(verifyString(config, "upstreamCommit")) {
		return settings, errors.New("Set the factory upstream commit.")
	}
	var team map[string]json.RawMessage
	if json.Unmarshal(config["team"], &team) == nil {
		owner, personal := githubOwner(team)
		settings = verifySettings{Personal: personal,
			GitHubOrganization: owner,
			SlackWorkspaceID:   verifyString(team, "slackWorkspaceId"),
			SlackChannelID:     verifyString(team, "slackChannelId"),
		}
	}
	if !githubName.MatchString(settings.GitHubOrganization) || !verifyWorkspace.MatchString(settings.SlackWorkspaceID) || !verifyChannel.MatchString(settings.SlackChannelID) {
		return settings, errors.New("Configure the team GitHub owner, Slack workspace and channel with setup.")
	}
	return settings, nil
}

func (s Service) Verify(ctx context.Context, directory, name string) error {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return err
	}
	defer root.Close()
	snapshot, err := captureVerification(root)
	if err != nil {
		return err
	}
	return s.verifyCapturedRecord(ctx, root, name, snapshot)
}

// Reports and probes use one captured enrollment and settings pair. Reopening
// by handle could verify a different identity than the one the caller reports.
type verificationSnapshot struct {
	inventory   Metadata
	settings    Metadata
	settingsErr error
}

func captureVerification(root *os.File) (verificationSnapshot, error) {
	inventory, err := ReadAgents(root)
	if err != nil {
		return verificationSnapshot{}, err
	}
	settings, settingsErr := ReadSettings(root)
	return verificationSnapshot{inventory: inventory, settings: settings, settingsErr: settingsErr}, nil
}

func (snapshot verificationSnapshot) unchanged(root *os.File) error {
	inventory, err := ReadAgents(root)
	settings, settingsErr := ReadSettings(root)
	if err != nil || settingsErr != nil || !reflect.DeepEqual(Metadata(inventory), snapshot.inventory) || !reflect.DeepEqual(settings, snapshot.settings) {
		return errors.New("Team enrollment or settings changed during verification. Retry the operation.")
	}
	return nil
}

func (s Service) verifyCapturedRecord(ctx context.Context, root *os.File, name string, snapshot verificationSnapshot) error {
	if snapshot.settingsErr != nil {
		return snapshot.settingsErr
	}
	settings, err := parseVerifySettings(snapshot.settings)
	if err != nil {
		return err
	}
	if err := snapshot.unchanged(root); err != nil {
		return err
	}
	if err := s.verifyRecord(ctx, name, metadataObject(snapshot.inventory[name]), settings); err != nil {
		return err
	}
	return snapshot.unchanged(root)
}

func (s Service) verifyRecord(ctx context.Context, name string, record map[string]json.RawMessage, settings verifySettings) error {
	if verifyString(record, "host") != "" {
		return errors.New("Host runtime verification is unavailable. Use explicit private mapping for observation; host commands are never inferred from metadata.")
	}
	app := verifyString(record, "githubApp")
	repo := verifyString(record, "repository")
	bot := verifyString(record, "slackBotUser")
	sandbox := verifyString(record, "sandbox")
	repoPrefix := settings.GitHubOrganization + "/"
	if !handle.MatchString(name) || !validSandboxName(sandbox) || verifyString(record, "sandboxId") == "" || !githubName.MatchString(app) || !strings.HasPrefix(repo, repoPrefix) || !verifyRepo.MatchString(strings.TrimPrefix(repo, repoPrefix)) || !verifyBot.MatchString(bot) {
		return errors.New("No valid enrollment for that engineer. Configure GitHub identity, repository and Slack bot before adoption.")
	}
	// An engineer handle matching its sandbox name does not establish identity.
	// Every enrolled target must remain pinned throughout the external probes.
	return s.verifyPinnedAdoption(ctx, sandbox, verifyString(record, "sandboxId"), app, repo, settings, bot)
}

func (s Service) verifyGitHub(ctx context.Context, name, id, app, repo string) error {
	const execFailure = "sbx exec failed. Check ENROLLMENT.md for recovery."
	if _, err := s.guest(ctx, name, id, execFailure, nil, "sh", "/usr/share/sandbox/kit/team-context/scripts/whoami.sh", app); err != nil {
		return err
	}
	if _, err := s.guest(ctx, name, id, execFailure, nil, "gh", "api", "repos/"+repo, "--silent"); err != nil {
		return err
	}
	return nil
}

func (s Service) verifySlack(ctx context.Context, name, id string, settings verifySettings, bot string) error {
	env, err := s.slackEnv(ctx, name, id)
	if err != nil {
		return err
	}
	return s.verifySlackWithEnv(ctx, name, id, settings, bot, env)
}

func (s Service) verifySlackWithEnv(ctx context.Context, name, id string, settings verifySettings, bot string, env []string) error {

	const failure = "Slack bot verification failed inside the sandbox. Check the scoped binding and effective Slack identity."
	out, err := s.guest(ctx, name, id, failure, env, "sh", "-c", sandboxSlackProbe, "factory-slack-verify", settings.SlackWorkspaceID, bot, settings.SlackChannelID)
	if err != nil {
		return err
	}
	switch strings.TrimSpace(string(out)) {
	case "":
		return nil
	case slackToolsMissing:
		return errors.New("Slack verification requires curl and jq inside the sandbox.")
	default:
		return errors.New(failure)
	}
}

func (s Service) runSandbox(ctx context.Context, failure string, args ...string) ([]byte, error) {
	runner := s.Runner
	if runner == nil {
		runner = commandRunner{}
	}
	out, err := runner.Run(ctx, "sbx", args, ExecOptions{Failure: failure})
	if err != nil {
		return nil, errors.New(failure)
	}
	return out, nil
}

func (s Service) verifySandboxID(ctx context.Context, name, expected string) error {
	id, err := s.enrollmentSandbox(ctx, name)
	if err != nil {
		return err
	}
	if id == "" || id != expected {
		return errors.New("The enrolled sandbox is missing or has been replaced.")
	}
	return nil
}

func (s Service) enrollmentSandbox(ctx context.Context, name string) (string, error) {
	inventory, err := s.sandboxInventory(ctx, false)
	if err != nil {
		return "", err
	}
	for _, entry := range inventory {
		if verifyString(entry, "name") == name {
			if sandboxStopped(entry) {
				return "", errors.New("Sandbox is stopped or unavailable. Recover it separately before use.")
			}
			return verifyString(entry, "id"), nil
		}
	}
	return "", nil
}

func (s Service) slackEnv(ctx context.Context, name, id string) ([]string, error) {
	const failure = "Missing scoped Slack placeholder. Reapply the Slack bindings."
	var bindings []sandboxinventory.Binding
	if s.Runner == nil {
		var err error
		bindings, err = sandboxinventory.Bindings(ctx, name, id)
		if errors.Is(err, sandboxinventory.ErrNoScopedList) {
			if err := s.verifySandboxID(ctx, name, id); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, errors.New(failure)
		} else {
			return slackVariables(bindings)
		}
	}
	out, err := s.runSandbox(ctx, "sbx secret failed. Check ENROLLMENT.md for recovery.", "secret", "ls", "--sandbox", name, "--json")
	if err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	var rows []Metadata
	if json.Unmarshal(out, &raw) != nil || json.Unmarshal(raw["custom_secrets"], &rows) != nil {
		return nil, errors.New(failure)
	}
	for _, row := range rows {
		bindings = append(bindings, sandboxinventory.Binding{Env: verifyString(row, "env"), Placeholder: verifyString(row, "placeholder")})
	}
	return slackVariables(bindings)
}
func slackVariables(bindings []sandboxinventory.Binding) ([]string, error) {
	const failure = "Missing scoped Slack placeholder. Reapply the Slack bindings."
	var env []string
	for _, variable := range []string{"SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"} {
		var placeholder string
		for _, binding := range bindings {
			if binding.Env != variable {
				continue
			}
			value := binding.Placeholder
			if placeholder != "" || !scopedSlackPlaceholder.MatchString(value) {
				return nil, errors.New(failure)
			}
			placeholder = value
		}
		if placeholder == "" {
			return nil, errors.New(failure)
		}
		env = append(env, variable+"="+placeholder)
	}
	return env, nil
}

const slackToolsMissing = "factory-slack-tools-missing"

// Keep credentials and response bodies in the guest. The curl config arrives on
// stdin so tokens do not become process arguments. -q disables user curl config.
const sandboxSlackProbe = `
set -eu
if ! command -v curl >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
    printf '%s\n' '` + slackToolsMissing + `'
    exit 0
fi
call_slack() {
    case "$1" in
        ''|*[!A-Za-z0-9_-]*) return 1 ;;
    esac
    printf 'header = "Authorization: Bearer %s"\n' "$1" |
        curl -q --config - --silent --fail --proto '=https' --max-time 10 --max-filesize 1048576 \
            --write-out '\n%{http_code}\n' --data "$3" "https://slack.com/api/$2"
}
check_slack() {
    jq -se --arg team "$1" --arg bot "$2" '
        length == 2 and (.[1] >= 200 and .[1] < 300) and
        (.[0] | type == "object" and .ok == true and
            ($team == "" or (.team_id == $team and .user_id == $bot)))
    ' >/dev/null 2>&1
}
auth=$(call_slack "$SLACK_BOT_TOKEN" auth.test '')
printf '%s\n' "$auth" | check_slack "$1" "$2"
history=$(call_slack "$SLACK_BOT_TOKEN" conversations.history "channel=$3&limit=1")
printf '%s\n' "$history" | check_slack '' ''
socket=$(call_slack "$SLACK_APP_TOKEN" apps.connections.open '')
printf '%s\n' "$socket" | check_slack '' ''
`
