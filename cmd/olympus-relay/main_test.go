package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunRejectsConfigWithoutLoggingContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture")
	if err := os.WriteFile(path, []byte(`{"dsn":"invalid-fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), path); err == nil || err.Error() != "invalid relay configuration" {
		t.Fatalf("unexpected result %v", err)
	}
}
