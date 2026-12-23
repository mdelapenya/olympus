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

func TestCanonicalServeTeamParser(t *testing.T) {
	c, _ := joinedFixture(t)
	cfg, collection, err := parseServe([]string{"--mapping=private.json", "--team=" + c.Root, "--probe-dir", c.Root})
	if err != nil || collection.Root != c.Root || collection.Mapping == "" || cfg.ProfilesRoot != c.Root || cfg.ReadActivity == nil {
		t.Fatalf("joined parser: %+v %+v %v", cfg, collection, err)
	}
	for _, args := range [][]string{
		{c.Root, "--team", c.Root}, {"--team", c.Root, "--team=" + c.Root},
		{"--team", c.Root, "--profiles", c.Root}, {"--team"}, {"--team="},
		{"--team", c.Root, "--unknown"}, {"--mapping=x", "--mapping=y"},
		{"--team", c.Root, "extra"}, {"--team", c.Root, "--login=true"},
	} {
		if _, _, err := parseServe(args); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
	t.Chdir(c.Root)
	_, collection, err = parseServe(nil)
	if err != nil || collection.Root != c.Root {
		t.Fatalf("cwd team: %v", err)
	}
	t.Chdir(t.TempDir())
	if _, _, err := parseServe(nil); err == nil {
		t.Fatal("guessed team outside cwd")
	}
	_, collection, err = parseServe([]string{"--", "team=literal"})
	if err != nil || !strings.HasSuffix(collection.Root, "team=literal") {
		t.Fatal("operand changed after --")
	}
}

func TestServeTeamRootForCanonicalDispatcher(t *testing.T) {
	c, _ := joinedFixture(t)
	if root, err := ServeTeamRoot([]string{"--team", c.Root}); err != nil || root != c.Root {
		t.Fatalf("root=%q err=%v", root, err)
	}
	if root, err := ServeTeamRoot([]string{"--mapping", "private.json"}); err != nil || root != "" {
		t.Fatalf("mapping root=%q err=%v", root, err)
	}
	if _, err := ServeTeamRoot([]string{"--team", c.Root, "--team", c.Root}); err == nil {
		t.Fatal("unvalidated repeated targeting")
	}
}
