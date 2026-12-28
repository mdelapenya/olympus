package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func TestAuthorProcess(t *testing.T) {
	if os.Args[len(os.Args)-1] != "pilot-author" {
		return
	}
	os.Setenv("OLYMPUS_CHECK", filepath.Join(os.Getenv("HOME"), "check"))
	if AuthorGuest(context.Background(), os.Stdin, os.Stdout) != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// Local Git is real. Only GitHub, Slack, the model commands and (unless
// explicitly selected) the Beads service are substituted.
type world struct {
	evidence                               []map[string]any
	t                                      *testing.T
	root, repo, branch, base, body, merged string
	reviews                                []map[string]any
	messages                               []message
	triggers, merges, opens                int
	actor                                  int
}

func (w *world) git(args ...string) string {
	cmd := exec.Command("git", args...)
	cmd.Dir = w.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("%v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}
func (w *world) pr() map[string]any {
	state := "open"
	if w.merged != "" {
		state = "closed"
	}
	ref := func(branch, sha string) any {
		return map[string]any{"ref": branch, "sha": sha, "repo": map[string]string{"full_name": "sample/service"}}
	}
	head := ""
	if w.merged != "" {
		head = w.reviews[len(w.reviews)-1]["commit_id"].(string)
	} else {
		head = w.git("rev-parse", w.branch)
	}
	return map[string]any{"number": 12, "state": state, "body": w.body, "merged": w.merged != "", "merge_commit_sha": w.merged, "mergeable": true, "mergeable_state": "clean", "user": map[string]string{"login": "writer"}, "head": ref(w.branch, head), "base": ref("main", w.base), "changed_files": 1}
}
func (w *world) RoundTrip(req *http.Request) (*http.Response, error) {
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	var body map[string]string
	if req.Body != nil && req.Method != "GET" {
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			w.t.Fatal(err)
		}
	}
	var out any
	path := strings.TrimPrefix(req.URL.Path, "/repos/sample/service")
	switch path {
	case "/graphql":
		out = map[string]any{"data": map[string]any{"viewer": map[string]string{"login": token}}}
	case "/api/auth.test":
		out = map[string]any{"ok": true, "team_id": "T1", "user_id": token}
	case "/api/conversations.replies":
		var messages []message
		for _, m := range w.messages {
			if m.Thread == req.URL.Query().Get("ts") || m.Ts == req.URL.Query().Get("ts") {
				messages = append(messages, m)
			}
		}
		out = map[string]any{"ok": true, "messages": messages}
	case "/api/conversations.history":
		w.t.Fatal("managed request should use its original thread")
		out = map[string]any{"ok": true, "messages": w.messages}
	case "/api/chat.postMessage":
		ts := fmt.Sprintf("100.%d", len(w.messages)+1)
		if token == "U1" && strings.HasPrefix(body["text"], "<@U2> ") {
			w.triggers++
		}
		w.messages = append(w.messages, message{Ts: ts, Thread: body["thread_ts"], User: token, Text: body["text"]})
		out = map[string]any{"ok": true, "channel": "C1", "ts": ts}
	case "/issues", "/issues/7":
		item := map[string]any{"number": 7, "state": "open", "title": "Write the answer", "body": "Use src/answer", "created_at": "2026-01-01T09:00:00Z", "updated_at": "2026-01-01T10:00:00Z", "user": map[string]any{"login": "operator", "id": 43}, "labels": []any{map[string]string{"name": "ship"}}}
		out = item
		if path == "/issues" {
			out = []any{item}
		}
	case "/issues/7/events":
		out = []any{map[string]any{"id": 413, "event": "labeled", "actor": map[string]any{"login": "operator", "id": w.actor}, "label": map[string]string{"name": "ship"}, "created_at": "2026-01-01T10:00:00Z"}}
	case "/pulls":
		if req.Method == "POST" {
			if token != "writer" {
				w.t.Fatal("wrong author")
			}
			w.opens++
			w.branch = body["head"]
			w.body = body["body"]
			out = w.pr()
		} else if w.branch == "" || w.merged != "" {
			out = []any{}
		} else {
			out = []any{w.pr()}
		}
	case "/pulls/12":
		out = w.pr()
	case "/issues/12/comments":
		if req.Method == "POST" {
			if token != "writer" {
				w.t.Fatal("wrong verification actor")
			}
			msg := map[string]any{"id": 99, "user": map[string]string{"login": "writer"}, "body": body["body"], "html_url": "https://github.com/sample/service/pull/12#issuecomment-99"}
			w.evidence = append(w.evidence, msg)
			out = msg
		} else if w.evidence != nil {
			out = w.evidence
		} else {
			out = []any{}
		}
	case "/pulls/12/reviews":
		if req.Method == "POST" {
			if token != "reader" || body["commit_id"] != w.git("rev-parse", w.branch) {
				w.t.Fatal("wrong review target")
			}
			id := len(w.reviews) + 1
			state := map[string]string{"REQUEST_CHANGES": "CHANGES_REQUESTED", "APPROVE": "APPROVED"}[body["event"]]
			review := map[string]any{"submitted_at": "2026-01-02T10:00:00Z", "id": id, "commit_id": body["commit_id"], "body": body["body"], "state": state, "user": map[string]string{"login": token}, "html_url": fmt.Sprintf("https://github.com/sample/service/pull/12#pullrequestreview-%d", id)}
			w.reviews = append(w.reviews, review)
			out = review
		} else {
			out = w.reviews
		}
	case "/pulls/12/merge":
		if req.Method != "PUT" || token != "writer" || len(w.reviews) != 2 || body["sha"] != w.git("rev-parse", w.branch) || w.reviews[1]["state"] != "APPROVED" {
			w.t.Fatal("unsafe merge")
		}
		w.merges++
		w.git("merge", "--squash", body["sha"])
		w.git("commit", "-qm", "merged")
		w.merged = w.git("rev-parse", "HEAD")
		out = map[string]any{"merged": true, "sha": w.merged}
	default:
		w.t.Fatal("unexpected API", path)
	}
	data, err := json.Marshal(out)
	if err != nil {
		w.t.Fatal(err)
	}
	return response(string(data)), nil
}

func TestAutonomousLifecycle(t *testing.T) {
	for _, runtime := range []string{"claude", "codex"} {
		t.Run(runtime, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			t.Setenv("PATH", root+":"+os.Getenv("PATH"))
			w := &world{t: t, root: root, repo: filepath.Join(root, "service"), reviews: []map[string]any{}, messages: []message{}, actor: 99}
			if err := os.MkdirAll(filepath.Join(w.repo, "src"), 0700); err != nil {
				t.Fatal(err)
			}
			w.git("init", "-q", "-b", "main")
			w.git("config", "--global", "url."+w.repo+".insteadOf", "https://github.com/sample/service.git")
			w.git("config", "user.name", "Operator")
			w.git("config", "user.email", "fixture@example.invalid")
			write := func(path, body string) {
				if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("service/src/answer", "initial\n")
			w.git("add", ".")
			w.git("commit", "-qm", "base")
			w.base = w.git("rev-parse", "HEAD")
			cfg := policy()
			cfg.Lifecycle = Lifecycle{Enabled: true, AutoMerge: true, Requester: "operator", RequesterID: 43, Human: "U4", Label: "ship", Base: "main", Scope: "src", Writer: "builder", Guest: "other", SandboxID: "author-id", Runtime: runtime, MaxRounds: 2, MaxRuns: 2}
			if runtime == "codex" {
				cfg.Runtime = "claude"
			}
			if !cfg.valid() {
				t.Fatal("policy")
			}
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			write("connect", fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestWorkerProcess$ -- pilot-guest\n", bin))
			write("connect-author", fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestAuthorProcess$ -- pilot-author\n", bin))
			write("check", "#!/bin/sh\ntest -s src/answer && test -z \"$OLYMPUS_AUTHOR_TOKEN\"\n")
			write(runtime, `#!/bin/sh
set -eu
test -z "${OLYMPUS_AUTHOR_TOKEN:-}"
if grep -q 'Fix answer' ; then echo correct >src/answer; else echo wrong >src/answer; fi
echo author >>"$HOME/calls"
`)
			write(cfg.Runtime, `#!/bin/sh
set -eu
if grep -q '^+correct$'; then
 echo '{"Verdict":"APPROVE","Body":"Checks passed"}'
else
 echo '{"Verdict":"REQUEST_CHANGES","Body":"Fix answer"}'
fi
echo reviewer >>"$HOME/calls"
`)
			t.Setenv("OLYMPUS_AUTHOR_TOKEN", "private-fixture")
			client := &http.Client{Transport: w}
			reviewer := service{cfg, "reader", "U2", "history", client}
			writer := service{cfg, "writer", "U1", "history", client}
			state := Journal{Policy: cfg, Version: 1, Receipts: map[string]Receipt{}, Jobs: map[int]*Job{}, Writes: map[string]string{}}
			file := filepath.Join(root, "journal")
			f := setup()
			var authorStore, reviewStore tasks = f, f
			if dir := os.Getenv("OLYMPUS_TEST_BEADS"); dir != "" {
				cfg.Team += "-" + runtime
				state.Policy = cfg
				authorStore = beads{dir, cfg.Lifecycle.Writer}
				reviewStore = beads{dir, cfg.Handle}
			}
			ready := func(context.Context) error { return nil }
			paused := func() bool { return false }
			// Drop the first save at each boundary and reconstruct from disk.
			lost := map[string]bool{"staged": true, "pushed": true, "publishing": true, "closing": true}
			tick := func() {
				e := engine{ready, &state, reviewer, reviewStore, bridge{filepath.Join(root, "connect")}, func() error {
					phase := ""
					if d := state.Issues[7]; d != nil {
						phase = d.Phase
					}
					if j := state.Jobs[12]; j != nil && j.Phase == "publishing" {
						phase = j.Phase
					}
					if lost[phase] {
						delete(lost, phase)
						return invalid
					}
					if err := privatejson.Write(file, state, 0600); err != nil {
						return err
					}
					f.disk, _ = os.ReadFile(file)
					return nil
				}, time.Now, paused}
				c := coordinator{&e, writer, repository{filepath.Join(root, "objects"), w.repo, "", "writer"}, bridge{filepath.Join(root, "connect-author")}, authorStore, ready, paused}
				err := e.cycle(t.Context())
				if err == nil {
					err = c.cycle(t.Context())
				}
				if err != nil && err != invalid {
					t.Fatal(err, state.Issues[7])
				}
				state = Journal{}
				if err := json.Unmarshal(f.disk, &state); err != nil {
					t.Fatal(err)
				}
			}
			tick()
			if len(state.Issues) != 0 {
				t.Fatal("untrusted label actor released work")
			}
			w.actor = 43
			for range 36 {
				tick()
				d := state.Issues[7]
				if d.Phase == "complete" {
					break
				}
				if d.Phase == "blocked" || d.Phase == "failed" {
					t.Fatal(d)
				}
			}
			tick()
			d := state.Issues[7]
			if len(lost) != 0 {
				t.Fatal("unexercised boundaries", lost)
			}
			if d.Phase != "complete" || len(w.evidence) != 1 || w.opens != 1 || w.triggers != 1 || w.merges != 1 || len(w.reviews) != 2 || len(state.History) != 4 || w.git("show", "HEAD:src/answer") != "correct" || w.git("branch", "--list", w.branch) != "" {
				t.Fatalf("outcome %+v, reviews=%d requests=%d merges=%d", d, len(w.reviews), w.triggers, w.merges)
			}
			calls, err := os.ReadFile(filepath.Join(root, "calls"))
			if err != nil || string(calls) != "author\nreviewer\nauthor\nreviewer\n" {
				t.Fatal(string(calls), err)
			}
			if strings.Contains(string(f.disk), "private-fixture") || strings.Contains(string(f.disk), "Fix answer") {
				t.Fatal("private material in journal")
			}
			t.Logf("author=%s reviewer=%s issue=%d pr=%d head=%s merge=%s branch removed", runtime, cfg.Runtime, d.Issue, d.PR, d.Head, d.Merge)
		})
	}
}

func TestManualMergeAfterCoverageRetires(t *testing.T) {
	cfg := policy()
	cfg.Lifecycle.Base = "main"
	link := cfg.url(12) + "#pullrequestreview-1"
	w := &world{t: t, merged: strings.Repeat("c", 40), branch: "olympus/fixture", base: base, body: "Channel: Slack\nIssue: Closes #7\nReviewers: @reader\n\n<!-- olympus:fixture -->",
		reviews: []map[string]any{{"submitted_at": "2026-01-02T10:00:00Z", "commit_id": head, "state": "APPROVED", "user": map[string]string{"login": "reader"}, "id": 1, "html_url": link}}}
	d := &Delivery{ID: "fixture", Issue: 7, PR: 12, Phase: "waiting-for-human", Head: head, Checked: head, Base: base, Branch: w.branch}
	f := setup()
	e := f.restart()
	e.Policy = cfg
	e.Jobs[12] = &Job{Pull: Pull{Number: 12, Head: head, Base: base}, Phase: "retired", Verdict: "APPROVED", Link: link}
	c := coordinator{engine: e, api: service{cfg, "writer", "U1", "history", &http.Client{Transport: w}}, graph: f, stopped: func() bool { return false }}
	if err := c.advance(t.Context(), d); err != nil || d.Phase != "cleanup" || d.Merge != w.merged || w.merges != 0 {
		t.Fatal(err, d)
	}
}

func TestLifecycleCreationCutoff(t *testing.T) {
	cfg := policy()
	cfg.Since = time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	cfg.Lifecycle = Lifecycle{Enabled: true, Requester: "operator", RequesterID: 43, Label: "ship"}
	for _, tc := range []struct {
		name, created string
		want          int64
	}{
		{"older issue newly labeled", "2026-01-01T08:00:00Z", 0},
		{"at enrollment", "2026-01-01T09:00:00Z", 0},
		{"missing creation", "", 0},
		{"new issue", "2026-01-01T09:30:00Z", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := service{Policy: cfg, github: "writer", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/events") {
					return response(`[{"id":413,"event":"labeled","actor":{"login":"operator","id":43},"label":{"name":"ship"},"created_at":"2026-01-01T10:00:00Z"}]`), nil
				}
				item := map[string]any{"number": 7, "state": "open", "user": map[string]any{"login": "operator", "id": 43}, "labels": []any{map[string]string{"name": "ship"}}, "updated_at": "2026-01-01T10:00:00Z"}
				if tc.created != "" {
					item["created_at"] = tc.created
				}
				b, _ := json.Marshal(item)
				return response(string(b)), nil
			})}}
			_, id, err := s.authorize(t.Context(), 7)
			if err != nil || id != tc.want {
				t.Fatal(id, err)
			}
		})
	}
}

