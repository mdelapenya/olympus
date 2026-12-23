package factory

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestReadinessCLI(t *testing.T) {
	for _, tc := range []struct{ mode, problem string }{
		{"prepare", ""}, {"verify", ""}, {"verify", "slack"}, {"prepare", "replacement"}, {"prepare", "settings"},
	} {
		t.Run(tc.mode+"/"+tc.problem, func(t *testing.T) {
			h := adoptionFixture(t)
			ctx := context.Background()
			if _, err := h.service.ApplyAdoption(ctx, h.plan(t, AdoptInput{Sandbox: "worker-c", SandboxID: "id-c", Runtime: "codex", Role: "engineer"})); err != nil {
				t.Fatal(err)
			}
			kit := filepath.Join(h.service.FactoryRoot, "kits", "team-context")
			if err := os.MkdirAll(kit, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(kit, "olympus-agent"), []byte("test"), 0700); err != nil {
				t.Fatal(err)
			}
			base := h.service.Runner
			var actions []string
			deps := Deps{FactoryRoot: h.service.FactoryRoot, Runner: RunnerFunc(func(ctx context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
				if program == "sbx" && args[0] == "exec" {
					if opts.Stdin != nil {
						t.Fatal("unexpected install")
					}
					if slices.Contains(args, "olympus-identity") {
						actions = append(actions, args[len(args)-1])
						if tc.problem == "replacement" {
							h.boxes = strings.Replace(h.boxes, "id-c", "different", 1)
						}
						if tc.problem == "settings" {
							if err := os.WriteFile(filepath.Join(h.team, "factory.json"), []byte(strings.Replace(adoptSettings, "C123", "C999", 1)), 0600); err != nil {
								t.Fatal(err)
							}
						}
						return []byte("ready"), nil
					}
					if slices.Contains(args, "olympus-install") {
						actions = append(actions, "probe")
						return []byte("installed"), nil
					}
					if i := slices.Index(args, "olympus-automation"); i >= 0 {
						actions = append(actions, args[i+1])
						if tc.problem == "slack" {
							return []byte("slack"), nil
						}
						return []byte("ready"), nil
					}
				}
				return base.Run(ctx, program, args, opts)
			})}
			args := []string{"agent", tc.mode, "gamma", "--team", h.team}
			want := []string{"apply", "probe", "start"}
			if tc.mode == "verify" {
				args = append(args, "--ready")
				want = []string{"check", "check"}
			}
			if tc.problem == "settings" || tc.problem == "replacement" {
				want = want[:1]
			}
			var stderr bytes.Buffer
			status := RunCanonical(ctx, args, nil, io.Discard, &stderr, deps)
			if (status == 0) != (tc.problem == "") || !slices.Equal(actions, want) {
				t.Fatalf("status %d, actions %v, error %s", status, actions, stderr.String())
			}
		})
	}
}
