package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"testing"

	"github.com/mdelapenya/olympus/internal/factory"
)

func TestDispatchLegacyFactoryPreservesAliases(t *testing.T) {
	deps := factory.Deps{FactoryRoot: t.TempDir(), Runner: factory.RunnerFunc(func(context.Context, string, []string, factory.ExecOptions) ([]byte, error) {
		return nil, errors.New("synthetic unavailable")
	})}
	for _, args := range [][]string{
		{"--help"}, {"doctor"}, {"manifest", "slack", "test"}, {"manifest", "github", "example", "https://example.com"},
		{"roster"}, {"verify"}, {"run"}, {"setup"}, {"onboard"}, {"provision"}, {"provision-github"}, {"provision-slack"},
		{"sandbox-template"}, {"install-github-provider"}, {"bind-slack"}, {"onboard", "team", "name", "--unknown"},
	} {
		var wantOut, wantErr, out, stderr bytes.Buffer
		want := factory.Run(context.Background(), args, strings.NewReader("input"), &wantOut, &wantErr, deps)
		got := dispatch(context.Background(), context.Background(), append([]string{"factory"}, args...), strings.NewReader("input"), &out, &stderr, deps)
		if want != got || out.String() != wantOut.String() || stderr.String() != wantErr.String() {
			t.Errorf("%q: %d %q %q vs %d %q %q", args, got, &out, &stderr, want, &wantOut, &wantErr)
		}
	}
}

func TestDispatchCanonicalAndRetainedCommands(t *testing.T) {
	deps := factory.Deps{Runner: factory.RunnerFunc(func(context.Context, string, []string, factory.ExecOptions) ([]byte, error) {
		t.Fatal("unexpected external command")
		return nil, nil
	})}
	for _, args := range [][]string{nil, {"--help"}, {"agent", "--help"}, {"init", "--help"}} {
		var out, stderr bytes.Buffer
		if dispatch(context.Background(), context.Background(), args, nil, &out, &stderr, deps) != 0 || !strings.Contains(out.String(), "agent enroll") || strings.Contains(out.String(), "factory") {
			t.Errorf("%q: %q %q", args, &out, &stderr)
		}
	}
	// These paths fail argument validation without external actions, while proving retained routing.
	for _, tc := range []struct {
		args     []string
		contains string
	}{
		{[]string{"factory-github-provider"}, ""}, {[]string{"team", "watch", "--unknown"}, ""}, {[]string{"team", "--help"}, ""},
		{[]string{"slack", "post", "--unknown"}, ""}, {[]string{"slack", "listen", "--unknown"}, ""}, {[]string{"observatory", "--help"}, ""},
		{[]string{"serve", "--help"}, ""}, {[]string{"manifest", "slack", "test"}, ""},
	} {
		var out, stderr bytes.Buffer
		dispatch(context.Background(), context.Background(), tc.args, nil, &out, &stderr, deps)
		if out.Len()+stderr.Len() == 0 {
			t.Errorf("%q produced no response", tc.args)
		}
	}
}

