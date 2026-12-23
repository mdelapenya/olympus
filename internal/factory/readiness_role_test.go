package factory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriterArtifacts(t *testing.T) {
	for _, arch := range []string{"x86_64", "aarch64"} {
		artifacts, err := writerArtifacts(arch)
		if err != nil || len(artifacts) != 3 {
			t.Fatal(artifacts, err)
		}
		for _, a := range artifacts {
			if !strings.HasPrefix(a.url, "https://") || len(a.digest) != 64 {
				t.Fatalf("unpinned artifact %v", a)
			}
		}
	}
	if _, err := writerArtifacts("unsupported"); err == nil {
		t.Fatal("accepted unknown architecture")
	}
}

func TestWriterVerificationOnly(t *testing.T) {
	var checks []string
	s := Service{
		HTTPClient: &http.Client{Transport: onboardTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("verification must not download tools")
			return nil, nil
		})},
		Runner: RunnerFunc(func(_ context.Context, program string, args []string, options ExecOptions) ([]byte, error) {
			if program != "sbx" || args[0] != "exec" || args[1] != "guest" || options.Stdin != nil {
				t.Fatalf("unexpected command: %s %q", program, args)
			}
			if args[3] == "uname" {
				return []byte("x86_64\n"), nil
			}
			checks = append(checks, args[7])
			if len(checks) > 3 {
				return nil, errors.New("private output")
			}
			return []byte("ready\n"), nil
		}),
	}
	ctx := context.Background()
	if err := s.readinessRole(ctx, "guest", "alice", "engineer", "codex", true); err != nil || len(checks) != 0 {
		t.Fatal("changed a non-writer", err)
	}
	if err := s.readinessRole(ctx, "guest", "alice", "writer", "codex", true); err != nil || strings.Join(checks, ",") != "hugo,node,skills" {
		t.Fatal(checks, err)
	}
	if err := s.readinessRole(ctx, "guest", "alice", "writer", "codex", false); err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("accepted missing tools or disclosed child output", err)
	}
}

func TestWriterDigestRequired(t *testing.T) {
	const payload = "archive"
	s := Service{HTTPClient: &http.Client{Transport: onboardTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})}}
	a := writerArtifact{"test", "https://example.com/archive", "wrong"}
	if r, err := s.writerDownload(context.Background(), a); r != nil || err == nil {
		t.Fatal("accepted a modified archive")
	}
	a.digest = fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
	r, err := s.writerDownload(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if string(data) != payload || err != nil {
		t.Fatal("archive did not round-trip", err)
	}
}

func TestWriterProbe(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, ".codex", "skills")
	for _, skill := range []string{"blog-editor", "blog-keeper", "blog-marketer", "blog-planner", "blog-translator", "blog-writer"} {
		dir := filepath.Join(root, skill)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("name: "+skill+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func() error {
		cmd := exec.Command("sh", "-c", writerScript, "writer", "skills", "digest", "codex", "alice")
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "FACTORY_ROLE=writer", "FACTORY_MEMBER=alice"}
		out, err := cmd.Output()
		if err == nil && string(out) != "ready\n" {
			return errors.New("not ready")
		}
		return err
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "blog-translator", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if check() == nil {
		t.Fatal("incomplete skill set passed verification")
	}
}

func TestWriterInstallRechecksGuest(t *testing.T) {
	const payload = "verified archive"
	a := writerArtifact{"hugo", "https://example.com/archive", fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))}
	downloads, installs, probes := 0, 0, 0
	s := Service{
		HTTPClient: &http.Client{Transport: onboardTransport(func(*http.Request) (*http.Response, error) {
			downloads++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})},
		Runner: RunnerFunc(func(_ context.Context, _ string, args []string, options ExecOptions) ([]byte, error) {
			if args[1] == "-i" {
				data, err := io.ReadAll(options.Stdin)
				if err != nil || string(data) != payload || args[2] != "guest" || args[len(args)-1] != "install" {
					t.Fatal("wrong installation payload")
				}
				installs++
				return nil, nil
			}
			probes++
			if installs == 0 {
				return []byte("missing\n"), nil
			}
			return []byte("ready\n"), nil
		}),
	}
	ensure := func(apply bool) error {
		return s.ensureWriterArtifact(context.Background(), "guest", "alice", "claude", a, apply)
	}
	if ensure(false) == nil || downloads != 0 || installs != 0 {
		t.Fatal("check mode altered the sandbox")
	}
	if err := ensure(true); err != nil || probes != 3 {
		t.Fatalf("missing post-install check, probes %d, err %v", probes, err)
	}
	if err := ensure(true); err != nil || downloads != 1 || installs != 1 {
		t.Fatalf("repeated installation %d %d %v", downloads, installs, err)
	}
}
