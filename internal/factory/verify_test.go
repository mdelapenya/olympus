package factory

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func TestVerifySandbox(t *testing.T) {
	const inventory = `[{"name":"builder","id":"original"}]`
	const bindings = `{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-bot"}]}`
	cases := []struct {
		name, inventory, bindings string
		probeFails                bool
		wantError                 string
		calls                     int
	}{
		{"verified", inventory, bindings, false, "", 9},
		{"replacement", `[{"name":"builder","id":"replacement"}]`, bindings, false, "Sandbox identity changed. Discover again and explicitly select its current ID.", 1},
		{"malformed inventory", `private data`, bindings, false, "Could not read the local sandbox inventory.", 1},
		{"missing binding", inventory, `{}`, false, "Missing scoped Slack placeholder. Reapply the Slack bindings.", 6},
		{"raw credential", inventory, `{"custom_secrets":[{"env":"SLACK_BOT_TOKEN","placeholder":"xoxb-private"}]}`, false, "Missing scoped Slack placeholder. Reapply the Slack bindings.", 6},
		{"duplicate binding", inventory, `{"custom_secrets":[{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-one"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-two"}]}`, false, "Missing scoped Slack placeholder. Reapply the Slack bindings.", 6},
		{"probe failure", inventory, bindings, true, "Slack bot verification failed inside the sandbox. Check the scoped binding and effective Slack identity.", 8},
		{"missing guest tools", inventory, bindings, false, "Slack verification requires curl and jq inside the sandbox.", 8},
	}
	expected := [][]string{
		{"ls", "--json"},
		{"exec", "builder", "--", "sh", "/usr/share/sandbox/kit/team-context/scripts/whoami.sh", "example-builder"},
		{"ls", "--json"},
		{"exec", "builder", "--", "gh", "api", "repos/example/product", "--silent"},
		{"ls", "--json"},
		{"secret", "ls", "--sandbox", "builder", "--json"},
		{"ls", "--json"},
		{"exec", "--env", "SLACK_BOT_TOKEN=sbx-cs-bot", "--env", "SLACK_APP_TOKEN=sbx-cs-app",
			"builder", "--", "sh", "-c", sandboxSlackProbe, "factory-slack-verify", "T123", "U123", "C123"},
		{"ls", "--json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			team, deps := fixture(t)
			for path, data := range map[string]string{
				"factory.json":     `{"version":1,"Version":4,"upstreamCommit":"0123456789012345678901234567890123456789","UpstreamCommit":"extension","team":{"githubOrganization":"example","GitHubOrganization":"other","slackWorkspaceId":"T123","SlackWorkspaceID":"T999","slackChannelId":"C123","SlackChannelID":"C999"},"Team":{}}`,
				"team/agents.json": `{"builder":{"sandbox":"builder","sandboxId":"original","githubApp":"example-builder","GitHubApp":"different-app","repository":"example/product","Repository":"other/product","slackBotUser":"U123","SlackBotUser":"U999"}}`,
			} {
				if err := os.WriteFile(filepath.Join(team, path), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rootRunner := deps.Runner
			calls := 0
			deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				if program != "sbx" {
					return rootRunner.Run(ctx, program, args, options)
				}
				index := calls
				calls++
				if index >= tc.calls || !reflect.DeepEqual(expected[index], args) || options.Inherit {
					t.Fatalf("unexpected sandbox command %q", args)
				}
				switch index {
				case 0, 2, 4, 6, 8:
					return []byte(tc.inventory), nil
				case 5:
					return []byte(tc.bindings), nil
				case 7:
					if tc.probeFails {
						return []byte("private websocket ticket"), errors.New("private child error")
					}
					if tc.name == "missing guest tools" {
						cmd := exec.Command("sh", "-c", sandboxSlackProbe, "factory-slack-verify")
						cmd.Env = []string{"PATH=" + t.TempDir()}
						out, err := cmd.CombinedOutput()
						if err != nil || string(out) != slackToolsMissing+"\n" {
							t.Fatalf("missing tools probe returned %q, %v", out, err)
						}
						return out, nil
					}
				}
				return nil, nil
			})
			args := []string{"verify", "--", team, "builder"}
			if tc.wantError == "" {
				runCLI(t, deps, args, 0, "Verified GitHub and Slack in builder.\n", "")
			} else {
				runCLI(t, deps, args, 1, "", "factory: "+tc.wantError+"\n")
			}
			if calls != tc.calls {
				t.Fatalf("got %d sandbox calls, want %d", calls, tc.calls)
			}
		})
	}
}

func TestSlackProbeRejectsFailedResponses(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required to exercise the guest probe")
	}
	dir := t.TempDir()
	curl := `#!/bin/sh
set -eu
read -r header
for url do :; done
case "$url" in
    https://slack.com/api/auth.test)
        [ "$header" = 'header = "Authorization: Bearer sbx-cs-bot"' ]
        printf '%s\n' '{"ok":true,"team_id":"T123","user_id":"U123"}' 200
        ;;
    https://slack.com/api/conversations.history)
        [ "$header" = 'header = "Authorization: Bearer sbx-cs-bot"' ]
        printf '%s\n' '{"ok":true}' 200
        ;;
    https://slack.com/api/apps.connections.open)
        [ "$header" = 'header = "Authorization: Bearer sbx-cs-app"' ]
        printf '%s\n' "$PROBE_RESPONSE" "$PROBE_STATUS"
        ;;
    *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(curl), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, workspace, botToken, response, status string
		wantError                                   bool
	}{
		{"ok", "T123", "sbx-cs-bot", `{"ok":true,"url":"private ticket"}`, "200", false},
		{"wrong workspace", "T999", "sbx-cs-bot", `{"ok":true}`, "200", true},
		{"redirect", "T123", "sbx-cs-bot", `{"ok":true}`, "302", true},
		{"api failure", "T123", "sbx-cs-bot", `{"ok":false,"error":"private response"}`, "200", true},
		{"malformed body", "T123", "sbx-cs-bot", `private body`, "200", true},
		{"config injection", "T123", "bad\"\nurl = evil", `{"ok":true}`, "200", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("sh", "-c", sandboxSlackProbe, "factory-slack-verify", tc.workspace, "U123", "C123")
			cmd.Env = []string{
				"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
				"SLACK_BOT_TOKEN=" + tc.botToken, "SLACK_APP_TOKEN=sbx-cs-app",
				"PROBE_RESPONSE=" + tc.response, "PROBE_STATUS=" + tc.status,
			}
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.wantError || len(out) != 0 {
				t.Fatalf("probe output %q, error %v", out, err)
			}
		})
	}
}
