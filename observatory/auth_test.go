package observatory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReaderKeyFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "key")
	secret, err := loadReaderKey(file)
	if err != nil || !readerKeyPattern.MatchString(secret) {
		t.Fatal("reader key creation failed")
	}
	reused, err := loadReaderKey(file)
	if err != nil || reused != secret {
		t.Fatal("reader key reuse failed")
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReaderKey(link); err == nil {
		t.Fatal("symlinked key accepted")
	}
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadReaderKey(file); err == nil {
		t.Fatal("group-readable key accepted")
	}
}
