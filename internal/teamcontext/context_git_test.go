package teamcontext

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRealGitPinnedContext(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git is required for the local repository fixture")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	env := append(gitEnvironment(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(dir, file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	upstream, foreign, extension := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{upstream, foreign} {
		git(dir, "init", "-q")
		git(dir, "config", "user.name", "Factory Fixture")
		git(dir, "config", "user.email", "fixture@example.invalid")
	}
	write(upstream, "NORMS.md", "pinned norms\n")
	write(upstream, "LOOPS.md", "pinned loops\n")
	git(upstream, "add", "NORMS.md", "LOOPS.md")
	git(upstream, "commit", "-qm", "Pinned fixture")
	pin := git(upstream, "rev-parse", "HEAD")
	write(extension, "factory.json", `{"version":1,"upstreamCommit":"`+pin+`"}`)
	write(extension, "NORMS.md", "extension norms\n")
	write(upstream, "NORMS.md", "replacement norms\n")
	git(upstream, "commit", "-qam", "Replacement fixture")
	replacement := git(upstream, "rev-parse", "HEAD")
	write(upstream, "NORMS.md", "uncommitted norms\n")
	t.Setenv("FACTORY_UPSTREAM", upstream)
	want := "# Factory context\n\nUpstream revision: " + pin + "\n\n" +
		"## Upstream · NORMS.md\n\npinned norms\n\n" +
		"## Upstream · LOOPS.md\n\npinned loops\n\n" +
		"## Team extension · NORMS.md\n\nextension norms\n"
	check := func(t *testing.T) {
		t.Helper()
		var out, diag bytes.Buffer
		code := RunTeam(context.Background(), "olympus", []string{"context", extension, "engineer"}, &out, &diag, Dependencies{})
		if code != 0 || out.String() != want || diag.Len() != 0 {
			t.Fatalf("code %d, stdout %q, stderr %q", code, &out, &diag)
		}
	}
	t.Run("success", check)
	t.Run("replacement ref", func(t *testing.T) {
		git(upstream, "replace", pin, replacement)
		check(t)
	})
	t.Run("repository override", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(foreign, ".git"))
		t.Setenv("GIT_WORK_TREE", foreign)
		t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(foreign, ".git", "objects"))
		check(t)
	})
}
