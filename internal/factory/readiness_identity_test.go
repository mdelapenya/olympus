package factory

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func identityFixture(t *testing.T, runtime string) (string, func(bool) error) {
	t.Helper()
	home := t.TempDir()
	guest := filepath.Join(home, "olympus-agent")
	for path, body := range map[string]string{
		guest:                        "#!/bin/sh\n[ \"$*\" = 'team context /workspace/factory-team writer builder' ] || exit 1\necho 'private profile'\n",
		filepath.Join(home, runtime): "#!/bin/sh\nexit 0\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s := Service{Runner: RunnerFunc(func(ctx context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
		if program != "sbx" || strings.Join(args[:5], " ") != "exec worker -- sh -c" {
			t.Fatalf("unexpected identity command: %s %v", program, args[:5])
		}
		args[5] = strings.ReplaceAll(args[5], "/usr/share/sandbox/kit/team-context/olympus-agent", guest)
		cmd := exec.CommandContext(ctx, args[3], args[4:]...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + home + ":/bin:/usr/bin", "FACTORY_UPSTREAM=/workspace/factory-base", "FACTORY_ROLE=writer", "FACTORY_MEMBER=builder"}
		return cmd.Output()
	})}
	return home, func(apply bool) error {
		return s.readinessIdentity(context.Background(), "worker", "builder", "writer", runtime, apply)
	}
}

func TestReadinessIdentityStartup(t *testing.T) {
	for _, tc := range []struct{ runtime, path string }{
		{"codex", ".codex/AGENTS.md"},
		{"codex", ".codex/AGENTS.override.md"},
		{"claude", ".claude/CLAUDE.md"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			home, check := identityFixture(t, tc.runtime)
			file := filepath.Join(home, tc.path)
			if check(false) == nil {
				t.Fatal("missing instructions passed")
			}
			if _, err := os.Stat(filepath.Dir(file)); !os.IsNotExist(err) {
				t.Fatal("check created files")
			}
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			const original = "Pre-existing guidance\nNo trailing newline"
			if err := os.WriteFile(file, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			if err := check(true); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			body := string(data)
			if !strings.HasSuffix(body, original) || strings.Contains(body, "private profile") {
				t.Fatal("lost prior instructions or persisted context")
			}
			for _, want := range []string{"You are builder", "team context /workspace/factory-team writer builder", "/team/builder/soul.md", "/team/builder/portrait.png", "inbox/*.json"} {
				if !strings.Contains(body, want) {
					t.Fatalf("missing %q", want)
				}
			}
			if err := check(false); err != nil {
				t.Fatal(err)
			}
			if err := check(true); err != nil {
				t.Fatal(err)
			}
			stale := strings.Replace(body, "You are builder", "You are other", 1)
			if err := os.WriteFile(file, []byte(stale), 0600); err != nil {
				t.Fatal(err)
			}
			if check(false) == nil {
				t.Fatal("accepted stale identity")
			}
			if err := check(true); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != body {
				t.Fatal("repair changed other instructions")
			}
			if err := os.Remove(filepath.Join(home, "olympus-agent")); err != nil {
				t.Fatal(err)
			}
			if check(false) == nil {
				t.Fatal("accepted missing context command")
			}
		})
	}
}

func TestReadinessIdentityRefusesUnsafeFiles(t *testing.T) {
	home, check := identityFixture(t, "codex")
	dir := filepath.Join(home, ".codex")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "AGENTS.md")
	if err := os.Symlink(filepath.Join(home, "not-created"), file); err != nil {
		t.Fatal(err)
	}
	if check(true) == nil {
		t.Fatal("followed symlink")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	const broken = "<!-- olympus:identity start -->\nKeep this"
	if err := os.WriteFile(file, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	if check(true) == nil {
		t.Fatal("accepted malformed markers")
	}
	if got, err := os.ReadFile(file); err != nil || string(got) != broken {
		t.Fatal("modified malformed file")
	}
}
