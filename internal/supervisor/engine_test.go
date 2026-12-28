package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"golang.org/x/sys/unix"
)

var head = strings.Repeat("a", 40)
var base = strings.Repeat("b", 40)

func policy() Policy {
	return Policy{Team: "example", Repo: "sample/service", Workspace: "T1", Channel: "C1", Author: "writer", Sender: "U1", Reviewer: "reader", Handle: "reader", Bot: "U2", Chief: "U3", Runtime: "codex", Guest: "test", SandboxID: "fixture", TeamRoot: "/example", TimeoutSeconds: 30, MaxRuns: 4, ReminderHours: 2, EscalationHours: 24, Zone: "UTC", Since: time.Unix(1, 0).UTC()}
}

type fixture struct {
	Snapshot
	now     time.Time
	disk    []byte
	events  []string
	failure string
	paused  bool
}

func (f *fixture) confirm(ctx context.Context, _ *Job) (Snapshot, error) { return f.scan(ctx, nil) }
func (f *fixture) scan(context.Context, *Journal) (Snapshot, error) {
	if f.failure == "partial" {
		return f.Snapshot, unavailable
	}
	if f.failure == "scan" {
		return Snapshot{}, unavailable
	}
	return f.Snapshot, nil
}
func (f *fixture) post(_ context.Context, id, thread, text string) error {
	if f.Posts[id] {
		panic("duplicate post")
	}
	f.Posts[id] = true
	f.events = append(f.events, "post:"+thread)
	if f.failure == "transfer" {
		f.failure = "owner"
	}
	if f.failure == "post" {
		return uncertain
	}
	return nil
}
func (f *fixture) publish(_ context.Context, j Job, r result) error {
	if _, ok := f.Reviews[evidenceKey(j.Number, j.Execution)]; ok {
		panic("duplicate review")
	}
	f.events = append(f.events, r.Verdict)
	f.Reviews[evidenceKey(j.Number, j.Execution)] = Review{j.Head, r.Verdict, "https://github.com/sample/service/pull/1#pullrequestreview-1", reviewDigest(reviewBody(j, r))}
	if f.failure == "publish" {
		return uncertain
	}
	return nil
}
func (f *fixture) claim(_ context.Context, j Job) error {
	if !strings.Contains(string(f.disk), j.Request) {
		panic("claim before receipt")
	}
	if f.failure == "claim" {
		return ownership
	}
	f.events = append(f.events, "claim")
	return nil
}
func (f *fixture) verify(context.Context, Job) error {
	if f.failure == "owner" {
		return ownership
	}
	return nil
}
func (f *fixture) close(context.Context, Job, string) error {
	f.events = append(f.events, "close")
	return nil
}
func (f *fixture) run(_ context.Context, _ Policy, j Job, accept func() error) (result, error) {
	f.events = append(f.events, "start")
	if err := accept(); err != nil {
		return result{}, err
	}
	if f.failure == "worker" {
		return result{}, interrupted
	}
	if f.failure == "revoke" {
		p := f.Pulls[1]
		p.Assigned = false
		f.Pulls[1] = p
	}
	if f.failure == "move" {
		p := f.Pulls[1]
		p.Head = strings.Repeat("c", 40)
		f.Pulls[1] = p
	}
	if j.Generation == 1 {
		return result{"REQUEST_CHANGES", "Fix test"}, nil
	}
	return result{"APPROVE", "Verified"}, nil
}
func (f *fixture) restart() *engine {
	state := Journal{Policy: policy(), Version: 1, Receipts: map[string]Receipt{}, Jobs: map[int]*Job{}, Writes: map[string]string{}}
	if len(f.disk) > 0 {
		if err := json.Unmarshal(f.disk, &state); err != nil {
			panic(err)
		}
	}
	return &engine{func(context.Context) error { return nil }, &state, f, f, f, func() error { data, err := json.Marshal(state); f.disk = data; return err }, func() time.Time { return f.now }, func() bool { return f.paused }}
}
func setup() *fixture {
	p := policy()
	f := &fixture{now: time.Date(2026, 1, 9, 16, 30, 0, 0, time.UTC), Snapshot: newSnapshot()}
	f.Pulls[1] = Pull{Number: 1, Head: head, Base: base, Author: p.Author, Open: true, Assigned: true}
	r, ok := p.request("U1", "10.1", "9.1", "<@U2> <"+p.url(1)+"> "+head, f.now)
	if !ok {
		panic("fixture")
	}
	f.Requests[r.ID] = r
	return f
}
func (f *fixture) tick(t *testing.T) *engine {
	t.Helper()
	e := f.restart()
	if err := e.cycle(t.Context()); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestOrdersReplayAndCorrection(t *testing.T) {
	for _, order := range []string{"slack", "github", "both"} {
		t.Run(order, func(t *testing.T) {
			f := setup()
			pulls, requests := f.Pulls, f.Requests
			if order == "slack" {
				f.Pulls = nil
			}
			if order == "github" {
				f.Requests = nil
			}
			if order != "both" {
				f.tick(t)
				if len(f.events) > 0 {
					t.Fatal(f.events)
				}
			}
			f.Pulls, f.Requests = pulls, requests
			f.tick(t)
			f.tick(t)
			f.tick(t)
			p := pulls[1]
			p.Head = strings.Repeat("c", 40)
			pulls[1] = p
			f.Requests = nil
			f.tick(t)
			f.tick(t)
			f.tick(t)
			if got := strings.Join(f.events, ","); got != "claim,start,post:9.1,REQUEST_CHANGES,close,post:9.1,claim,start,post:9.1,APPROVE,close,post:9.1" {
				t.Fatal(got)
			}
			p.Open = false
			pulls[1] = p
			f.tick(t)
			f.tick(t)
			if len(f.events) != 13 {
				t.Fatal(f.events)
			}
		})
	}
}
func TestRouting(t *testing.T) {
	p := policy()
	good := "to: reader <@U2> " + p.url(1) + " " + head
	for _, bad := range []string{"reader <@U2>", "to: reader", good + " <@U3>", good + " " + head, strings.Replace(good, "reader", "reader2", 1), strings.Replace(good, "U2", "U22", 1), strings.Replace(good, "sample", "other", 1), good[:len(good)-1]} {
		if _, ok := p.request("U1", "1.1", "1.1", bad, time.Now()); ok {
			t.Fatal(bad)
		}
	}
	if _, ok := p.request("U3", "1.1", "1.1", good, time.Now()); ok {
		t.Fatal("sender")
	}
	for _, what := range []string{"author", "assignment", "closed", "paused", "head"} {
		f := setup()
		pr := f.Pulls[1]
		switch what {
		case "author":
			pr.Author = "other"
		case "assignment":
			pr.Assigned = false
		case "closed":
			pr.Open = false
		case "paused":
			f.paused = true
		case "head":
			pr.Head = base
		}
		f.Pulls[1] = pr
		f.tick(t)
		if len(f.events) > 0 {
			t.Fatal(what)
		}
	}
}
func TestBusinessClock(t *testing.T) {
	f := setup()
	f.Requests = nil
	j := f.tick(t).Jobs[1]
	if j.Deadline.Format(time.RFC3339) != "2026-01-12T10:30:00Z" {
		t.Fatal(j.Deadline)
	}
	f.now = j.Escalate
	f.tick(t)
	f.tick(t)
	if len(f.events) != 1 {
		t.Fatal(f.events)
	}
	f = setup()
	f.Requests = nil
	f.now = f.now.Add(-24 * time.Hour)
	j = f.tick(t).Jobs[1]
	f.now = j.Deadline
	f.tick(t)
	f.tick(t)
	if len(f.events) != 1 {
		t.Fatal(f.events)
	}
}
func TestCrashAndFence(t *testing.T) {
	for _, fail := range []string{"scan", "claim", "owner", "move", "worker", "post", "publish"} {
		t.Run(fail, func(t *testing.T) {
			f := setup()
			f.failure = fail
			if f.restart().cycle(t.Context()) == nil {
				t.Fatal("expected interruption")
			}
			f.failure = ""
			switch fail {
			case "move":
				f.tick(t)
				j := f.tick(t).Jobs[1]
				if j.Head == head || len(f.Reviews) != 1 || j.Verdict != "APPROVE" {
					t.Fatal(f.events)
				}
			case "publish", "scan", "claim", "post", "owner":
				f.tick(t)
				f.tick(t)
				if len(f.Reviews) != 1 || len(f.Posts) != 2 {
					t.Fatal(f.events)
				}
			default:
				if !errors.Is(f.restart().cycle(t.Context()), interrupted) || len(f.Reviews) != 0 {
					t.Fatal(f.events)
				}
			}
		})
	}
}
func TestControl(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	if err := privatejson.Write(filepath.Join(dir, "policy.json"), policy(), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX) != nil {
		t.Fatal("lock")
	}
	if command(t.Context(), "start", dir, io.Discard) == nil {
		t.Fatal("competing publisher")
	}
	for _, op := range []string{"pause", "status", "drain", "resume", "pause-author", "pause-reviewer", "tasks", "logs", "resume-reviewer", "resume-author"} {
		if err := command(t.Context(), op, dir, io.Discard); err != nil {
			t.Fatal(op, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "journal.json")); !os.IsNotExist(err) {
		t.Fatal("control started a scan")
	}
}
func TestBeads(t *testing.T) {
	dir := os.Getenv("OLYMPUS_TEST_BEADS")
	if dir == "" {
		t.Skip("requires disposable bd server")
	}
	b := beads{dir, "reader"}
	j := Job{Pull: Pull{Head: head}, Bead: "review-" + key(time.Now().UnixNano()), Execution: "test"}
	if err := b.claim(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if err := b.claim(t.Context(), j); err != nil {
		t.Fatal(err)
	}
	if (beads{dir, "other"}).claim(t.Context(), j) == nil {
		t.Fatal("competing claim")
	}
	if err := b.close(t.Context(), j, "evidence"); err != nil {
		t.Fatal(err)
	}
	if b.verify(t.Context(), j) == nil {
		t.Fatal("closed lease")
	}
	fmt.Println("verified", j.Bead)
}

func TestStoppedGuest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	p := policy()
	p.TeamRoot = dir
	if err := privatejson.Write(filepath.Join(dir, "team", "agents.json"), map[string]any{"reader": map[string]string{
		"sandbox": "test", "sandboxId": "fixture", "repository": "sample/service", "runtime": "codex", "role": "engineer", "githubApp": "reader", "slackBotUser": "U2",
	}}, 0600); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"stopped", "running"} {
		script := fmt.Sprintf("#!/bin/sh\ntest \"$*\" = 'ls --json' || exit 1\necho '[{\"name\":\"test\",\"id\":\"fixture\",\"status\":\"%s\"}]'\n", status)
		if err := os.WriteFile(filepath.Join(dir, "sbx"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		f := setup()
		e := f.restart()
		e.ready = p.ready
		err := e.cycle(t.Context())
		if status == "stopped" && (!errors.Is(err, offline) || len(f.events) != 0 || e.Runs != 0) {
			t.Fatal(err, f.events)
		}
		if status == "running" && (err != nil || len(f.Reviews) != 1) {
			t.Fatal(err, f.events)
		}
	}
}

func TestReviewableDraftAndThreadEvidence(t *testing.T) {
	for _, match := range []bool{false, true} {
		f := setup()
		p := f.Pulls[1]
		p.Empty = true
		f.Pulls[1] = p
		if len(f.tick(t).Jobs) != 0 || len(f.events) != 0 {
			t.Fatal("empty draft started review clock")
		}
		p.Empty = false
		f.Pulls[1] = p
		f.tick(t)
		first := f.tick(t).Jobs[1]
		f.now = f.now.Add(time.Hour)
		p.Head = strings.Repeat("c", 40)
		f.Pulls[1] = p
		f.Requests = nil
		revision := first.Head
		if match {
			revision = p.Head
		}
		svc := service{Policy: policy()}
		f.Announcements[svc.announcement(first.Thread, "<"+svc.url(1)+"> "+revision)] = true
		f.Announcements[svc.announcement("other", svc.url(1)+" "+p.Head)] = true
		j := f.tick(t).Jobs[1]
		want := 3
		if match {
			want = 2
		}
		if j.Thread != first.Thread || !j.Deadline.After(first.Deadline) || len(f.Posts) != want {
			t.Fatal(j, f.events)
		}
	}
}

func TestPublisherExclusion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	owner, err := publisherLock("team", "bot")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if other, err := publisherLock("team", "bot"); err == nil {
		other.Close()
		t.Fatal("duplicate publisher")
	}
}
func TestDiscussionWhileWaitingForSlack(t *testing.T) {
	f := setup()
	requests := f.Requests
	f.Requests = nil
	f.tick(t)

	p := f.Pulls[1]
	p.ReplyID, p.ReplyKey = 123, key("/olympus review "+head+"\nclarification")
	f.Pulls[1] = p
	f.Requests = requests
	f.tick(t)
	f.tick(t)
	e := f.tick(t)
	if j := e.Jobs[1]; j.Phase != "complete" || j.Pull != p || e.Runs != 1 || len(f.Reviews) != 1 {
		t.Fatal(j, f.events)
	}
}

func TestSameHeadDiscussion(t *testing.T) {
	f := setup()
	f.tick(t)
	f.tick(t)
	f.Requests = nil
	p := f.Pulls[1]
	p.ReplyID = 123
	p.ReplyKey = key("update")
	f.Pulls[1] = p
	f.tick(t)
	f.tick(t)
	e := f.tick(t)
	if e.Runs != 2 || len(f.Reviews) != 2 || !e.Jobs[1].Inherited || e.Jobs[1].Thread != "9.1" {
		t.Fatal(e.Jobs[1], f.events)
	}
}
func TestMergeGateRejectsStaleEvidence(t *testing.T) {
	s := service{Policy: policy()}
	s.Lifecycle.AutoMerge = true
	d := &Delivery{Head: head, Checked: head, Base: base}
	yes := true
	p := pullState{State: "open", Mergeable: &yes, Gate: "clean"}
	p.Head.SHA, p.Base.SHA = head, base
	check := func(want bool) {
		t.Helper()
		if ok, err := s.gate(t.Context(), d, p); err != nil || ok != want {
			t.Fatal(ok, err)
		}
	}
	check(true)
	p.Head.SHA = base
	check(false)
	d.Head = base
	check(false)
	d.Head, p.Head.SHA = head, head
	p.Base.SHA = head
	check(false)
	p.Base.SHA = base
	p.Gate = "blocked"
	check(false)
}

func TestRuntimeDiagnostics(t *testing.T) {
	t.Setenv("GH_TOKEN", "synthetic-github")
	t.Setenv("SLACK_BOT_TOKEN", "synthetic-slack")
	t.Setenv("OPENAI_API_KEY", "synthetic-openai")
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-anthropic")
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	for _, runtime := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(dir, runtime), []byte(`#!/bin/sh
echo sensitive
[ -z "$GH_TOKEN$SLACK_BOT_TOKEN" ] || exit 1
case "$0" in
  */claude) [ "$ANTHROPIC_API_KEY:$OPENAI_API_KEY" = "synthetic-anthropic:" ] || exit 1;;
  */codex) [ "$OPENAI_API_KEY:$ANTHROPIC_API_KEY" = "synthetic-openai:" ] || exit 1;;
esac
case "$*" in "--version"|"login status"|"auth status") exit 0;; *) exit 1;; esac
`), 0700); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := RuntimeStatus(t.Context(), runtime, &out); err != nil || strings.Contains(out.String(), "sensitive") {
			t.Fatal(err, out.String())
		}
	}
	if (result{"APPROVE", "xoxb-fakefixture"}).valid() {
		t.Fatal("credential in review")
	}
}

