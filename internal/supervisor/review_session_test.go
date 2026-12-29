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
