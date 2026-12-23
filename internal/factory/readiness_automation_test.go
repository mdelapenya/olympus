package factory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadinessAutomation(t *testing.T) {
	for _, tc := range []struct {
		apply        bool
		status, want string
	}{{false, "ready", ""}, {false, "stale", "missing"}, {false, "slack", "Slack receiver"}, {false, "github", "GitHub receiver"}, {true, "ready", ""}} {
		t.Run(tc.status, func(t *testing.T) {
			root := t.TempDir()
			kit := filepath.Join(root, "kits", "team-context")
			if err := os.MkdirAll(kit, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(kit, "olympus-agent"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			controls := 0
			uploads := 0
			s := Service{FactoryRoot: root, Runner: RunnerFunc(func(ctx context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
				if program != "sbx" {
					t.Fatal(program)
				}
				if args[0] == "secret" {
					return []byte(`{"custom_secrets":[{"env":"SLACK_APP_TOKEN","placeholder":"sbx-cs-1"},{"env":"SLACK_BOT_TOKEN","placeholder":"sbx-cs-2"}]}`), nil
				}
				if args[1] == "--env" {
					controls++
					mode := "check"
					if tc.apply {
						mode = "start"
					}
					if !strings.HasSuffix(strings.Join(args, " "), "olympus-automation "+mode+" my-agent my-app example/project C123") {
						t.Fatalf("bad control arguments %v", args)
					}
					return []byte(tc.status + "\n"), nil
				}
				if !tc.apply {
					t.Fatal("check attempted installation")
				}
				if args[1] == "-i" {
					uploads++
					args = args[1:]
				}
				if args[1] != "worker" || args[2] != "--" || args[3] != "sh" {
					t.Fatal(args)
				}
				cmd := exec.CommandContext(ctx, "sh", args[4:]...)
				cmd.Stdin = opts.Stdin
				cmd.Env = append(os.Environ(), "HOME="+home)
				return cmd.Output()
			})}
			for range 2 {
				err := s.readinessAutomation(context.Background(), "worker", "my-agent", "my-app", "example/project", "C123", tc.apply)
				if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
					t.Fatalf("expected %q got %v", tc.want, err)
				}
			}
			if controls != 2 || (tc.apply && uploads != 1) {
				t.Fatalf("controls=%d uploads=%d", controls, uploads)
			}
		})
	}
}

func TestReadinessAutomationRejectsUnsafeRoster(t *testing.T) {
	s := Service{Runner: RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		t.Fatal("ran before validating roster")
		return nil, nil
	})}
	if s.readinessAutomation(context.Background(), "worker", "builder", "app\nother\tapp", "example/project", "C123", true) == nil {
		t.Fatal("accepted injected roster")
	}
}
