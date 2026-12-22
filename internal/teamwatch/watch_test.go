package teamwatch

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWatchLifecycle(t *testing.T) {
	dir := t.TempDir()
	roster := filepath.Join(dir, "roster.tsv")
	if err := os.WriteFile(roster, []byte("member\tapp\nbuilder\tbuilder-app\nreviewer\treviewer-app\nthird\tthird-app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const repo = "example-org/example-service"
	key := repo + "#213"
	sha := strings.Repeat("a", 40)
	helper := filepath.Join(dir, "pr-watch.sh")
	shared := filepath.Join(dir, "receipts")
	env := map[string]string{
		"PR_WATCH_ROSTER": roster, "PR_WATCH_REPOS": strings.ToUpper(repo) + " " + repo,
		"PR_WATCH_HELPER": helper, "PR_WATCH_STATUS_DIR": shared, "XDG_STATE_HOME": dir,
	}
	open := `[213,"builder-app[bot]","Channel: Slack #team\r\nIssue: none\r\nRevisoras: @reviewer-app\nReviewers: @third-app"]`
	pulls := open
	timestamp := time.Unix(1_000_000, 0)
	delivery, state := "prw.initial", "OPEN"
	watchCode := 0
	deps := Dependencies{
		Env: func(key string) string { return env[key] },
		Now: func() time.Time { return timestamp },
		RunProcess: func(_ context.Context, command string, args []string, cwd string, environ []string) (string, int) {
			switch command {
			case "gh":
				want := []string{"api", "--paginate", "repos/" + repo + "/pulls?state=open&per_page=100", "--jq", ".[] | [.number, .user.login, .body] | @json"}
				if !reflect.DeepEqual(args, want) || cwd != "" {
					t.Fatalf("unexpected discovery %q in %q", args, cwd)
				}
				return pulls, 0
			case "sh":
				want := []string{helper, "watch", repo, "213", "1", "0"}
				if !reflect.DeepEqual(args, want) || !slices.Contains(environ, "PR_WATCH_OWNER=builder") {
					t.Fatalf("unexpected helper arguments %q", args)
				}
				return "head " + sha + "\nstate " + state + "\ndelivery " + delivery + "\n", watchCode
			default:
				t.Fatalf("unexpected process %s", command)
				return "", -1
			}
		},
	}
	run := func(code int, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		if got := Run(context.Background(), args, &out, &diag, deps); got != code {
			t.Fatalf("%v exit %d, want %d, stdout %q, stderr %q", args, got, code, out.String(), diag.String())
		}
		if code == 0 && diag.Len() != 0 {
			t.Fatalf("unexpected stderr %q", diag.String())
		}
		return out.String()
	}
	check := func(want string, args ...string) {
		t.Helper()
		if got := run(0, args...); got != want {
			t.Fatalf("%v output %q, want %q", args, got, want)
		}
	}
	notice := func() string { return key + " " + state + " head " + sha + " delivery " + delivery + "\n" }
	check(key+" builder missing watch receipt\n"+key+" reviewer missing watch receipt\n", "audit")
	check(notice(), "scan", "builder")
	for path, mode := range map[string]os.FileMode{
		filepath.Join(dir, "software-factory", "pr-watch", "team", "builder.json"): 0600,
		filepath.Join(shared, "builder.json"):                                      0640,
	} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s permissions, info=%v err=%v", path, info, err)
		}
	}
	watchCode = 3
	check("", "scan", "builder", "6")
	run(3, "watch", "builder", "0")

	delivery, watchCode = "prw.review", 0
	check(notice(), "scan", "builder")
	timestamp = timestamp.Add(3 * time.Hour)
	check(key+" builder overdue delivery "+delivery+"\n"+key+" builder watch receipt stale\n"+key+" reviewer missing watch receipt\n", "audit")
	check(notice(), "watch", "builder", "0")

	pulls, watchCode = "malformed discovery", 1
	check(key+" watch check failed\n"+repo+" open PR discovery failed\n", "scan", "builder")
	record, err := readReceipt(shared, "builder")
	if err != nil || record.Entries[key].Token != delivery || *record.Entries[key].PendingSince != timestamp.Add(-3*time.Hour).UnixMilli() {
		t.Fatalf("failed delivery lost its pending data: %+v %v", record, err)
	}
	pulls, watchCode = "", 0
	check(notice(), "scan", "builder")
	delivery, state = "prw.final", "MERGED"
	check(notice(), "scan", "builder")
	watchCode = 3
	check("", "scan", "builder")
	record, err = readReceipt(shared, "builder")
	if err != nil || len(record.Entries) != 0 {
		t.Fatalf("did not retire: %+v %v", record, err)
	}

	pulls, watchCode = open, 0
	check(notice(), "scan", "builder")
	pulls = `[213,"other[bot]","Reviewers: @reviewer-app"]`
	check("", "scan", "builder")
}

func TestValidationAndCorruptLocalReceipt(t *testing.T) {
	dir := t.TempDir()
	roster := filepath.Join(dir, "roster.tsv")
	if err := os.WriteFile(roster, []byte("member\tapp\nbuilder\tbuilder-app\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"PR_WATCH_ROSTER": roster, "PR_WATCH_REPOS": "org/repo", "XDG_STATE_HOME": dir}
	deps := Dependencies{
		Env: func(key string) string { return env[key] },
		RunProcess: func(context.Context, string, []string, string, []string) (string, int) {
			t.Fatal("invalid input ran process")
			return "", -1
		},
	}
	run := func(code int, args ...string) {
		t.Helper()
		var out, diag bytes.Buffer
		if got := Run(context.Background(), args, &out, &diag, deps); got != code || out.Len() != 0 || diag.Len() == 0 {
			t.Fatalf("%v exit %d stdout %q stderr %q", args, got, out.String(), diag.String())
		}
	}
	run(2, "audit", "builder")
	run(2, "scan", "unknown")
	run(2, "watch", "builder", "-1")
	env["PR_WATCH_REPOS"] = "../repo"
	run(2, "scan", "builder")
	env["PR_WATCH_REPOS"] = "org/repo"
	local := filepath.Join(dir, "software-factory", "pr-watch", "team")
	if err := os.MkdirAll(local, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(local, "builder.json")
	raw := []byte(`{"entries":[],"updatedAt":1}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run(1, "scan", "builder")
	if saved, err := os.ReadFile(path); err != nil || !bytes.Equal(saved, raw) {
		t.Fatalf("corrupt receipt overwritten: %q %v", saved, err)
	}
}
