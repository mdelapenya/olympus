package supervisor

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func TestDirectedReviewEnrollment(t *testing.T) {
	for _, test := range []string{"older PR", "prior ping", "edited", "wrong sender", "stale pin", "reassigned", "duplicate", "closed"} {
		t.Run(test, func(t *testing.T) {
			p, _ := sessionFixture()
			p.NewPRsOnly = true
			dir := t.TempDir()
			c := &reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/workspace/reviews", TeamDir: "/workspace/team", Since: "9.0", dir: dir}
			if test == "prior ping" {
				c.Since = "12.0"
			}
			if err := privatejson.Write(filepath.Join(dir, "mentions.json"), mentionConfig{Since: "2.0"}, 0600); err != nil {
				t.Fatal(err)
			}
			text := "<@U2> Please review #1"
			if test == "stale pin" {
				text = fmt.Sprintf("<@U2> review <%s> %s", p.url(1), base)
			}
			r, ok := p.request(p.Sender, "11.2", "11.2", text, time.Now())
			if !ok {
				t.Fatal(text)
			}
			m := &Mention{Job: Job{Request: "11.2", Thread: "11.2", Phase: "complete", Verdict: "REVIEW", Execution: key("mention", p.Workspace, p.Channel, p.Bot, "11.2")}, Digest: key(p.Sender, text), Actor: p.Sender}
			if test == "edited" {
				text += "!"
			}
			author, reviewer, state := "writer", "reader", "open"
			if test == "wrong sender" {
				author = "stranger"
			}
			if test == "reassigned" {
				reviewer = "other"
			}
			if test == "closed" {
				state = "closed"
			}
			pr := fmt.Sprintf(`{"number":1,"changed_files":1,"created_at":"1970-01-01T00:00:00Z","state":%q,"user":{"login":%q},"body":"Reviewers: @%s","head":{"sha":%q},"base":{"sha":%q}}`, state, author, reviewer, head, base)
			s := service{Policy: p, github: "guest", bot: "guest", reader: "guest", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/graphql":
					return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
				case "/api/auth.test":
					return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
				case "/repos/sample/service/pulls":
					return response("[" + pr + "]"), nil
				case "/repos/sample/service/pulls/1":
					return response(pr), nil
				case "/api/conversations.replies":
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"11.2","user":"U1","text":%q}]}`, text)), nil
				}
				t.Fatal(req.URL.Path)
				return nil, nil
			})}}
			j := &Journal{Policy: p, native: c, Mentions: map[string]*Mention{"11.2": m}, Receipts: map[string]Receipt{r.ID: r}}
			snap, err := s.scan(t.Context(), j)
			if err != nil {
				t.Fatal(err)
			}
			if test == "prior ping" {
				if j.nativePR(1) || snap.excluded[1] != "policy-excluded" {
					t.Fatal(snap)
				}
				return
			}
			if !j.nativePR(1) {
				t.Fatal("no route")
			}
			if test == "stale pin" {
				prior := ReviewSession{Request: r.ID, Head: base, Status: SessionStatus{Session: nativeID, Turns: 1}}
				got, err := s.reviewEvidence(t.Context(), r, m, c, prior)
				if err != nil || got.Head != head {
					t.Fatal(got, err)
				}
				prior.Request += "other"
				got, err = s.reviewEvidence(t.Context(), r, m, c, prior)
				if err != nil || got.Number != 0 {
					t.Fatal("unrelated acceptance")
				}
			}
			if test == "older PR" {
				got, err := s.reviewEvidence(t.Context(), r, m, c, ReviewSession{})
				if err != nil || got.Head != head {
					t.Fatal(got, err)
				}
				return
			}
			if test == "duplicate" {
				g := c.grant(p, 1, head, p.Sender, m.Request)
				if err := privatejson.Write(filepath.Join(dir, "sessions", g.id(p)+".json"), SessionStatus{Assignment: g.id(p), State: "complete", Session: nativeID}, 0600); err != nil {
					t.Fatal(err)
				}
			}
			e := engine{Journal: j, source: s, now: time.Now, paused: func() bool { return false }, save: func() error { return nil }}
			if err = e.cycle(t.Context()); err != nil {
				t.Fatal(err)
			}
			if (test == "duplicate") != (j.ReviewSessions[1].Status.State == "complete") {
				t.Fatal(j.ReviewSessions)
			}
		})
	}
}
func TestReviewRecoveryAndTicket(t *testing.T) {
	p, _ := sessionFixture()
	dir := t.TempDir()
	c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/review", TeamDir: "/team", Since: "9.0", Replace: map[int]string{1: "failed"}}
	r := Receipt{PR: 1, ID: "receipt"}
	j := &Job{Phase: "running", Execution: "failed", Request: r.ID}
	if c.canReplace(j, r) {
		t.Fatal("live worker")
	}
	j.ReviewInterrupted = true
	if !c.canReplace(j, r) {
		t.Fatal("explicit recovery")
	}
	j.Verdict = "APPROVE"
	if c.canReplace(j, r) {
		t.Fatal("unpublished verdict")
	}
	if err := privatejson.Write(filepath.Join(dir, "review-sessions.json"), c, 0600); err != nil {
		t.Fatal(err)
	}
	g := c.grant(p, 1, head, p.Sender, "11.2")
	ticket := sessionTicket{Review: &g, Event: g.Head}
	if _, err := ticketGrant(dir, p, ticket); err != nil || !strings.Contains(g.prompt(), head) || !strings.Contains(g.prompt(), p.url(1)) {
		t.Fatal(g, err)
	}
	g.Workdir = "/other"
	if _, err := ticketGrant(dir, p, ticket); err == nil {
		t.Fatal("redirected checkout")
	}
}

func TestReplacementReviewAfterWithdrawal(t *testing.T) {
	for _, revision := range []string{base, head} {
		for _, withdrawn := range []bool{false, true} {
			x := newWakeFixture(t, "review")
			x.native, _ = reviewConfig(x.f.dir, x.Policy)
			p := x.Policy
			var orig Receipt
			for _, r := range x.Receipts {
				orig = r
			}
			old := x.native.grant(p, 31, revision, p.Sender, "102.1")
			st := SessionStatus{Assignment: old.id(p), State: "waiting", Turns: 1, Session: nativeID, Event: revision}
			x.write("sessions/"+st.Assignment+".json", st)
			x.ReviewSessions = map[int]ReviewSession{31: {Head: revision, Request: orig.ID, Status: st}}
			m := *x.Mentions["102.1"]
			m.Thread = "103.1"
			m.Request = m.Thread
			m.Execution = key("mention", p.Workspace, p.Channel, p.Bot, m.Request)
			x.Mentions[m.Request] = &m
			r, _ := p.request(m.Actor, m.Request, m.Thread, x.text, time.Now())
			x.Receipts[r.ID] = r
			tr := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/conversations.replies" {
					ts := req.URL.Query().Get("ts")
					text := x.text
					if withdrawn && ts == "102.1" {
						text = "withdrawn"
					}
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":%q,"user":"U1","text":%q}]}`, ts, text)), nil
				}
				return tr.RoundTrip(req)
			})
			snap := newSnapshot()
			snap.Pulls[31] = Pull{Number: 31, Assigned: true, Open: true, Head: head, Author: p.Author}
			if err := x.nativeReviews(t.Context(), x.svc, snap); err != nil {
				t.Fatal(err)
			}
			if withdrawn {
				if x.launches != 1 || x.ticket.Review.Request != m.Request || x.ReviewSessions[31].Request != r.ID {
					t.Fatal(revision, x.launches, x.ticket)
				}
			} else if x.ReviewSessions[31].Request != orig.ID || x.launches > 1 {
				t.Fatal(x.ReviewSessions)
			}
		}
	}
}