func TestApprovalSupersedesUnreleasedCorrection(t *testing.T) {
	cfg := policy()
	cfg.Lifecycle = Lifecycle{Base: "main", MaxRuns: 1, MaxRounds: 1, AutoMerge: true}
	d := &Delivery{ID: "fixture", Issue: 7, PR: 12, Phase: "review", Round: 1, Attempts: 1, Base: base, Input: base, Head: head, Checked: head, Branch: "olympus/fixture"}
	d.Previous = d.task("author").Bead
	previous := d.Previous
	link := cfg.url(12) + "#pullrequestreview-1"
	w := &world{t: t, branch: d.Branch, base: base, body: "Reviewers: @reader\n\n<!-- olympus:fixture -->",
		reviews: []map[string]any{{"submitted_at": "2026-01-02T10:00:00Z", "commit_id": head, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "reader"}, "id": 1, "html_url": link}}}
	f := setup()
	e := f.restart()
	e.Policy = cfg
	e.Issues = map[int]*Delivery{7: d}
	e.Jobs[12] = &Job{Pull: Pull{Number: 12, Head: head, Base: base}, Bead: "review-1", Phase: "complete", Verdict: "CHANGES_REQUESTED", Link: link}
	api := service{cfg, "writer", "U1", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/pulls/12") {
			return response(fmt.Sprintf(`{"number":12,"state":"open","body":"Reviewers: @reader\n\n<!-- olympus:fixture -->","user":{"login":"writer"},"head":{"sha":"%s","ref":"olympus/fixture","repo":{"full_name":"sample/service"}},"base":{"sha":"%s","ref":"main","repo":{"full_name":"sample/service"}}}`, head, base)), nil
		}
		return w.RoundTrip(req)
	})}}
	c := coordinator{engine: e, api: api, graph: f, stopped: func() bool { return false }}
	if err := c.review(t.Context(), d); err != nil || d.Phase != "implement" {
		t.Fatal(err, d)
	}
	w.reviews = append(w.reviews, map[string]any{"submitted_at": "2026-01-02T11:00:00Z", "commit_id": head, "state": "APPROVED", "user": map[string]string{"login": "reader"}, "id": 2, "html_url": cfg.url(12) + "#pullrequestreview-2"})
	released := *d
	released.Phase = "author-running"
	if err := c.implement(t.Context(), &released, issue{}); err != nil || released.Phase != "blocked" {
		t.Fatal(err, released)
	}
	if err := c.implement(t.Context(), d, issue{}); err != nil {
		t.Fatal(err)
	}
	restored := f.restart().Issues[7]
	if restored.Phase != "review" || restored.Round != 1 || restored.Attempts != 1 || restored.Previous != previous || restored.Input != base || restored.Feedback != "" || len(f.events) != 0 {
		t.Fatal(restored, f.events)
	}
	// A later approval does not substitute for the independent recorded verdict.
	if err := c.review(t.Context(), d); err != nil || d.Phase != "waiting-for-human" || w.merges != 0 {
		t.Fatal(err, d)
	}
}

