package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestWorkerProcess is re-executed by the synthetic transport below. The
// guest receives only the wire protocol and its own temporary home.
func TestWorkerProcess(t *testing.T) {
	if len(os.Args) < 2 || os.Args[len(os.Args)-1] != "pilot-guest" {
		return
	}
	if Guest(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func TestLocalPilot(t *testing.T) {
	for _, runtime := range []string{"claude", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			t.Setenv("OLYMPUS_REVIEW_TOKEN", "private-fixture")
			git := func(root string, args ...string) string {
				cmd := exec.Command("git", args...)
				cmd.Dir = root
				data, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%v %v %s", args, err, data)
				}
				return strings.TrimSpace(string(data))
			}
			write := func(path, body string) {
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			write(filepath.Join(dir, "connect"), fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestWorkerProcess$ -- pilot-guest\n", bin))
			write(filepath.Join(dir, runtime), `#!/bin/sh
set -eu
test -z "${OLYMPUS_REVIEW_TOKEN:-}"
echo "$@" >> "$HOME/calls"
if grep -q '^+correct$'; then
 echo '{"Verdict":"APPROVE","Body":"Verified correction"}'
else
 echo '{"Verdict":"REQUEST_CHANGES","Body":"Fix answer"}'
fi
`)
			repo := filepath.Join(dir, "service")
			git(dir, "init", "-q", "-b", "main", repo)
			git(dir, "config", "--global", "url."+repo+".insteadOf", "https://github.com/sample/service.git")
			git(repo, "config", "user.name", "Writer")
			git(repo, "config", "user.email", "writer@example.invalid")
			git(repo, "commit", "-q", "--allow-empty", "-m", "base")
			baseID := git(repo, "rev-parse", "HEAD")
			work := filepath.Join(dir, "issue-1")
			git(repo, "worktree", "add", "-q", "-b", "issue-1", work)
			commit := func(value string) string {
				write(filepath.Join(work, "answer"), value+"\n")
				git(work, "add", "answer")
				git(work, "commit", "-qm", "address request")
				return git(work, "rev-parse", "HEAD")
			}
			first := commit("wrong")
			f := setup()
			p := f.Pulls[1]
			p.Head = first
			p.Base = baseID
			f.Pulls[1] = p
			for id, r := range f.Requests {
				r.Head = first
				f.Requests[id] = r
			}
			tick := func() *Job {
				e := f.restart()
				e.Policy.Runtime = runtime
				if taskDir := os.Getenv("OLYMPUS_TEST_BEADS"); taskDir != "" {
					e.store = beads{taskDir, e.Policy.Handle}
				}
				e.worker = bridge{filepath.Join(dir, "connect")}
				if err := e.cycle(t.Context()); err != nil {
					t.Fatal(err, f.events)
				}
				return e.Jobs[1]
			}
			tick()
			j := tick()
			if j.Verdict != "REQUEST_CHANGES" {
				t.Fatal(j)
			}
			p.Head = commit("correct")
			f.Pulls[1] = p
			f.Requests = nil
			tick()
			j = tick()
			tick()
			if j.Verdict != "APPROVE" || j.Head != git(work, "rev-parse", "HEAD") || j.Phase != "complete" || git(work, "status", "--porcelain") != "" {
				t.Fatal(j)
			}
			git(repo, "merge", "--ff-only", j.Head)
			if git(repo, "rev-parse", "HEAD") != p.Head {
				t.Fatal("merge mismatch")
			}
			git(repo, "worktree", "remove", work)
			git(repo, "branch", "-d", "issue-1")
			p.Open = false
			f.Pulls[1] = p
			tick()
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || strings.Count(string(calls), "\n") != 2 {
				t.Fatal(err, string(calls))
			}
			var journal Journal
			if json.Unmarshal(f.disk, &journal) != nil || strings.Contains(string(f.disk), "private-fixture") || strings.Contains(string(f.disk), "Fix answer") {
				t.Fatal("journal")
			}
			for i, tc := range []struct{ script, reason string }{{"echo 'private-fixture not logged in' >&2; exit 1", "not logged in"}, {"echo private-fixture", "invalid reply"}} {
				write(filepath.Join(dir, runtime), "#!/bin/sh\ncat >/dev/null\n"+tc.script+"\n")
				job := Job{Pull: p, Execution: fmt.Sprintf("failure%d", i)}
				cfg := policy()
				cfg.Runtime = runtime
				b := bridge{filepath.Join(dir, "connect")}
				released := false
				if _, err := b.run(t.Context(), cfg, job, func() error { released = true; return nil }); err == nil || !released {
					t.Fatal(err, released)
				}
				req := request{Repo: cfg.Repo, Head: p.Head, Base: p.Base, Runtime: runtime, Execution: job.Execution, Seconds: cfg.TimeoutSeconds}
				data, err := os.ReadFile(filepath.Join(dir, ".local", "state", "olympus", "executions", key(req)+".json.failure"))
				var reason string
				if err != nil || json.Unmarshal(data, &reason) != nil || reason != tc.reason {
					t.Fatal(err, reason)
				}
				job.Phase = "running"
				if _, err := b.run(t.Context(), cfg, job, func() error { t.Fatal("second release"); return nil }); err == nil {
					t.Fatal("failure used as verdict")
				}
			}
			t.Logf("runtime=%s reviews=%d merged=%s cleanup=verified", runtime, len(f.Reviews), p.Head)
		})
	}
}
