package factory

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fixture(t *testing.T) (string, Deps) {
	t.Helper()
	root, err := canonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	upstream := filepath.Join(root, "factory")
	team := filepath.Join(root, "-team")
	for _, dir := range []string{upstream, filepath.Join(team, "team")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return team, Deps{FactoryRoot: upstream, Runner: RunnerFunc(
		func(_ context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
			want := []string{"-C", team, "rev-parse", "--show-toplevel"}
			if program != "git" || !reflect.DeepEqual(args, want) || options.Inherit {
				t.Fatalf("unexpected command %s %q", program, args)
			}
			return []byte(team + "\n"), nil
		})}
}

func runCLI(t *testing.T, deps Deps, args []string, wantCode int, wantOut, wantErr string) {
	t.Helper()
	var out, stderr bytes.Buffer
	code := Run(context.Background(), args, nil, &out, &stderr, deps)
	if code != wantCode || out.String() != wantOut || stderr.String() != wantErr {
		t.Fatalf("got (%d, %q, %q), want (%d, %q, %q)", code, out.String(), stderr.String(), wantCode, wantOut, wantErr)
	}
}

func TestRosterOutput(t *testing.T) {
	team, deps := fixture(t)
	args := []string{"roster", "--", team}
	runCLI(t, deps, args, 0, "member\tapp\n", "")
	inventory := `{"aa":{"githubApp":"Some-App"},"a1":{"githubApp":"one"},"a-a":{"githubApp":"hyphen"},"a":{"githubApp":"base"},"a-2":{"githubApp":"two"}}`
	if err := os.WriteFile(filepath.Join(team, "team", "agents.json"), []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 0, "member\tapp\na\tbase\na-2\ttwo\na-a\thyphen\na1\tone\naa\tSome-App\n", "")
}

func TestRosterRejectsInventory(t *testing.T) {
	team, deps := fixture(t)
	path := filepath.Join(team, "team", "agents.json")
	tests := []struct{ input, diagnostic string }{
		{`["private"]`, "Invalid team agent inventory."},
		{`null`, "Invalid team agent inventory."},
		{`{"secret":private`, "Invalid JSON in team agent inventory."},
		{`{"bad_name":{"githubApp":"app"}}`, "Invalid GitHub roster metadata."},
		{`{"ok":{"githubApp":"x\ny"}}`, "Invalid GitHub roster metadata."},
		{`{"ok":{}}`, "Invalid GitHub roster metadata."},
		{strings.Repeat(" ", maxMetadata+1), "Invalid metadata file: " + path},
	}
	for _, test := range tests {
		if err := os.WriteFile(path, []byte(test.input), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI(t, deps, []string{"roster", team}, 1, "", "factory: "+test.diagnostic+"\n")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(deps.FactoryRoot, "inventory.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, []string{"roster", team}, 1, "", "factory: Invalid metadata file: "+path+"\n")
}

func TestRosterArgumentsAndCheckout(t *testing.T) {
	team, deps := fixture(t)
	runCLI(t, deps, nil, 0, usage, "")
	runCLI(t, deps, []string{"roster"}, 1, "", "factory: See factory --help for the positional arguments.\n")
	runCLI(t, deps, []string{"roster", team, "--unexpected=private"}, 1, "", "factory: Unknown option '--unexpected'. To specify a positional argument starting with a '-', place it at the end of the command after '--', as in '-- \"--unexpected\"\n")
	runCLI(t, deps, []string{"roster", deps.FactoryRoot}, 1, "", "factory: Use a separate Git checkout for team metadata.\n")
	deps.Runner = RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		return []byte(deps.FactoryRoot), nil
	})
	runCLI(t, deps, []string{"roster", team}, 1, "", "factory: Pass the root of the team Git checkout.\n")
	deps.Runner = RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		return nil, errors.New("private child output")
	})
	runCLI(t, deps, []string{"roster", team}, 1, "", "factory: git -C failed. Check ENROLLMENT.md for recovery.\n")
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestOutputFailure(t *testing.T) {
	var stderr bytes.Buffer
	if code := Run(context.Background(), nil, nil, failingWriter{}, &stderr, Deps{}); code != 1 || stderr.String() != "factory: Could not write command output.\n" {
		t.Fatalf("got (%d, %q)", code, stderr.String())
	}
}

func TestDiscoverFactoryRoot(t *testing.T) {
	t.Setenv("OLYMPUS_FACTORY_ROOT", "")
	root, err := discoverFactoryRoot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "ENROLLMENT.md")); err != nil {
		t.Fatal(err)
	}
	override := t.TempDir()
	t.Setenv("OLYMPUS_FACTORY_ROOT", override)
	if got, err := discoverFactoryRoot(); err != nil || got != override {
		t.Fatalf("got (%q, %v), want %q", got, err, override)
	}
}

