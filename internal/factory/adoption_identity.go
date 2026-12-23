package factory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// Read installed identities only when tracked enrollment metadata does not yet
// supply them. Multiple repository grants require explicit metadata; discovery
// must never choose the first grant or guess a repository from an agent handle.
func (s Service) installedAdoptionIdentity(ctx context.Context, sandbox string, record Metadata, settings verifySettings) error {
	const failure = "Cannot discover the installed identity. Provision identities and scoped bindings separately, then retry adoption."
	check := func() error { _, err := s.adoptionTarget(ctx, sandbox, verifyString(record, "sandboxId")); return err }
	if verifyString(record, "githubApp") == "" {
		if err := check(); err != nil {
			return err
		}
		out, err := s.runSandbox(ctx, failure, "exec", sandbox, "--", "gh", "api", "graphql", "-f", "query={viewer{login}}", "-q", ".data.viewer.login")
		if err != nil {
			return err
		}
		login := strings.TrimSpace(string(out))
		app, ok := strings.CutSuffix(login, "[bot]")
		if !ok || !githubName.MatchString(app) {
			return errors.New(failure)
		}
		record["githubApp"] = jsonString(app)
	}
	if verifyString(record, "repository") == "" {
		if err := check(); err != nil {
			return err
		}
		out, err := s.runSandbox(ctx, failure, "exec", sandbox, "--", "gh", "api", "/installation/repositories?per_page=100")
		if err != nil {
			return err
		}
		var response struct {
			Total        int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
			} `json:"repositories"`
		}
		if len(out) > maxMetadata || json.Unmarshal(out, &response) != nil || response.Total != 1 || len(response.Repositories) != 1 {
			return errors.New("Installed repository grants are ambiguous or missing. Record the intended repository explicitly before adoption.")
		}
		repository := response.Repositories[0].FullName
		prefix := settings.GitHubOrganization + "/"
		if !strings.HasPrefix(repository, prefix) || !verifyRepo.MatchString(strings.TrimPrefix(repository, prefix)) {
			return errors.New(failure)
		}
		record["repository"] = jsonString(repository)
	}
	if verifyString(record, "slackBotUser") == "" {
		if err := check(); err != nil {
			return err
		}
		env, err := s.slackEnv(ctx, sandbox)
		if err != nil {
			return err
		}
		args := append([]string{"exec"}, env...)
		args = append(args, sandbox, "--", "sh", "-c", adoptionSlackIdentity, "adoption-slack-identity", settings.SlackWorkspaceID)
		if err := check(); err != nil {
			return err
		}
		out, err := s.runSandbox(ctx, failure, args...)
		if err != nil {
			return err
		}
		bot := strings.TrimSpace(string(out))
		if !verifyBot.MatchString(bot) {
			return errors.New(failure)
		}
		record["slackBotUser"] = jsonString(bot)
	}
	return nil
}

// Only the checked bot ID leaves the guest; credentials and response bodies
// stay inside it. The complete binding/channel probe still runs during apply.
const adoptionSlackIdentity = `
set -eu
command -v curl >/dev/null 2>&1
command -v jq >/dev/null 2>&1
case "$SLACK_BOT_TOKEN" in ''|*[!A-Za-z0-9_-]*) exit 1;; esac
printf 'header = "Authorization: Bearer %s"\n' "$SLACK_BOT_TOKEN" |
 curl -q --config - --silent --fail --proto '=https' --max-time 10 --max-filesize 1048576 https://slack.com/api/auth.test |
 jq -er --arg team "$1" 'select(.ok == true and .team_id == $team and (.bot_id | type == "string" and length > 0)) | .user_id'
`

func (s Service) verifyPinnedAdoption(ctx context.Context, sandbox, id, app, repo string, settings verifySettings, bot string) error {
	check := func() error { _, err := s.adoptionTarget(ctx, sandbox, id); return err }
	const failure = "Adopted sandbox identity or installed tools could not be verified. Recover provisioning separately before retrying."
	if err := check(); err != nil {
		return err
	}
	if _, err := s.runSandbox(ctx, failure, "exec", sandbox, "--", "sh", "/usr/share/sandbox/kit/team-context/scripts/whoami.sh", app); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if _, err := s.runSandbox(ctx, failure, "exec", sandbox, "--", "gh", "api", "repos/"+repo, "--silent"); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	env, err := s.slackEnv(ctx, sandbox)
	if err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := s.verifySlackWithEnv(ctx, sandbox, settings, bot, env); err != nil {
		return err
	}
	// The final probe can race a replacement just like earlier probes.
	return check()
}