func TestDispatchRunStreamsAndContexts(t *testing.T) {
	for _, canonical := range []bool{false, true} {
		for _, cancelAt := range []string{"attach", "verify", "termination"} {
			t.Run(strconv.FormatBool(canonical)+"/"+cancelAt, func(t *testing.T) {
				root := t.TempDir()
				team := filepath.Join(root, "team")
				upstream := filepath.Join(root, "upstream")
				os.MkdirAll(filepath.Join(team, "team"), 0700)
				os.Mkdir(upstream, 0700)
				os.WriteFile(filepath.Join(team, "factory.json"), []byte(`{"version":1,"upstreamCommit":"0123456789012345678901234567890123456789","team":{"githubOrganization":"example","slackWorkspaceId":"T123","slackChannelId":"C123"}}`), 0600)
				os.WriteFile(filepath.Join(team, "team", "agents.json"), []byte(`{"gamma":{"sandbox":"worker-c","sandboxId":"id-c","githubApp":"example-gamma","repository":"example/product","slackBotUser":"U123"}}`), 0600)
				verification, interrupt := context.WithCancel(context.Background())
				defer interrupt()
				termination, terminate := context.WithCancel(context.Background())
				defer terminate()
				stdin := strings.NewReader("terminal input")
				var out, stderr bytes.Buffer
				attached := false
				deps := factory.Deps{FactoryRoot: upstream, Runner: factory.RunnerFunc(func(ctx context.Context, program string, args []string, options factory.ExecOptions) ([]byte, error) {
					if program == "git" {
						return []byte(team), nil
					}
					if program != "sbx" {
						t.Fatalf("unexpected %s %q", program, args)
					}
					if options.Inherit {
						attached = true
						if ctx != termination || options.Stdin != stdin || options.Stdout != &out || options.Stderr != &stderr {
							t.Fatal("lost attach context or terminal streams")
						}
						if cancelAt == "termination" {
							terminate()
							if ctx.Err() == nil {
								t.Fatal("termination not forwarded")
							}
							return nil, ctx.Err()
						}
						interrupt()
						if ctx.Err() != nil {
							t.Fatal("Ctrl+C canceled attached context")
						}
						options.Stdout.Write([]byte("guest stdout\n"))
						options.Stderr.Write([]byte("guest stderr\n"))
						return nil, nil
					}
					if ctx != verification {
						t.Fatal("verification lost interrupt context")
					}
					switch args[0] {
					case "ls":
						return []byte(`[{"name":"worker-c","id":"id-c"}]`), nil
					case "secret":
						if cancelAt == "verify" {
							interrupt()
						}
						return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-app"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-bot"}]}`), nil
					case "exec":
						return nil, nil
					}
					t.Fatalf("unexpected sbx %q", args)
					return nil, nil
				})}
				args := []string{"factory", "run", team, "gamma"}
				if canonical {
					args = []string{"agent", "run", "--team=" + team, "gamma"}
				}
				code := dispatch(verification, termination, args, stdin, &out, &stderr, deps)
				if cancelAt == "attach" {
					if code != 0 || !attached || out.String() != "guest stdout\n" || stderr.String() != "guest stderr\n" {
						t.Fatalf("run %d %v %q %q", code, attached, &out, &stderr)
					}
				} else if code != 1 || attached != (cancelAt == "termination") {
					t.Fatalf("cancel %d attached %v %q", code, attached, &stderr)
				}
			})
		}
	}
}

func TestDispatchCanonicalNestedAliases(t *testing.T) {
	deps := factory.Deps{FactoryRoot: t.TempDir(), Runner: factory.RunnerFunc(func(context.Context, string, []string, factory.ExecOptions) ([]byte, error) {
		t.Fatal("unexpected tool")
		return nil, nil
	})}
	for _, tc := range []struct{ args, legacy []string }{
		{[]string{"sandbox", "bind-slack"}, []string{"bind-slack"}}, {[]string{"github", "install-provider"}, []string{"install-github-provider"}},
		{[]string{"agent", "provision", "github", "name", "--team=team"}, []string{"provision-github", "--", "team", "name"}},
		{[]string{"agent", "provision", "slack", "name", "--team=team"}, []string{"provision-slack", "--", "team", "name"}},
		{[]string{"agent", "provision", "env", "name", "--team=team"}, []string{"sandbox-template", "--", "team", "name"}},
	} {
		var out, stderr, wantOut, wantErr bytes.Buffer
		want := factory.Run(context.Background(), tc.legacy, nil, &wantOut, &wantErr, deps)
		got := dispatch(context.Background(), context.Background(), tc.args, nil, &out, &stderr, deps)
		if !reflect.DeepEqual([]any{got, out.String(), stderr.String()}, []any{want, wantOut.String(), wantErr.String()}) {
			t.Errorf("%q: %d %q %q vs %d %q %q", tc.args, got, &out, &stderr, want, &wantOut, &wantErr)
		}
	}
}

func TestDispatchServeValidatesTeamBeforeServing(t *testing.T) {
	root := t.TempDir()
	team := filepath.Join(root, "team")
	upstream := filepath.Join(root, "upstream")
	os.MkdirAll(filepath.Join(team, "team"), 0700)
	os.Mkdir(upstream, 0700)
	os.WriteFile(filepath.Join(team, "team", "agents.json"), []byte(`{}`), 0600)
	canonicalTeam, err := filepath.EvalSymlinks(team)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	deps := factory.Deps{FactoryRoot: upstream, Runner: factory.RunnerFunc(func(_ context.Context, program string, args []string, _ factory.ExecOptions) ([]byte, error) {
		calls++
		if program != "git" || len(args) < 2 || args[1] != canonicalTeam {
			t.Fatalf("unexpected %s %q", program, args)
		}
		return nil, errors.New("synthetic root rejection")
	})}
	var out, stderr bytes.Buffer
	if dispatch(context.Background(), context.Background(), []string{"serve", "--team=" + team}, nil, &out, &stderr, deps) != 1 || calls != 1 || !strings.Contains(stderr.String(), "git -C failed") {
		t.Fatalf("serve validation %d %q %q", calls, &out, &stderr)
	}
	for _, args := range [][]string{{"serve", "--team=" + team, "--team=" + team}, {"serve", "--team=" + team, "--unknown"}, {"serve", "--help"}} {
		out.Reset()
		stderr.Reset()
		dispatch(context.Background(), context.Background(), args, nil, &out, &stderr, deps)
	}
	if calls != 1 {
		t.Fatal("help/invalid serve invoked external tool")
	}
}
