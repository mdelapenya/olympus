package observatory

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestObservatoryCLI(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"observatory", "--help"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "observatory probe observe") || stderr.Len() != 0 {
		t.Fatalf("invalid help result %d", code)
	}
	stdout.Reset()
	if code := Run(context.Background(), []string{"observatory", "probe", "observe", "-1", "git"}, &stdout, &stderr); code != 1 || stdout.Len() != 0 || stderr.String() != "probe failed\n" {
		t.Fatalf("invalid probe result %d", code)
	}
	t.Setenv("OLYMPUS_READER_KEY_FILE", "fake.key")
	team := t.TempDir()
	cfg, _, err := parseServe([]string{team})
	if err != nil || cfg.ProfilesRoot != team || cfg.ReaderKeyFile != "" {
		t.Fatal("team mode reader settings")
	}
	cfg, collection, err := parseServe([]string{"--probe-dir", team, "--mapping", "private.json", "--profiles", team})
	if err != nil || cfg.ProfilesRoot != team || cfg.ReaderKeyFile != "fake.key" || collection.ProbeDir != team || cfg.ReadActivity == nil {
		t.Fatal("mapping mode reader settings")
	}
}
