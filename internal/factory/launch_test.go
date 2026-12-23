package factory

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRunSandbox(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		wantCalls        int
	}{
		{"success", "", 12},
		{"replacement", "Sandbox identity changed. Discover again and explicitly select its current ID.", 1},
		{"missing refreshed binding", "Missing scoped Slack placeholder. Reapply the Slack bindings.", 10},
		{"interrupted before attach", "Could not attach to the enrolled sandbox.", 10},
		{"interrupted during attach", "", 12},
		{"attach failure", "Could not attach to the enrolled sandbox.", 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			team, deps := fixture(t)
			for path, data := range map[string]string{
				"factory.json":     `{"version":1,"upstreamCommit":"0123456789012345678901234567890123456789","team":{"githubOrganization":"example","slackWorkspaceId":"T123","slackChannelId":"C123"}}`,
				"team/agents.json": `{"builder":{"sandbox":"builder","sandboxId":"original","githubApp":"example-builder","repository":"example/product","slackBotUser":"U123"}}`,
			} {
				if err := os.WriteFile(filepath.Join(team, path), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			stdin := strings.NewReader("terminal input")
			var stdout, stderr bytes.Buffer
			ctx, interrupt := context.WithCancel(context.Background())
			defer interrupt()
			deps.AttachContext = context.Background()
			rootRunner := deps.Runner
			calls := 0
			deps.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				if program != "sbx" {
					return rootRunner.Run(ctx, program, args, options)
				}
				index := calls
				calls++
				if index >= tc.wantCalls || options.Inherit != (index == 11) {
					t.Fatalf("unexpected sandbox command %q", args)
				}
				switch index {
				case 0, 2, 4, 6, 8, 10:
					if tc.name == "replacement" {
						return []byte(`[{"name":"builder","id":"replacement"}]`), nil
					}
					return []byte(`[{"name":"builder","id":"original"}]`), nil
				case 5, 9:
					want := []string{"secret", "ls", "--sandbox", "builder", "--json"}
					if !reflect.DeepEqual(args, want) {
						t.Fatalf("placeholder lookup = %q, want %q", args, want)
					}
					if index == 5 {
						return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-old-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-old-bot"}]}`), nil
					}
					if tc.name == "missing refreshed binding" {
						return []byte(`{"custom_secrets":[]}`), nil
					}
					if tc.name == "interrupted before attach" {
						interrupt()
					}
					return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-new-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-new-bot"}]}`), nil
				case 11:
					want := []string{"run", "--name", "builder", "--env", "SLACK_BOT_TOKEN=sbx-cs-new-bot", "--env", "SLACK_APP_TOKEN=sbx-cs-new-app"}
					if !reflect.DeepEqual(args, want) || options.Stdin != stdin || options.Stdout != &stdout || options.Stderr != &stderr || options.Timeout != 0 {
						t.Fatalf("attach args %q and options %+v", args, options)
					}
					if tc.name == "attach failure" {
						return []byte("private child output"), errors.New("private child error")
					}
					if tc.name == "interrupted during attach" {
						interrupt()
						if ctx.Err() != nil {
							t.Fatal("foreground interrupt must leave attachment running for terminal cleanup")
						}
					}
					stdout.WriteString("guest stdout\n")
					stderr.WriteString("guest stderr\n")
				}
				return nil, nil
			})
			code := Run(ctx, []string{"run", "--", team, "builder"}, stdin, &stdout, &stderr, deps)
			if tc.diagnostic == "" {
				if code != 0 || stdout.String() != "guest stdout\n" || stderr.String() != "guest stderr\n" {
					t.Fatalf("got (%d, %q, %q)", code, &stdout, &stderr)
				}
			} else if code != 1 || stdout.Len() != 0 || stderr.String() != "factory: "+tc.diagnostic+"\n" {
				t.Fatalf("got (%d, %q, %q)", code, &stdout, &stderr)
			}
			if calls != tc.wantCalls {
				t.Fatalf("got %d sandbox calls, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestAttachForwardsTermination(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	done := make(chan error, 1)
	const failure = "Could not attach to the enrolled sandbox."
	go func() {
		_, err := (commandRunner{}).Run(ctx, "sh", []string{"-c", `
			trap 'printf "terminated\n"; exit 0' TERM
			printf "ready\n"
			while :; do sleep 0.05; done
		`}, ExecOptions{Inherit: true, Stdout: writer, Failure: failure})
		writer.Close()
		done <- err
	}()
	output := bufio.NewScanner(reader)
	if !output.Scan() || output.Text() != "ready" {
		t.Fatalf("child did not become ready: %q, %v", output.Text(), output.Err())
	}
	cancel()
	if !output.Scan() || output.Text() != "terminated" {
		t.Fatalf("child did not handle SIGTERM: %q, %v", output.Text(), output.Err())
	}
	if err := <-done; err == nil || err.Error() != failure {
		t.Fatalf("attach returned %v, want %q", err, failure)
	}
}

func TestRunArguments(t *testing.T) {
	deps := Deps{Runner: RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		t.Fatal("invalid arguments must fail before invoking tools")
		return nil, nil
	})}
	runCLI(t, deps, []string{"run", "team"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	runCLI(t, deps, []string{"run", "team", "builder", "extra"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	runCLI(t, deps, []string{"run", "team", "--unexpected=value", "builder"}, 1, "", "factory: Unknown option '--unexpected'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"--unexpected\"\n")
}

func TestSameNamePinnedReplacement(t *testing.T) {
	for _, phase := range []string{"identity probe", "final Slack probe", "refreshed bindings"} {
		t.Run(phase, func(t *testing.T) {
			h := adoptionFixture(t)
			h.boxes = `[{"name":"gamma","id":"original"}]`
			path := filepath.Join(h.team, "team", "agents.json")
			if err := os.WriteFile(path, []byte(`{"gamma":{"sandbox":"gamma","sandboxId":"original","githubApp":"example-gamma","repository":"example/product","slackBotUser":"U123"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			base := h.service.Runner
			attached, replaced := false, false
			bindings := 0
			h.service.Runner = RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
				if program == "sbx" && args[0] == "run" {
					attached = true
					return nil, nil
				}
				out, err := base.Run(ctx, program, args, options)
				if program == "sbx" {
					if args[0] == "secret" {
						bindings++
					}
					joined := strings.Join(args, " ")
					if phase == "identity probe" && strings.Contains(joined, "whoami.sh") ||
						phase == "final Slack probe" && strings.Contains(joined, "factory-slack-verify") ||
						phase == "refreshed bindings" && bindings == 2 {
						h.boxes = `[{"name":"gamma","id":"replacement"}]`
						replaced = true
					}
				}
				return out, err
			})
			ctx := context.Background()
			var err error
			wantError := "The enrolled sandbox is missing or has been replaced."
			if phase != "refreshed bindings" {
				wantError = "Sandbox identity changed. Discover again and explicitly select its current ID."
			}
			if phase == "identity probe" {
				err = h.service.Verify(ctx, h.team, "gamma")
			} else {
				err = h.service.Launch(ctx, ctx, h.team, "gamma", nil, nil, nil)
			}
			if !replaced || err == nil || err.Error() != wantError || attached {
				t.Fatalf("replacement accepted: replaced=%v attached=%v error=%v", replaced, attached, err)
			}
		})
	}
}