func TestReviewRecoveryDoesNotStarveOtherPRs(t *testing.T) {
	for phase, want := range map[string]error{"running": interrupted, "publishing": uncertain} {
		t.Run(phase, func(t *testing.T) {
			f := setup()
			e := f.restart()
			stale := f.Pulls[1]
			stale.Head = strings.Repeat("c", 40)
			e.Jobs[1] = &Job{Pull: stale, Phase: phase, Execution: "unresolved"}
			if err := e.save(); err != nil {
				t.Fatal(err)
			}
			for n := 2; n <= 3; n++ {
				p := f.Pulls[1]
				p.Number = n
				f.Pulls[n] = p
				ts := fmt.Sprintf("%d.1", n+10)
				r, ok := policy().request("U1", ts, ts, "<@U2> <"+policy().url(n)+"> "+head, f.now)
				if !ok {
					t.Fatal("invalid request fixture")
				}
				f.Requests[r.ID] = r
			}
			for pass := 1; pass <= 3; pass++ {
				e = f.restart()
				if err := e.cycle(t.Context()); !errors.Is(err, want) {
					t.Fatalf("pass %d: %v", pass, err)
				}
				if e.Jobs[1].Phase != phase || e.Runs != min(pass, 2) || len(f.Reviews) != e.Runs {
					t.Fatalf("pass %d: jobs=%+v runs=%d reviews=%v", pass, e.Jobs, e.Runs, f.Reviews)
				}
			}
			if e.Jobs[2].Phase != "complete" || e.Jobs[3].Phase != "complete" {
				t.Fatal(e.Jobs)
			}
		})
	}
}

func TestGuestGitEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	t.Setenv("GIT_ASKPASS", filepath.Join(dir, "read-helper"))
	t.Setenv("GIT_SSL_CAINFO", "synthetic-ca")
	t.Setenv("HTTPS_PROXY", "synthetic-proxy")
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "SLACK_APP_TOKEN", "SLACK_BOT_TOKEN", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GIT_CONFIG_COUNT"} {
		t.Setenv(k, "synthetic")
	}
	if err := os.Mkdir(filepath.Join(dir, "checkout"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(`#!/bin/sh
[ -z "$GH_TOKEN$GITHUB_TOKEN$SLACK_APP_TOKEN$SLACK_BOT_TOKEN$ANTHROPIC_API_KEY$OPENAI_API_KEY$GIT_CONFIG_COUNT" ] || exit 1
[ "$GIT_SSL_CAINFO:$HTTPS_PROXY:$GIT_TERMINAL_PROMPT" = "synthetic-ca:synthetic-proxy:0" ] || exit 1
[ "$GIT_ASKPASS" = "$HOME/read-helper" ] || exit 1
case "$1" in
  -c) echo ok;;
  rev-parse) echo aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa;;
  write-tree) echo bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb;;
  diff) if [ "$2" != --exit-code ]; then echo patch; fi;;
esac
`), 0700); err != nil {
		t.Fatal(err)
	}
	w := assignedWorker{dir: dir}
	if got, err := w.git(t.Context(), "fetch"); err != nil || got != "ok" {
		t.Fatal(got, err)
	}
	checker := filepath.Join(dir, "check")
	t.Setenv("OLYMPUS_CHECK", checker)
	if err := os.WriteFile(checker, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(`#!/bin/sh
echo '{"Verdict":"APPROVE","Body":"Verified"}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	for _, author := range []bool{false, true} {
		req := request{Execution: "fixture", Repo: "sample/service", Runtime: "claude", Base: base, Head: head, Seconds: 10}
		if author {
			req.Task = "test change"
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := guest(t.Context(), strings.NewReader(string(raw)+"\n\"fixture\"\n"), io.Discard, author); err != nil {
			t.Fatalf("author=%v: %v", author, err)
		}
	}
}

func TestReassignmentRequiresNewRequest(t *testing.T) {
	f := setup()
	f.tick(t)
	f.tick(t)
	p := f.Pulls[1]
	p.Assigned = false
	f.Pulls[1] = p
	retired := f.tick(t).Jobs[1]
	if retired.Phase != "retired" || !retired.RetiredAt.Equal(f.now) {
		t.Fatal(retired)
	}
	f.now = f.now.Add(time.Minute)
	p.Assigned = true
	f.Pulls[1] = p
	add := func(at time.Time) Receipt {
		ts := fmt.Sprintf("%d.000000", at.Unix())
		r, ok := policy().request("U1", ts, ts, "<@U2> Please review #1", f.now)
		if !ok {
			t.Fatal("request")
		}
		r.Head = p.Head
		f.Requests[r.ID] = r
		return r
	}
	add(retired.RetiredAt)
	if j := f.tick(t).Jobs[1]; j.Phase != "retired" || j.Execution != retired.Execution {
		t.Fatal("old request restarted coverage", j)
	}
	fresh := add(f.now)
	f.tick(t)
	f.tick(t)
	e := f.tick(t)
	if j := e.Jobs[1]; j.Phase != "complete" || j.Generation != 2 || j.Inherited || j.Thread != fresh.Thread || j.Request != fresh.ID || e.Runs != 2 {
		t.Fatal(j, f.events)
	}
}

func TestLargePatchReview(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for name, script := range map[string]string{
		"git": `if [ "$1" = diff ]; then head -c 1700000 /dev/zero; printf 'last-line'; fi`,
		"codex": `set -eu
test "$(wc -c <review.patch)" -eq 1700009
test "$(tail -c 9 review.patch)" = last-line
grep -q review.patch
echo '{"Verdict":"REQUEST_CHANGES","Body":"Verified the end of the patch"}'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	req := request{Execution: "large", Repo: "sample/service", Runtime: "codex", Base: base, Head: head, Seconds: 10}
	raw, _ := json.Marshal(req)
	var out strings.Builder
	if err := Guest(t.Context(), strings.NewReader(string(raw)+"\n\"large\"\n"), &out); err != nil || !strings.Contains(out.String(), "REQUEST_CHANGES") {
		t.Fatal(err, out.String())
	}
	for _, limit := range []int{0, 8 << 20} {
		c := capped{limit: limit}
		if _, err := c.Write(make([]byte, max(limit, 512<<10)+1)); err == nil || c.Len() != 0 {
			t.Fatal("oversized input accepted")
		}
	}
}

func TestRevokeAcrossReviewCompletion(t *testing.T) {
	for _, stage := range []string{"revoke", "publish"} {
		f := setup()
		f.failure = stage
		if f.restart().cycle(t.Context()) == nil {
			t.Fatal("expected interruption")
		}
		f.failure = ""
		if stage == "publish" {
			p := f.Pulls[1]
			p.Assigned = false
			f.Pulls[1] = p
			f.tick(t)
		}
		p := f.Pulls[1]
		p.Assigned = true
		p.Head = base
		f.Pulls[1] = p
		f.tick(t)
		e := f.tick(t)
		if e.Jobs[1].Phase != "retired" || e.Runs != 1 {
			t.Fatal(stage, e.Jobs[1])
		}
	}
}

func TestConflictingPublication(t *testing.T) {
	for _, field := range []string{"verdict", "digest"} {
		f := setup()
		j := f.tick(t).Jobs[1]
		r := f.Reviews[evidenceKey(j.Number, j.Execution)]
		if field == "verdict" {
			r.Verdict = "APPROVED"
		} else {
			r.Digest = "other"
		}
		f.Reviews[evidenceKey(j.Number, j.Execution)] = r
		if !errors.Is(f.restart().cycle(t.Context()), uncertain) || f.restart().Jobs[1].Phase != "publishing" {
			t.Fatal(field)
		}
	}
}

func TestTransferDuringAcceptance(t *testing.T) {
	f := setup()
	f.failure = "transfer"
	e := f.restart()
	if err := e.cycle(t.Context()); !errors.Is(err, ownership) || e.Runs != 0 || e.Jobs[1].Phase != "starting" || len(f.Posts) != 1 {
		t.Fatal(err, f.events)
	}
}

func TestReleasedReviewCannotReclaim(t *testing.T) {
	f := setup()
	f.failure = "worker"
	if err := f.restart().cycle(t.Context()); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	f.failure = "owner"
	f.events = nil
	e := f.restart()
	e.worker = bridge{path: "unused"}
	if err := e.cycle(t.Context()); !errors.Is(err, ownership) || len(f.events) != 0 || len(f.Reviews) != 0 || e.Runs != 1 {
		t.Fatal(err, f.events, e.Runs)
	}
}

func TestInterruptedRequestStatusSurvivesRestart(t *testing.T) {
	f := setup()
	f.failure = "worker"
	for range 3 {
		if err := f.restart().cycle(t.Context()); !errors.Is(err, interrupted) {
			t.Fatal(err)
		}
		e := f.restart()
		q := e.requests(f.now)
		if len(q) != 1 || q[0].State != "blocked" || e.Runs != 1 || e.Jobs[1].Attempts != 1 || len(f.Reviews) != 0 || strings.Join(f.events, ",") != "claim,start,post:9.1" {
			t.Fatal(q, e.Runs, f.events)
		}
	}
}

func TestWorkerOwnershipNeverRefreshesReleasedClaims(t *testing.T) {
	f := setup()
	f.failure = "owner"
	if err := workerOwnership(t.Context(), f, Job{Phase: "running"}); !errors.Is(err, ownership) || len(f.events) != 0 {
		t.Fatal(err, f.events)
	}
	if err := workerOwnership(t.Context(), f, Job{Phase: "complete"}); !errors.Is(err, invalid) || len(f.events) != 0 {
		t.Fatal(err, f.events)
	}
}

func TestSharedReviewTransitions(t *testing.T) {
	f := setup()
	e := f.restart()
	j := Job{Phase: "starting"}
	for range 2 {
		if err := e.releaseReview(t.Context(), &j); err != nil {
			t.Fatal(err)
		}
	}
	if e.Runs != 1 || j.Attempts != 1 || j.Phase != "running" {
		t.Fatal(e.Runs, j)
	}
	if err := e.beginPublication(t.Context(), &j); err != nil {
		t.Fatal(err)
	}
	if err := e.beginPublication(t.Context(), &j); !errors.Is(err, invalid) {
		t.Fatal(err)
	}
}