func TestRosterOrderAcrossProcessLocales(t *testing.T) {
	team, deps := fixture(t)
	inventory := `{"aa":{"githubApp":"aa"},"a1":{"githubApp":"a1"},"a-a":{"githubApp":"a-a"},"a-2":{"githubApp":"a-2"}}`
	if err := os.WriteFile(filepath.Join(team, "team", "agents.json"), []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, locale := range []string{"en_US.UTF-8", "th_TH.UTF-8"} {
		t.Run(locale, func(t *testing.T) {
			t.Setenv("LC_ALL", locale)
			// Node's en-US fixture order is the native order even when
			// the process locale would make Node sort a1 before a-2.
			runCLI(t, deps, []string{"roster", team}, 0, "member\tapp\na-2\ta-2\na-a\ta-a\na1\ta1\naa\taa\n", "")
		})
	}
}

func TestRosterRejectsSymlinkedTeamDirectory(t *testing.T) {
	team, deps := fixture(t)
	outside := filepath.Join(deps.FactoryRoot, "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "agents.json"), []byte(`{"outside":{"githubApp":"outside"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	metadataDir := filepath.Join(team, "team")
	if err := os.Remove(metadataDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, metadataDir); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, []string{"roster", team}, 1, "", "factory: Invalid metadata file: "+filepath.Join(metadataDir, "agents.json")+"\n")
}

func TestRosterRejectsCheckoutReplacementDuringValidation(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		name := "directory"
		if redirect {
			name = "ancestor-symlink"
		}
		t.Run(name, func(t *testing.T) {
			base, err := canonicalPath(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			upstream := filepath.Join(base, "factory")
			parent := filepath.Join(base, "parent")
			moved := filepath.Join(base, "moved")
			team := filepath.Join(parent, "checkout")
			replacement := filepath.Join(base, "replacement")
			for _, dir := range []string{upstream, filepath.Join(team, "team"), filepath.Join(replacement, "checkout", "team")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(replacement, "checkout", "team", "agents.json"), []byte(`{"outside":{"githubApp":"outside"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			deps := Deps{FactoryRoot: upstream, Runner: RunnerFunc(
				func(context.Context, string, []string, ExecOptions) ([]byte, error) {
					if err := os.Rename(parent, moved); err != nil {
						t.Fatal(err)
					}
					if redirect {
						err = os.Symlink(replacement, parent)
					} else {
						err = os.Rename(replacement, parent)
					}
					if err != nil {
						t.Fatal(err)
					}
					return []byte(team + "\n"), nil
				})}
			runCLI(t, deps, []string{"roster", team}, 1, "", "factory: Pass the root of the team Git checkout.\n")
		})
	}
}

func TestRosterRejectsCaseAliasedCheckouts(t *testing.T) {
	base, err := canonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outer := filepath.Join(base, "factory")
	inner := filepath.Join(outer, "checkout")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "FACTORY")
	if _, err := os.Stat(alias); errors.Is(err, os.ErrNotExist) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	deps := Deps{Runner: RunnerFunc(func(context.Context, string, []string, ExecOptions) ([]byte, error) {
		t.Fatal("overlapping checkouts must be rejected before checkout validation")
		return nil, nil
	})}
	for _, paths := range [][2]string{{alias, outer}, {alias, inner}, {filepath.Join(alias, "checkout"), outer}} {
		deps.FactoryRoot = paths[0]
		runCLI(t, deps, []string{"roster", paths[1]}, 1, "", "factory: Use a separate Git checkout for team metadata.\n")
	}
}

func TestRosterPreservesNELInCheckoutPath(t *testing.T) {
	team, deps := fixture(t)
	named := team + "\u0085"
	if err := os.Rename(team, named); err != nil {
		t.Fatal(err)
	}
	deps.Runner = RunnerFunc(func(_ context.Context, _ string, args []string, _ ExecOptions) ([]byte, error) {
		if args[1] != named {
			t.Fatalf("checkout path = %q, want %q", args[1], named)
		}
		return []byte(named + "\n"), nil
	})
	runCLI(t, deps, []string{"roster", named}, 0, "member\tapp\n", "")
}
