package observatory

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestObserveOpaqueGitMetadata(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "workspace")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	run := func(_ context.Context, dir, bin string, args []string, _ io.Reader, limit int64) ([]byte, error) {
		if dir != root || bin != "git" || limit != 4<<20 || args[0] != "--no-optional-locks" {
			return nil, fmt.Errorf("unexpected command")
		}
		switch args[3] {
		case "worktree":
			return []byte("worktree " + root + "\x00HEAD x\x00\x00worktree /missing\x00prunable gone\x00\x00"), nil
		case "status":
			return []byte(" D private-file\x00"), nil
		case "reflog":
			return []byte(strings.Repeat("a", 40) + " commit (initial): PRIVATE\n"), nil
		}
		return nil, fmt.Errorf("unexpected args")
	}
	p := Probe{Run: run}
	result, err := p.Observe(context.Background(), alias, 1, false)
	if err != nil || result.Total != 1 || result.Skipped != 0 || len(result.Trees) != 1 || result.Activity != nil {
		t.Fatalf("unexpected result %+v, %v", result, err)
	}
	tree := result.Trees[0]
	if tree.ID != digestString(root) || tree.Head != digestString(strings.Repeat("a", 40)) || !tree.Commit || tree.Files != 1 || tree.Fingerprint != digestString(`[" D private-file",null,null]`) {
		t.Fatalf("unexpected tree %+v", tree)
	}
}

func TestCommandBounds(t *testing.T) {
	out, err := RunCommand(context.Background(), t.TempDir(), "/bin/sh", []string{"-c", "printf abc"}, nil, 3)
	if err != nil || string(out) != "abc" {
		t.Fatalf("unexpected output %q, %v", out, err)
	}
	out, err = RunCommand(context.Background(), t.TempDir(), "/bin/sh", []string{"-c", "printf abcd; printf private >&2"}, nil, 3)
	if err != errProbe || out != nil {
		t.Fatalf("unexpected oversized output %q, %v", out, err)
	}
}

func TestFingerprintPresentFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "present")
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1_700_000_000, 125_000_000)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	p := Probe{Run: func(_ context.Context, _, _ string, args []string, _ io.Reader, _ int64) ([]byte, error) {
		if args[3] == "status" {
			return []byte(" M present\x00"), nil
		}
		return nil, nil
	}}
	tree, err := p.sampleTree(context.Background(), root)
	want := digestString(`[" M present",1700000000125,3]`)
	if err != nil || tree.Files != 1 || tree.Fingerprint != want {
		t.Fatalf("unexpected present-file sample %+v, %v", tree, err)
	}
}

func TestTimestampOutsideUnixNanoRange(t *testing.T) {
	for _, seconds := range []int64{-12_000_000_000, 12_000_000_000} {
		got := statTimestamp(time.Unix(seconds, 125_500_000))
		want := float64(seconds*1000) + 125.5
		if got != want {
			t.Errorf("timestamp for Unix seconds %d = %v, want %v", seconds, got, want)
		}
	}
}