func TestNativeReassignmentRequiresNewRequest(t *testing.T) {
	for _, revision := range []string{head, base} {
		for _, closed := range []bool{false, true} {
			x := newWakeFixture(t, "review")
			x.native, _ = reviewConfig(x.f.dir, x.Policy)
			x.now = func() time.Time { return time.Unix(103, 0) }
			dispatch := func() {
				snap := newSnapshot()
				p, err := x.svc.convert(x.rows[0])
				if err != nil {
					t.Fatal(err)
				}
				snap.Pulls[p.Number] = p
				snap.details[p.Number] = true
				if err = x.nativeReviews(t.Context(), x.svc, snap); err != nil {
					t.Fatal(err)
				}
			}
			dispatch()
			old := x.ticket.Assignment
			x.write("sessions/"+old+".json", SessionStatus{Assignment: old, Session: nativeID, State: "waiting", Turns: 1, Event: head})
			orig := x.rows[0].Body
			if closed {
				x.rows[0].State = "closed"
			} else {
				x.rows[0].Body = "Reviewers: @someone"
			}
			dispatch()
			var saved Journal
			if err := readPrivate(filepath.Join(x.f.dir, "journal.json"), &saved); err != nil {
				t.Fatal(err)
			}
			x.ReviewSessions = saved.ReviewSessions
			x.rows[0].Head.SHA = revision
			x.rows[0].Body = orig
			x.rows[0].State = "open"
			dispatch()
			if x.launches != 1 || x.ReviewSessions[31].Request != "" {
				t.Fatal("old request reused")
			}
			p := x.Policy
			m := *x.Mentions["102.1"]
			m.Thread = "104.1"
			m.Request = m.Thread
			m.Execution = key("mention", p.Workspace, p.Channel, p.Bot, m.Request)
			x.Mentions[m.Request] = &m
			r, _ := p.request(m.Actor, m.Request, m.Thread, x.text, time.Now())
			x.Receipts[r.ID] = r
			tr := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/conversations.replies" {
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"104.1","user":"U1","text":%q}]}`, x.text)), nil
				}
				return tr.RoundTrip(req)
			})
			dispatch()
			if x.launches != 2 || x.ticket.Assignment == old || x.ticket.Previous != "" || x.ticket.Review.Request != m.Request {
				t.Fatal(x.launches, x.ticket)
			}
		}
	}
}

func TestRevocationDuringCandidateDispatch(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.native, _ = reviewConfig(x.f.dir, x.Policy)
	p := x.Policy
	var ids []string
	for id := range x.Receipts {
		ids = append(ids, id)
	}
	m := *x.Mentions["102.1"]
	m.Request, m.Thread = "102.2", "102.2"
	m.Execution = key("mention", p.Workspace, p.Channel, p.Bot, m.Request)
	x.Mentions[m.Request] = &m
	r, _ := p.request(m.Actor, m.Request, m.Thread, x.text, time.Now())
	x.Receipts[r.ID] = r
	ids = append(ids, r.ID)
	id := x.native.grant(p, 31, head, p.Sender, "102.1").id(p)
	x.ReviewSessions = map[int]ReviewSession{31: {Request: ids[0], Status: SessionStatus{Assignment: id}}}
	// The runner finishes after selection, before the first locked refresh.
	x.write("sessions/"+id+".json", SessionStatus{Assignment: id, RevokedAt: time.Unix(103, 0)})
	if err := x.dispatchCandidates(t.Context(), x.svc, newSnapshot(), ids, map[int]int{31: 2}); err != nil || x.launches != 0 || x.nativeRequest(r) != nil {
		t.Fatal(err, x.launches, x.ReviewSessions)
	}
}

func TestRemovalBeforeFirstReview(t *testing.T) {
	for _, targeted := range []bool{false, true} {
		x := newWakeFixture(t, "review")
		x.native, _ = reviewConfig(x.f.dir, x.Policy)
		x.now = func() time.Time { return time.Unix(103, 0) }
		snap := newSnapshot()
		p, err := x.svc.convert(x.rows[0])
		if err != nil {
			t.Fatal(err)
		}
		snap.Pulls[31] = p
		snap.details[31] = true
		dispatch := func() {
			t.Helper()
			if err := x.nativeReviews(t.Context(), x.svc, snap); err != nil {
				t.Fatal(err)
			}
		}
		lock, err := sessionLock(x.f.dir)
		if err != nil {
			t.Fatal(err)
		}
		dispatch()
		lock.Close()
		if x.launches != 0 || len(x.ReviewSessions) != 0 {
			t.Fatal("expected deferred dispatch")
		}
		body := x.rows[0].Body
		x.rows[0].Body = "Reviewers: @someone"
		if !targeted {
			removed := p
			removed.Assigned = false
			snap.Pulls[31] = removed
		}
		dispatch()
		var saved Journal
		if err := readPrivate(filepath.Join(x.f.dir, "journal.json"), &saved); err != nil {
			t.Fatal(err)
		}
		x.ReviewSessions = saved.ReviewSessions
		x.rows[0].Body = body
		snap.Pulls[31] = p
		dispatch()
		if x.launches != 0 || x.ReviewSessions[31].RetiredAt.IsZero() {
			t.Fatal(targeted, x.launches, x.ReviewSessions)
		}
	}
}

func TestReviewAlertRetirement(t *testing.T) {
	for _, detached := range []bool{false, true} {
		x := newWakeFixture(t, "review")
		x.native, _ = reviewConfig(x.f.dir, x.Policy)
		cutoff := time.Unix(101, 0).UTC()
		x.now = func() time.Time { return cutoff }
		id := x.native.grant(x.Policy, 31, head, x.Policy.Sender, "99.1").id(x.Policy)
		x.ReviewSessions = map[int]ReviewSession{31: {Request: "old", Status: SessionStatus{Assignment: id}}}
		a := &Mention{Job: Job{Request: "100.1", Thread: "100.1", Phase: "event"}, Owner: reviewOwner(31), Actor: x.Policy.Sender}
		x.Mentions[a.Request] = a
		snap := newSnapshot()
		if detached {
			x.write("sessions/"+id+".json", SessionStatus{Assignment: id, RevokedAt: cutoff})
			x.refreshReviews(x.f.dir)
		} else {
			snap.Pulls[31] = Pull{Number: 31, Open: true}
			if err := x.retireNative(snap); err != nil {
				t.Fatal(err)
			}
		}
		if a.Phase != "retired" {
			t.Fatal(detached, a)
		}
		// Simulate rediscovery after the cutoff was recorded.
		a.Phase = "event"
		p, err := x.svc.convert(x.rows[0])
		if err != nil {
			t.Fatal(err)
		}
		snap.Pulls[31] = p
		if err = x.nativeReviews(t.Context(), x.svc, snap); err != nil {
			t.Fatal(err)
		}
		if x.launches != 1 || a.Phase != "retired" || x.ticket.Alert != "" || x.ticket.Thread != "102.1" {
			t.Fatal(detached, x.launches, a, x.ticket)
		}
	}
}