type correctionGraph struct {
	tasks
	duringVerify func()
}

func (g correctionGraph) verify(ctx context.Context, j Job) error {
	g.duringVerify()
	return g.tasks.verify(ctx, j)
}

func TestCorrectionFences(t *testing.T) {
	for _, stage := range []string{"before release", "after inference", "before push", "already pushed", "claimed restart", "verify release", "verify result", "verify push", "commit failure"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			cfg := policy()
			cfg.Lifecycle = Lifecycle{Base: "main", Requester: "operator", RequesterID: 43, Label: "ship", MaxRuns: 3, MaxRounds: 3}
			w := &world{t: t, root: root, repo: root, actor: 43, branch: "olympus/fixture", base: base, body: "Reviewers: @reader\n\n<!-- olympus:fixture -->"}
			w.git("init", "-q", "-b", w.branch)
			w.git("-c", "user.name=Operator", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "initial", "--allow-empty")
			remote := w.git("rev-parse", "HEAD")
			link := cfg.url(12) + "#pullrequestreview-1"
			w.reviews = []map[string]any{{"submitted_at": "2026-01-02T10:00:00Z", "commit_id": remote, "state": "CHANGES_REQUESTED", "body": "original", "user": map[string]string{"login": "reader"}, "id": 1, "html_url": link}}
			d := &Delivery{ID: "fixture", Issue: 7, PR: 12, Phase: "review", Round: 1, Attempts: 1, Base: base, Input: base, Head: remote, Checked: remote, Branch: w.branch, Authorization: 413, ContextKey: key("Write the answer", "Use src/answer")}
			f := setup()
			e := f.restart()
			e.Policy = cfg
			e.Issues = map[int]*Delivery{7: d}
			e.Jobs[12] = &Job{Pull: Pull{Number: 12, Head: remote, Base: base}, Bead: "review-1", Phase: "complete", Verdict: "CHANGES_REQUESTED", Link: link}
			api := service{cfg, "writer", "U1", "history", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/pulls/12") {
					switch {
					case stage == "before release" && d.CorrectionClaim:
						w.reviews[0]["body"] = "edited in place"
					case stage == "after inference" && d.Phase == "author-running":
						w.base = head
					case stage == "before push" && d.Phase == "staged":
						w.body = strings.Replace(w.body, "@reader", "@other", 1)
					case stage == "already pushed" && d.Phase == "staged":
						t.Fatal("already published result rechecked as pending")
					}
				}
				return w.RoundTrip(req)
			})}}
			path := filepath.Join(root, "author")
			c := coordinator{engine: e, api: api, graph: f, git: repository{filepath.Join(root, "objects"), root, "", "writer"}, author: bridge{path}, available: func(context.Context) error { return nil }, stopped: func() bool { return false }}
			c.graph = correctionGraph{f, func() {
				if stage == "verify release" && d.Phase == "implement" || stage == "verify result" && d.Phase == "author-running" || stage == "verify push" && d.Phase == "staged" {
					w.reviews[0]["body"] = "edited during ownership check"
				}
			}}
			if err := c.review(t.Context(), d); err != nil || d.Phase != "implement" {
				t.Fatal(err, d)
			}
			script := fmt.Sprintf(`#!/bin/sh
read -r request
echo '"%s"'
read -r release || exit 1
echo '{"Verdict":"%s","Body":"unused"}'
`, d.task("author").Execution, head)
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			want := "blocked"
			if stage == "commit failure" {
				if err := c.advance(t.Context(), d); err == nil || d.Head != remote || d.Phase != "author-running" {
					t.Fatal(err, d)
				}
				if err := e.save(); err != nil || f.restart().Issues[7].Head != remote {
					t.Fatal("lost prior head")
				}
				return
			}
			switch stage {
			case "already pushed", "before push", "verify push":
				d.Phase, d.Input, d.Head = "staged", remote, head
				if stage == "already pushed" {
					d.Head, d.Input = remote, head
					want = "pushed"
				}
			case "claimed restart":
				d.CorrectionClaim = true
				w.reviews[0]["body"] = "edited after claim"
			}
			if err := c.advance(t.Context(), d); err != nil {
				t.Fatal(err, d)
			}
			saved := f.restart().Issues[7]
			if saved.Phase != want || want == "blocked" && saved.Reason == "" || w.git("rev-parse", "HEAD") != remote {
				t.Fatal(saved)
			}
			attempts := 1
			if stage == "after inference" || stage == "verify result" {
				attempts++
			}
			if saved.Attempts != attempts {
				t.Fatal(saved)
			}
		})
	}
}

