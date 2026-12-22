package teamcontext

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestLimitedBufferCapsCopy(t *testing.T) {
	var out limitedBuffer
	source := strings.NewReader(strings.Repeat("x", 2*maxBytes))
	// A LimitedReader supplies only Read, so io.Copy would use a
	// bytes.Buffer's promoted ReadFrom if the destination had one.
	written, err := io.Copy(&out, io.LimitReader(source, 2*maxBytes))
	if err == nil || written != maxBytes || out.buffer.Len() != maxBytes || source.Len() == 0 {
		t.Fatalf("copied %d bytes, buffered %d, unread %d, error %v",
			written, out.buffer.Len(), source.Len(), err)
	}
}

func TestContext(t *testing.T) {
	upstream, extension := t.TempDir(), t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, upstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTORY_UPSTREAM", relative)
	t.Setenv("GIT_DIR", "/untrusted/repository")
	t.Setenv("GIT_NO_REPLACE_OBJECTS", "0")

	write := func(dir, file, body string) {
		t.Helper()
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pin := strings.Repeat("a", 64)
	write(extension, "factory.json", `{"version":1,"upstreamCommit":"`+pin+`"}`)
	write(upstream, "NORMS.md", "uncommitted factory change")
	write(extension, "NORMS.md", "\ufefflocal team policy\n")
	write(extension, "roles/engineer.md", "local role policy")
	write(extension, "team/builder/soul.md", "local member policy")
	type reply struct {
		args []string
		body string
	}
	replies := []reply{
		{[]string{"rev-parse", "--verify", pin + "^{commit}"}, pin + "\n"},
		{[]string{"ls-tree", "-r", "--name-only", pin}, "LOOPS.md\nNORMS.md\nteam/builder/README.md\n"},
		{[]string{"show", pin + ":NORMS.md"}, " original factory norms\n"},
		{[]string{"show", pin + ":LOOPS.md"}, "original factory loops\n\n"},
		{[]string{"show", pin + ":team/builder/README.md"}, "upstream member policy\n"},
	}
	fake := func(index *int, override func(int) ([]byte, error)) Dependencies {
		return Dependencies{Git: func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
			t.Helper()
			i := *index
			*index = i + 1
			if i >= len(replies) || dir != upstream || !reflect.DeepEqual(replies[i].args, args) {
				t.Fatalf("unexpected pinned read in %q: %v", dir, args)
			}
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("missing Git deadline")
			}
			for _, entry := range []string{"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_ALLOW_PROTOCOL="} {
				if !slices.Contains(env, entry) {
					t.Errorf("missing Git environment setting %s", entry)
				}
			}
			if slices.Contains(env, "GIT_DIR=/untrusted/repository") || slices.Contains(env, "GIT_NO_REPLACE_OBJECTS=0") {
				t.Fatal("inherited unsafe Git environment")
			}
			if override != nil && i < 3 {
				return override(i)
			}
			return []byte(replies[i].body), nil
		}}
	}
	run := func(args []string, deps Dependencies) (int, string, string) {
		var out, diag bytes.Buffer
		code := RunTeam(context.Background(), "olympus-agent", append([]string{"context"}, args...), &out, &diag, deps)
		return code, out.String(), diag.String()
	}
	args := []string{extension, "engineer", "builder"}
	index := 0
	code, out, diag := run(args, fake(&index, nil))
	want := "# Factory context\n\nUpstream revision: " + pin + "\n\n" +
		"## Upstream · NORMS.md\n\noriginal factory norms\n\n" +
		"## Upstream · LOOPS.md\n\noriginal factory loops\n\n" +
		"## Upstream · team/builder/README.md\n\nupstream member policy\n\n" +
		"## Team extension · NORMS.md\n\nlocal team policy\n\n" +
		"## Team extension · roles/engineer.md\n\nlocal role policy\n\n" +
		"## Team extension · team/builder/soul.md\n\nlocal member policy\n"
	if code != 0 || diag != "" || out != want || index != len(replies) {
		t.Fatalf("code %d, stdout %q, stderr %q, calls %d", code, out, diag, index)
	}
	for _, tc := range []struct {
		name, diagnostic string
		call             int
		data             string
		err              error
	}{
		{"missing pin", "Pinned factory commit is missing", 0, "", errors.New("private child stderr")},
		{"indirect pin", "must name a commit directly", 0, strings.Repeat("b", 64), nil},
		{"missing loops", "predates reusable norms and loops", 1, "NORMS.md", nil},
		{"oversized tree", "Could not read the pinned factory tree", 1, strings.Repeat("x", maxBytes+1), nil},
		{"oversized blob", "Could not read pinned factory context", 2, strings.Repeat("x", maxBytes+1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			index := 0
			code, out, diag := run(args, fake(&index, func(i int) ([]byte, error) {
				if i == tc.call {
					return []byte(tc.data), tc.err
				}
				return []byte(replies[i].body), nil
			}))
			if code != 1 || out != "" || !strings.Contains(diag, tc.diagnostic) || strings.Contains(diag, "private child stderr") {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, diag)
			}
		})
	}
	if err := os.Symlink(filepath.Join(upstream, "NORMS.md"), filepath.Join(extension, "ORG.md")); err != nil {
		t.Fatal(err)
	}
	index = 0
	code, out, diag = run(args, fake(&index, nil))
	if code != 1 || out != "" || !strings.Contains(diag, "regular file inside the extension: ORG.md") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, diag)
	}
	code, out, diag = run([]string{extension, "../engineer"}, Dependencies{})
	if code != 1 || out != "" || !strings.Contains(diag, "usage:") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, diag)
	}
}

func TestUpstreamDefaultsToCheckout(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "docs")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: elsewhere\n"), 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FACTORY_UPSTREAM", "")
	t.Chdir(nested)
	dir, err := upstreamDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil || dir != canonical {
		t.Fatalf("upstreamDir() = %q, %v; want %q", dir, err, canonical)
	}
}
