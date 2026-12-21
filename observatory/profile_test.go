package observatory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProfileFilesRejectSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	team := filepath.Join(root, "team")
	alias := filepath.Join(team, "agent")
	filename := filepath.Join(alias, "soul.md")
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(alias, 0700); err != nil {
		t.Fatal(err)
	}
	write(filename, []byte("profile"))
	if data, ok := readProfile(root, "Agent", false); !ok || string(data) != "profile" {
		t.Fatalf("profile %q, %t", data, ok)
	}
	write(filepath.Join(alias, "portrait.png"), []byte("bad PNG"))
	if _, ok := readProfile(root, "Agent", true); ok {
		t.Fatal("invalid PNG accepted")
	}
	write(filepath.Join(outside, "soul.md"), []byte("secret"))
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "soul.md"), filename); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProfile(root, "Agent", false); ok {
		t.Fatal("symlinked file accepted")
	}
	if err := os.RemoveAll(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, alias); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProfile(root, "Agent", false); ok {
		t.Fatal("symlinked alias accepted")
	}
	if err := os.RemoveAll(team); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, team); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProfile(root, "Agent", false); ok {
		t.Fatal("symlinked team accepted")
	}
}