func TestInitialIssueSnapshot(t *testing.T) {
	cfg := policy()
	cfg.Lifecycle = Lifecycle{Enabled: true, Requester: "operator", RequesterID: 43, Label: "ship"}
	for _, tc := range []struct {
		name             string
		editAt           int
		relabel, tracked bool
		want             int64
	}{
		{"stable label", 0, false, false, 413},
		{"updated before discovery", 1, false, false, 0},
		{"updated between list and detail", 2, false, false, 0},
		{"edited during event pagination", 3, false, false, 0},
		{"human reapplied label", 1, true, false, 414},
		{"tracked metadata update", 1, false, true, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			s := service{Policy: cfg, github: "writer", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/events") {
					events := []map[string]any{{"id": 413, "event": "labeled", "actor": map[string]any{"login": "operator", "id": 43}, "label": map[string]string{"name": "ship"}, "created_at": "2026-01-01T10:00:00Z"}}
					if tc.relabel {
						events = append(events, map[string]any{"id": 414, "event": "labeled", "actor": map[string]any{"login": "operator", "id": 43}, "label": map[string]string{"name": "ship"}, "created_at": "2026-01-01T11:00:00Z"})
					}
					raw, _ := json.Marshal(events)
					return response(string(raw)), nil
				}
				reads++
				item := map[string]any{"number": 7, "state": "open", "user": map[string]any{"login": "operator", "id": 43}, "labels": []any{map[string]string{"name": "ship"}}, "created_at": "2026-01-01T09:00:00Z", "updated_at": "2026-01-01T10:00:00Z", "body": "original"}
				if tc.editAt > 0 && reads >= tc.editAt {
					if !tc.tracked {
						item["body"] = "new scope"
					}
					if tc.editAt == 1 {
						item["updated_at"] = "2026-01-01T11:00:00Z"
					}
				}
				raw, _ := json.Marshal(item)
				return response(string(raw)), nil
			})}}
			var id int64
			var err error
			if tc.tracked {
				_, id, err = s.authorize(t.Context(), 7)
			} else {
				var listed issue
				if err := s.api(t.Context(), s.github, s.repoURL()+"/issues/7", nil, &listed); err != nil {
					t.Fatal(err)
				}
				_, id, err = s.authorization(t.Context(), 7, &listed)
			}
			if err != nil || id != tc.want {
				t.Fatal(id, err)
			}
		})
	}
}
