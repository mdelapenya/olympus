package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/wake"
)

type wakeFixture struct {
	*engine
	t                                   *testing.T
	f                                   *subscription
	svc                                 service
	grant                               SessionGrant
	batch                               wake.Batch
	rows                                []remotePR
	extraDetails                        map[string]remotePR
	pageFailure, pages, calls, launches int
	wrongRepo, wrongIdentity            bool
	text                                string
	ticket                              sessionTicket
}

func (x *wakeFixture) write(path string, v any) {
	x.t.Helper()
	if err := privatejson.Write(filepath.Join(x.f.dir, path), v, 0600); err != nil {
		x.t.Fatal(err)
	}
}
func newWakeFixture(t *testing.T, role string) *wakeFixture {
	t.Helper()
	dir := t.TempDir()
	p, g := sessionFixture()
	g.Scope = "team"
	f := &subscription{dir: dir, path: filepath.Join(dir, "channel.json"), policy: p, githubWake: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
	r := githubRoute{Observer: "sample", RepositoryID: 10, InstallationID: 20, Repository: p.Repo, Members: []string{p.Handle}, Readers: map[string]int64{p.Handle: 30}}
	f.github = &githubInbox{config: githubConfig{Routes: []githubRoute{r}}, path: filepath.Join(dir, "github-inbox.json"), members: map[string]*subscription{p.Handle: f}, limits: map[int64]int{30: 120}, state: githubState{Version: 1, Pending: map[string]githubWork{}, Usage: map[int64]githubUsage{}, High: map[string]int64{}}}
	item := wake.Item{Key: wake.Key{Observer: r.Observer, RepositoryID: 10, InstallationID: 20, Kind: wake.PR, Number: 31}, Generation: 1, FirstPending: time.Now().UTC()}
	x := &wakeFixture{t: t, grant: g, f: f, batch: wake.Batch{Version: 1, Epoch: strings.Repeat("a", 64), Items: []wake.Item{item}}, text: "<@U2> implement https://github.com/sample/service/issues/42"}
	x.engine = &engine{Journal: &Journal{Policy: p, feed: f}, ready: func(context.Context) error { return nil }, paused: func() bool { return false }, now: time.Now}
	x.save = func() error { return privatejson.WriteDurable(filepath.Join(dir, "journal.json"), x.Journal, 0600) }
	x.launch = func(dir string, _ *os.File) error {
		x.launches++
		return readPrivate(filepath.Join(dir, "session-ticket.json"), &x.ticket)
	}
	x.write("policy.json", p)
	x.write("mentions.json", mentionConfig{Since: "2.0"})
	m := &Mention{Job: Job{Request: "102.1", Thread: "102.1", Phase: "dispatched", Execution: key("mention", p.Workspace, p.Channel, p.Bot, "102.1")}, Actor: p.Sender}
	x.Mentions = map[string]*Mention{m.Request: m}
	x.SessionRequests = map[string]string{g.id(p): m.Request}
	c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/workspace/review", TeamDir: "/workspace/team", Since: "9.0", EventsSince: "9.0"}
	var pr remotePR
	n := 1
	pr.Number, pr.State, pr.User.Login, pr.Head.SHA, pr.Base.SHA, pr.ChangedFiles = 31, "open", p.Reviewer, head, base, &n
	pr.Body = "Issue: Closes #42\nReviewers: @writer"
	st := SessionStatus{Session: nativeID, Assignment: g.id(p), State: "complete", Started: time.Unix(1, 0), Discussion: "previous"}
	switch role {
	case "author":
		x.write("session.json", g)
		x.write("sessions/"+st.Assignment+".json", st)
		x.session = &x.grant
	case "thread":
		x.write("review-sessions.json", c)
		st.Assignment = c.eventGrant(p, m.Thread).id(p)
		st.Event, st.State, st.PR = m.Request, "waiting", 31
		x.ThreadSessions = map[string]SessionStatus{m.Thread: st, "777.1": {PR: 32, State: "waiting"}}
		x.write("sessions/"+st.Assignment+".json", st)
	case "review":
		x.write("review-sessions.json", c)
		x.text = "<@U2> Please review #31"
		receipt, ok := p.request(p.Sender, m.Request, m.Thread, x.text, time.Now())
		if !ok {
			t.Fatal("request")
		}
		x.Receipts = map[string]Receipt{receipt.ID: receipt}
		m.Phase, m.Verdict = "complete", "REVIEW"
		pr.Body, pr.User.Login = "Reviewers: @reader", p.Author
	}
	m.Digest = key(m.Actor, x.text)
	x.rows = []remotePR{pr}
	x.svc = service{p, "guest", "guest", "guest", &http.Client{Transport: roundTrip(x.request)}}
	x.source = x.svc
	if err := f.github.accept(x.batch); err != nil {
		t.Fatal(err)
	}
	return x
}

func (x *wakeFixture) request(req *http.Request) (*http.Response, error) {
	x.calls++
	encode := func(v any) (*http.Response, error) { data, _ := json.Marshal(v); return response(string(data)), nil }
	switch req.URL.Path {
	case "/repos/sample/service":
		if x.wrongRepo {
			return response(`{"id":11,"full_name":"sample/service"}`), nil
		}
		return response(`{"id":10,"full_name":"sample/service"}`), nil
	case "/graphql":
		if x.wrongIdentity {
			return response(`{"data":{"viewer":{"login":"other"}}}`), nil
		}
		return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
	case "/api/auth.test":
		return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
	case "/api/conversations.replies":
		if req.URL.Query().Get("ts") != "102.1" {
			x.t.Fatal(req.URL)
		}
		return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q}]}`, x.text)), nil
	case "/repos/sample/service/pulls":
		x.pages++
		page, _ := strconv.Atoi(req.URL.Query().Get("page"))
		if page == x.pageFailure {
			return nil, unavailable
		}
		start := (page - 1) * 100
		return encode(x.rows[start:min(len(x.rows), start+100)])
	case "/repos/sample/service/pulls/31":
		return encode(x.rows[0])
	case "/repos/sample/service/issues/42":
		return response(`{"number":42,"state":"open","labels":[{"name":"owner:reader"}]}`), nil
	case "/repos/sample/service/pulls/31/reviews":
		return response(fmt.Sprintf(`[{"id":76,"state":"COMMENTED","commit_id":%q,"user":{"login":"writer"}}]`, head)), nil
	case "/repos/sample/service/issues/31/comments", "/repos/sample/service/issues/42/comments", "/repos/sample/service/pulls/31/comments":
		return response("[]"), nil
	default:
		if row, ok := x.extraDetails[req.URL.Path]; ok {
			return encode(row)
		}
		x.t.Fatalf("unexpected broad or unrelated read %s", req.URL)
	}
	return nil, unavailable
}
func (x *wakeFixture) run() error { return x.consumeGithub(x.t.Context(), x.svc, x.f) }

func TestGithubReviewHeadRecovery(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			x := newWakeFixture(t, "review")
			dispatch := x.run
			if !enabled {
				x.f.github = nil
				dispatch = func() error {
					return x.withReviewConfig(t.Context(), x.f.dir, func() error {
						snap := newSnapshot()
						p, err := x.svc.convert(x.rows[0])
						if err != nil {
							return err
						}
						snap.Pulls[p.Number] = p
						return x.nativeReviews(t.Context(), x.svc, snap)
					})
				}
			}
			var want error
			if enabled {
				want = interrupted
			}
			if err := dispatch(); !errors.Is(err, want) || x.launches != 1 {
				t.Fatal(err, x.launches)
			}
			old := x.ticket
			x.rows[0].Head.SHA = base
			lock, err := sessionLock(x.f.dir)
			if err != nil {
				t.Fatal(err)
			}
			err = dispatch()
			lock.Close()
			if x.launches != 1 || !errors.Is(err, want) {
				t.Fatal(err, x.launches)
			}
			err = dispatch()
			if !errors.Is(err, want) || x.launches != 2 || x.ticket.Assignment == old.Assignment || x.ticket.Review.Head != base {
				t.Fatal("stale review blocked replacement", err, x.launches)
			}
		})
	}
}

func TestGithubFailedStartupReleasesTicket(t *testing.T) {
	for _, stage := range []string{"launch", "checkout", "killed"} {
		t.Run(stage, func(t *testing.T) {
			x := newWakeFixture(t, "review")
			dir := x.f.dir
			launch := x.launch
			if stage == "launch" {
				x.launch = func(string, *os.File) error { return failed }
				if err := x.run(); !errors.Is(err, failed) {
					t.Fatal(err)
				}
			} else if stage == "killed" {
				// Exec inherited the lock but died before the first checkpoint.
				if err := x.run(); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				var journal Journal
				if err := readPrivate(filepath.Join(dir, "journal.json"), &journal); err != nil {
					t.Fatal(err)
				}
				journal.launch = launch
				x.Journal = &journal
			} else {
				if err := x.run(); !errors.Is(err, interrupted) {
					t.Fatal(err)
				}
				lock, err := sessionLock(dir)
				if err != nil {
					t.Fatal(err)
				}
				p := x.Policy
				p.TeamRoot = dir // missing guest enrollment fails prepareReview
				err = runLockedSession(t.Context(), dir, p, lock)
				lock.Close()
				if !errors.Is(err, offline) {
					t.Fatal(err)
				}
			}
			if len(x.f.github.state.Pending) != 1 {
				t.Fatal("lost retry")
			}
			x.rows[0].State = "closed"
			if err := x.run(); err != nil {
				t.Fatal(err)
			}
			x.launch = launch
			lock, err := sessionLock(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err = x.deliverTicket(t.Context(), dir, lock, sessionTicket{Assignment: "another"}); err != nil || x.ticket.Assignment != "another" {
				t.Fatal(err, x.ticket)
			}
		})
	}
}

func TestGithubPriorTicketEnvelope(t *testing.T) {
	x := newWakeFixture(t, "review")
	if err := x.run(); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	dir := x.f.dir
	lock, err := sessionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	valid := x.ticket
	for _, tc := range []struct {
		name                    string
		delivery, thread, event string
		same, allow             bool
	}{
		{"bad delivery", "broken", valid.Thread, valid.Event, true, false},
		{"missing thread", valid.Delivery, "", valid.Event, true, false},
		{"legacy missing event", "", "102.1", "", false, false},
		{"legacy mismatched review", "", valid.Thread, base, true, false},
		{"same retry", valid.Delivery, valid.Thread, valid.Event, true, true},
		{"legacy retry", "", valid.Thread, valid.Event, true, true},
		{"legacy upgrade", "", valid.Thread, valid.Event, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prior, next := valid, valid
			prior.Delivery, prior.Thread, prior.Event = tc.delivery, tc.thread, tc.event
			x.write("session-ticket.json", prior)
			if !tc.same {
				g := *next.Review
				g.Head = base
				next.Review, next.Assignment, next.Event = &g, g.id(x.Policy), base
			}
			next.Delivery = ""
			before := x.launches
			err := x.deliverTicket(t.Context(), dir, lock, next)
			var saved sessionTicket
			if readPrivate(filepath.Join(dir, "session-ticket.json"), &saved) != nil {
				t.Fatal("missing ticket")
			}
			if tc.allow {
				if err != nil || x.launches != before+1 || saved.Delivery == "" || saved.Delivery == prior.Delivery || saved.Assignment != next.Assignment {
					t.Fatal(err, saved)
				}
			} else if !errors.Is(err, interrupted) || x.launches != before || saved.Delivery != prior.Delivery {
				t.Fatal("overwrote malformed ticket", err)
			}
		})
	}
}

func TestGithubAbandonedRetryReleasesTicket(t *testing.T) {
	for _, tc := range []struct {
		state, boot string
		resume      int
	}{
		{"running", "new", 0},
		{"interrupted", "new", 0},
		{"interrupted", "old", 1},
		{"blocked", "old", 1},
		{"launch-failed", "old", 1},
		{"waiting", "old", 1},
	} {
		t.Run(tc.state+"/"+tc.boot, func(t *testing.T) {
			x := newWakeFixture(t, "author")
			g := x.grant
			g.Resume = tc.resume
			dir := x.f.dir
			retry := sessionTicket{Assignment: g.id(x.Policy), Thread: "102.1", Event: head, Resume: g.Resume}
			st := SessionStatus{Assignment: retry.Assignment, Session: nativeID, State: tc.state, Boot: "old", Event: head}
			if retry.due(st, x.grant, "old") || !retry.due(st, g, tc.boot) {
				t.Fatal("expected retry only after reboot or resume")
			}
			for _, delivery := range []string{key("previous"), ""} {
				st.Delivery = delivery // Empty on pre-delivery checkpoints.
				x.write("sessions/"+st.Assignment+".json", st)
				for _, ticket := range []sessionTicket{retry, {Assignment: key("other"), Thread: "103.1", Event: base}} {
					lock, err := sessionLock(dir)
					if err != nil {
						t.Fatal(err)
					}
					// The fake runner exits without writing its first checkpoint.
					err = x.deliverTicket(t.Context(), dir, lock, ticket)
					lock.Close()
					if err != nil || x.ticket.Assignment != ticket.Assignment || x.ticket.Delivery == delivery {
						t.Fatal(err, x.ticket, st)
					}
				}
			}
		})
	}
}

func TestGithubAbandonedTicketFence(t *testing.T) {
	x := newWakeFixture(t, "review")
	if err := x.run(); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	dir := x.f.dir
	lock, err := sessionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	prior := x.ticket
	if err = os.Remove(prior.attemptPath(dir)); err != nil {
		t.Fatal(err)
	}
	for _, st := range []SessionStatus{
		{Assignment: "wrong", Delivery: prior.Delivery},
		{Assignment: prior.Assignment, State: "running"},
		{Assignment: prior.Assignment, State: "waiting", Session: "malformed"},
		{Assignment: prior.Assignment, State: "unknown", Session: nativeID, Delivery: key("previous")},
		{Assignment: prior.Assignment, State: "interrupted", Session: nativeID, Delivery: "broken"},
		{Assignment: prior.Assignment, State: "complete", Session: nativeID, Delivery: "broken"},
	} {
		x.write("sessions/"+prior.Assignment+".json", st)
		if err := x.deliverTicket(t.Context(), dir, lock, sessionTicket{Assignment: key("other")}); !errors.Is(err, interrupted) || x.launches != 1 {
			t.Fatal(err, st)
		}
	}
}

func TestGithubAbandonedTicketFenceExactReceipt(t *testing.T) {
	for _, state := range []string{localRejected, localStarting, "different-ticket"} {
		t.Run(state, func(t *testing.T) {
			x := newWakeFixture(t, "review")
			if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 {
				t.Fatal(err, x.launches)
			}
			dir := x.f.dir
			prior := x.ticket
			x.write("sessions/"+prior.Assignment+".json", SessionStatus{Assignment: "malformed-legacy-status"})
			if state == "different-ticket" {
				prior.Thread = "999.1"
				if err := prior.writeAttempt(dir, localAttempt{State: localRejected}); err != nil {
					t.Fatal(err)
				}
			} else if err := prior.writeAttempt(dir, localAttempt{State: state}); err != nil {
				t.Fatal(err)
			}
			lock, err := sessionLock(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			err = x.deliverTicket(t.Context(), dir, lock, sessionTicket{Assignment: key("independent")})
			if state == localRejected {
				if err != nil || x.launches != 2 || x.ticket.Delivery == prior.Delivery {
					t.Fatal(err, x.launches, x.ticket.Delivery)
				}
			} else if !errors.Is(err, interrupted) || x.launches != 1 || x.ticket.Delivery != prior.Delivery {
				t.Fatal(err, x.launches, x.ticket.Delivery)
			}
		})
	}
}

func TestGithubIncompleteThread(t *testing.T) {
	x := newWakeFixture(t, "thread")
	delete(x.Mentions, "102.1")
	if err := x.run(); !errors.Is(err, interrupted) || len(x.f.github.state.Pending) != 1 {
		t.Fatal(err)
	}
	var pass githubPass
	ctx := context.WithValue(t.Context(), passKey{}, &pass)
	if err := x.dispatchEvents(ctx, x.svc, x.f.dir); err != nil {
		t.Fatal(err)
	}
	for _, w := range x.f.github.state.Pending {
		if !pass.held(w) {
			t.Fatal("missing thread record", w)
		}
	}
}

func TestGithubScheduledContention(t *testing.T) {
	for _, role := range []string{"review", "thread"} {
		t.Run(role, func(t *testing.T) {
			x := newWakeFixture(t, role)
			lock, err := sessionLock(x.f.dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			var pass githubPass
			ctx := context.WithValue(t.Context(), passKey{}, &pass)
			err = x.withReviewConfig(ctx, x.f.dir, func() error {
				if role == "thread" {
					return x.dispatchEvents(ctx, x.svc, x.f.dir)
				}
				return x.cycle(ctx)
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range x.f.github.state.Pending {
				if !pass.held(w) {
					t.Fatal("busy session was skipped", w)
				}
				w.Repository = "another/repo"
				if pass.held(w) {
					t.Fatal("unrelated repository blocked")
				}
			}
		})
	}
}

func TestGithubBaselinePending(t *testing.T) {
	x := newWakeFixture(t, "author")
	h := x.f.github
	h.limits[30] = 0
	if !errors.Is(x.run(), inboxUnavailable) || x.calls != 0 {
		t.Fatal("unexpected optional read")
	}
	scan := channelState{Version: 1, Pending: map[string]map[string]channelRef{}}
	deliver := func() {
		scan.Started = time.Now().UTC()
		scan.LastScan = scan.Started
		x.write("channel.json", scan)
		if err := x.f.deliver(func(string, string, string, string, string) {}); err != nil {
			t.Fatal(err)
		}
	}
	scan.Incomplete = true
	deliver()
	x.f.completeScheduled(time.Now(), x.Mentions, githubPass{})
	if len(h.state.Pending) != 1 {
		t.Fatal("incomplete intake")
	}
	scan.Incomplete = false
	started := time.Now()
	x.batch.Items[0].Generation++
	if err := h.accept(x.batch); err != nil {
		t.Fatal(err)
	}
	deliver()
	x.f.completeScheduled(started, x.Mentions, githubPass{})
	if len(h.state.Pending) != 1 {
		t.Fatal("concurrent generation lost")
	}
	x.rows = append(x.rows, x.rows[0])
	x.rows[1].Number = 32
	if err := x.dispatchSession(t.Context(), x.svc, x.f.dir); !errors.Is(err, changed) || len(h.state.Pending) != 1 {
		t.Fatal("ambiguous baseline", err)
	}
	x.rows = x.rows[:1]
	x.pageFailure = 1
	if err := x.dispatchSession(t.Context(), x.svc, x.f.dir); err == nil || len(h.state.Pending) != 1 {
		t.Fatal("incomplete baseline", err)
	}
	x.pageFailure = 0
	lock, err := sessionLock(x.f.dir)
	if err != nil {
		t.Fatal(err)
	}
	other := x.batch.Items[0]
	other.Number = 33
	closed := x.rows[0]
	closed.Number, closed.State = 33, "closed"
	x.extraDetails = map[string]remotePR{"/repos/sample/service/pulls/33": closed}
	x.batch.Items = append(x.batch.Items, other)
	if err := h.accept(x.batch); err != nil {
		t.Fatal(err)
	}
	deliver()
	baseline := func() {
		t.Helper()
		started := time.Now()
		var pass githubPass
		ctx := context.WithValue(t.Context(), passKey{}, &pass)
		ctx = context.WithValue(ctx, authorPageKey{}, &authorPages{})
		if err := x.dispatchSession(ctx, x.svc, x.f.dir); err != nil {
			t.Fatal(err)
		}
		if err := x.cycle(ctx); err != nil {
			t.Fatal(err)
		}
		x.f.completeScheduled(started, x.Mentions, pass)
	}
	baseline()
	lock.Close()
	id := key(x.Policy.Handle, x.batch.Items[0].Key)
	if len(h.state.Pending) != 1 || h.state.Pending[id].Item.Generation != 2 || x.launches != 0 {
		t.Fatal("busy session lost generation or blocked unrelated work", h.state.Pending)
	}
	baseline()
	if len(h.state.Pending) != 1 || x.launches != 1 {
		t.Fatal("launch without checkpoint", x.launches, h.state.Pending)
	}
	x.write("sessions/"+x.ticket.Assignment+".json", SessionStatus{Assignment: x.ticket.Assignment, Delivery: x.ticket.Delivery, Session: nativeID, State: "waiting", Discussion: x.ticket.Discussion, Event: x.ticket.Event, Feedback: x.ticket.Feedback})
	baseline()
	if x.launches != 1 {
		t.Fatal("duplicate launch")
	}
	h.state = githubState{}
	if err := readPrivate(h.path, &h.state); err != nil {
		t.Fatal(err)
	}
	if len(h.state.Pending) != 0 {
		t.Fatal("baseline retained zero allowance hint")
	}
	if err := h.accept(x.batch); err != nil || len(h.state.Pending) != 0 {
		t.Fatal("duplicate after restart", err)
	}
}

func TestGithubTargetWithoutTimers(t *testing.T) {
	for _, role := range []string{"author", "thread", "review"} {
		t.Run(role, func(t *testing.T) {
			x := newWakeFixture(t, role)
			select {
			case <-x.f.githubWake:
			default:
				t.Fatal("no wake")
			}
			if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 || x.ticket.Delivery == "" || x.ticket.Discussion == "" || len(x.f.github.state.Pending) != 1 {
				t.Fatal(err, x.ticket, x.launches)
			}
			wantPages := 0
			if role == "author" {
				wantPages = 1 // Only the issue-only author needs discovery to prove uniqueness.
			}
			if x.pages != wantPages {
				t.Fatalf("%s wake read %d /pulls pages, want %d", role, x.pages, wantPages)
			}
			switch role {
			case "author":
				if x.ticket.AuthorPR != 31 || x.ticket.Feedback != 76 || x.ticket.Assignment != x.grant.id(x.Policy) {
					t.Fatal(x.ticket)
				}
			case "thread":
				if x.ticket.Anchor != "102.1" || x.ticket.EventActor != "U1" {
					t.Fatal(x.ticket)
				}
			case "review":
				if x.ticket.Review == nil || x.ticket.Review.PR != 31 {
					t.Fatal(x.ticket)
				}
			}
			if role == "review" {
				dir := x.f.dir
				t.Setenv("HOME", dir)
				t.Setenv("PATH", dir)
				installSessionGuest(t, dir)
				p := x.Policy
				p.TeamRoot = dir
				lock, err := sessionLock(dir)
				if err != nil {
					t.Fatal(err)
				}
				err = runLockedSession(t.Context(), dir, p, lock)
				lock.Close()
				if err != nil {
					t.Fatal(err)
				}
				st, err := readSession(dir, p, *x.ticket.Review)
				if err != nil || st.Delivery != x.ticket.Delivery || st.Turns != 1 || st.State != "waiting" {
					t.Fatal(err, st)
				}
			} else {
				x.write("sessions/"+x.ticket.Assignment+".json", SessionStatus{Assignment: x.ticket.Assignment, Delivery: x.ticket.Delivery, Session: nativeID, State: "waiting", Started: time.Now().UTC(), Discussion: x.ticket.Discussion, Event: x.ticket.Event, Feedback: x.ticket.Feedback, PR: 31})
			}
			if err := x.run(); err != nil || x.launches != 1 || len(x.f.github.state.Pending) != 0 {
				t.Fatal(err, x.launches)
			}
			if err := x.f.github.accept(x.batch); err != nil || len(x.f.github.state.Pending) != 0 {
				t.Fatal("duplicate delivery", err)
			}
		})
	}
}
func (x *wakeFixture) populate() {
	for len(x.rows) < 201 {
		pr := x.rows[0]
		pr.Number = 100 + len(x.rows)
		pr.Body = ""
		x.rows = append(x.rows, pr)
	}
}
func TestGithubDiscoveryGuard(t *testing.T) {
	for _, mode := range []string{"ambiguous", "incomplete"} {
		for _, wakeFirst := range []bool{false, true} {
			t.Run(fmt.Sprint(mode, wakeFirst), func(t *testing.T) {
				x := newWakeFixture(t, "author")
				x.populate()
				x.AuthorAssignment, x.AuthorPR = x.grant.id(x.Policy), 31
				if mode == "ambiguous" {
					x.rows[200].Body = x.rows[0].Body
				} else {
					x.pageFailure = 2
				}
				for _, target := range []bool{wakeFirst, !wakeFirst} {
					var err error
					if target {
						err = x.run()
					} else {
						err = x.dispatchSession(t.Context(), x.svc, x.f.dir)
					}
					if err == nil || x.launches != 0 || len(x.f.github.state.Pending) != 1 {
						t.Fatal(err, x.ticket)
					}
				}
				x.rows[200].Body = ""
				x.pageFailure = 0
				if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 {
					t.Fatal(err, x.ticket)
				}
			})
		}
	}
}
func TestGithubBaselineCapacity(t *testing.T) {
	x := newWakeFixture(t, "author")
	x.populate()
	x.f.github.limits[30] = 0
	if x.run() == nil || x.calls != 0 {
		t.Fatal("zero allowance")
	}
	for range 60 {
		ctx := context.WithValue(t.Context(), authorPageKey{}, &authorPages{})
		if err := x.dispatchSession(ctx, x.svc, x.f.dir); err != nil {
			t.Fatal(err)
		}
		snap, err := x.svc.scan(ctx, x.Journal)
		if err != nil || snap.authorPR != 31 || x.ticket.Feedback != 76 || len(snap.excluded) != 201 {
			t.Fatal(err, snap.authorPR)
		}
	}
	if x.launches != 60 || x.pages != 180 || len(x.f.github.state.Usage) != 0 {
		t.Fatal(x.launches, x.pages)
	}
}
func TestGithubRetention(t *testing.T) {
	for _, mode := range []string{"unknown", "wrong identity", "rename", "busy", "paused", "overwritten", "new generation", "crash"} {
		t.Run(mode, func(t *testing.T) {
			x := newWakeFixture(t, "author")
			h := x.f.github
			switch mode {
			case "unknown":
				delete(h.config.Routes[0].Readers, x.Policy.Handle)
			case "wrong identity":
				x.wrongIdentity = true
			case "rename":
				x.wrongRepo = true
			case "busy":
				lock, err := sessionLock(x.f.dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			case "paused":
				x.write("pause-author", true)
			case "overwritten":
				x.write("session-ticket.json", sessionTicket{Assignment: "another", Delivery: "unconsumed"})
			case "new generation":
				save := x.save
				x.save = func() error {
					x.batch.Items[0].Generation = 2
					if err := h.accept(x.batch); err != nil {
						return err
					}
					return save()
				}
			case "crash":
				save := x.save
				x.save = func() error {
					if err := save(); err != nil {
						return err
					}
					return interrupted
				}
			}
			err := x.run()
			if len(h.state.Pending) != 1 {
				t.Fatal("lost generation", mode)
			}
			if mode == "new generation" {
				for _, w := range h.state.Pending {
					if w.Item.Generation != 2 {
						t.Fatal(w)
					}
				}
			} else if err == nil || x.launches != 0 {
				t.Fatal(err, x.launches)
			}
			if mode == "unknown" && x.calls != 0 {
				t.Fatal("unbudgeted request")
			}
			if mode == "crash" {
				if readPrivate(h.path, &h.state) != nil || readPrivate(filepath.Join(x.f.dir, "journal.json"), x.Journal) != nil || x.AuthorPR != 31 {
					t.Fatal("missing durable state")
				}
				x.save = func() error { return nil }
				if err = x.run(); !errors.Is(err, interrupted) || x.launches != 1 || x.pages != 2 {
					t.Fatal(err, x.launches, x.pages)
				}
			}
		})
	}
}
func TestGithubQuotaRestart(t *testing.T) {
	x := newWakeFixture(t, "author")
	h := x.f.github
	h.limits[30] = 2
	first, second := githubMeter{h, 30}, githubMeter{h, 30}
	if first.reserve() != nil || second.reserve() != nil {
		t.Fatal("shared budget")
	}
	h.state = githubState{}
	if err := readPrivate(h.path, &h.state); err != nil || !errors.Is(second.reserve(), inboxUnavailable) {
		t.Fatal(err)
	}
	h.limits[30] = 3
	if first.observe(&http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"120"}}}) != nil || second.reserve() == nil {
		t.Fatal("throttle")
	}
}

func TestGithubTicketReplay(t *testing.T) {
	x := newWakeFixture(t, "author")
	launch := x.launch
	x.launch = func(string, *os.File) error { return nil }
	if err := x.run(); !errors.Is(err, interrupted) || len(x.f.github.state.Pending) != 1 {
		t.Fatal(err)
	}
	var pending sessionTicket
	if err := readPrivate(filepath.Join(x.f.dir, "session-ticket.json"), &pending); err != nil || pending.AuthorPR != 31 || pending.Delivery == "" {
		t.Fatal(err, pending)
	}
	x.launch = launch
	x.rows = append(x.rows, x.rows[0])
	x.rows[1].Number = 32
	if err := x.run(); !errors.Is(err, changed) || x.launches != 0 {
		t.Fatal(err)
	}
	x.rows = x.rows[:1]
	if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 || x.ticket.AuthorPR != 31 {
		t.Fatal(err, x.ticket)
	}
}

func TestGithubMetadataBridge(t *testing.T) {
	for _, suffix := range []string{"", "?redirect=1", "/", "/actions", "-other"} {
		r := providerRequest{Method: "GET", URL: github + "/repos/sample/service" + suffix}
		_, err := r.authorizedRequest(t.Context(), "sample/service", "C1", "guest", "guest")
		if (err == nil) != (suffix == "") {
			t.Fatal(suffix, err)
		}
	}
}

func TestGithubUnrelatedPull(t *testing.T) {
	x := newWakeFixture(t, "author")
	x.rows[0].Body = "Issue: Closes #123"
	if err := x.run(); err != nil || x.launches != 0 || x.pages != 0 || len(x.f.github.state.Pending) > 0 {
		t.Fatal(err, x.launches, x.pages)
	}
}

func TestGithubPerPullRevocation(t *testing.T) {
	x := newWakeFixture(t, "ordinary")
	x.Jobs = map[int]*Job{31: {Phase: "waiting"}, 32: {Phase: "waiting"}}
	if err := x.run(); err != nil || !x.Jobs[31].Revoked || x.Jobs[32].Revoked || x.launches != 0 {
		t.Fatal(err, x.Jobs)
	}
}

func TestGithubMissingRequestFence(t *testing.T) {
	for _, request := range []bool{false, true} {
		for _, deadline := range []string{"reminder", "escalation"} {
			t.Run(fmt.Sprint(request, deadline), func(t *testing.T) {
				x := newWakeFixture(t, "ordinary")
				x.rows[0].Body, x.rows[0].User.Login = "Reviewers: @reader", x.Policy.Author
				world := setup()
				world.Pulls = map[int]Pull{31: {Number: 31, Head: head, Base: base, Open: true, Assigned: true, Author: x.Policy.Author}}
				world.Requests = map[string]Receipt{}
				e := world.tick(t)
				e.feed = x.f
				job := e.Jobs[31]
				original := *job
				x.Jobs = e.Jobs
				world.now = job.Deadline
				if deadline == "escalation" {
					world.now = job.Escalate
				}
				old := time.Now().UTC()
				if err := x.run(); err != nil || job.Deadline != original.Deadline || job.Escalate != original.Escalate || x.launches != 0 {
					t.Fatal(err, job)
				}
				scan := channelState{Started: old, LastScan: time.Now().UTC(), Version: 1, Pending: map[string]map[string]channelRef{}}
				deliver := func() {
					x.write("channel.json", scan)
					if err := x.f.deliver(func(string, string, string, string, string) {}); err != nil {
						t.Fatal(err)
					}
				}
				noPost := func() {
					t.Helper()
					if err := e.cycle(t.Context()); err != nil || len(world.Posts) != 0 {
						t.Fatal(err, world.Posts)
					}
				}
				deliver()
				noPost()
				scan.Started = time.Now().UTC()
				x.write("channel.json", scan)
				noPost() // committed, not consumed
				scan.Incomplete = true
				deliver()
				noPost()
				scan.Incomplete = false
				scan.Replies = map[string]ReplyCursor{"10.1": {Count: 1}}
				deliver()
				noPost()
				scan.Replies = nil
				deliver()
				if request {
					r, ok := e.Policy.request("U1", "12.1", "12.1", "<@U2> Please review #31", world.now)
					if !ok {
						t.Fatal("request")
					}
					r.Head = head
					world.Requests[r.ID] = r
				}
				if err := e.cycle(t.Context()); err != nil {
					t.Fatal(err)
				}
				for _, kind := range []string{"reminder", "escalate"} {
					if world.Posts[key(job.Execution, kind)] && request && job.Thread == "" {
						t.Fatal("missing request despite verified receipt")
					}
				}
				if request && job.Request == "" || !request && len(world.Posts) != 1 {
					t.Fatal(job, world.Posts)
				}
				x.f.completeScheduled(time.Now(), nil, githubPass{})
				if len(x.f.github.state.Pending) != 1 {
					t.Fatal("scheduled work completed without exact evidence")
				}
			})
		}
	}
}
