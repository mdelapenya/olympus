package supervisor

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDiscussionSnapshot(t *testing.T) {
	p, _ := sessionFixture()
	body := "first"
	inline := "[]"
	broken := false
	svc := service{Policy: p, github: "guest", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/issues/1":
			return response(`{"number":1,"state":"open","labels":[{"name":"owner:reader"}]}`), nil
		case "/repos/sample/service/issues/1/comments":
			return response(fmt.Sprintf(`[{"id":1,"user":{"login":"writer"},"body":%q,"updated_at":"2026-01-01T00:00:00Z"}]`, body)), nil
		case "/repos/sample/service/pulls/1/reviews":
			return response("[]"), nil
		case "/repos/sample/service/pulls/1/comments":
			if broken {
				return nil, unavailable
			}
			return response(inline), nil
		}
		t.Fatal(req.URL)
		return nil, invalid
	})}}
	read := func() string {
		d, err := svc.discussionSnapshot(t.Context(), 1, true, "writer")
		if err != nil {
			t.Fatal(err)
		}
		return d.Digest
	}
	base := read()
	inline = `[{"id":2,"body":"reply","user":{"login":"writer"}}]`
	if read() == base {
		t.Fatal("inline reply missed")
	}
	inline = `[{"id":3,"body":"own","user":{"login":"reader"}}]`
	if read() != base {
		t.Fatal("removal or self reply")
	}
	first, err := svc.issueDiscussion(t.Context(), 1)
	if err != nil || first.Digest == "" {
		t.Fatal(err)
	}
	body = "approved"
	next, err := svc.issueDiscussion(t.Context(), 1)
	if err != nil || next.Digest == first.Digest || read() == base {
		t.Fatal("edited issue comment")
	}
	broken = true
	if d, err := svc.discussionSnapshot(t.Context(), 1, true, "writer"); err == nil || d.Digest != "" {
		t.Fatal("partial snapshot")
	}
	st := SessionStatus{State: "waiting", Session: nativeID, Started: time.Unix(42, 0)}
	var ticket sessionTicket
	if err = observeDiscussion(t.TempDir(), &st, &ticket, next); err != nil || !ticket.discussionChanged(st) {
		t.Fatal(err)
	}
	st.Discussion = next.Digest
	if ticket.discussionChanged(st) {
		t.Fatal("replayed")
	}
	var summary string
	_, err = sessionEvents(strings.NewReader(`{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS WAITING issue #1"}}`), "codex", &st, func() error { return nil }, &summary)
	if err != nil || st.Issue != 1 || st.PR != 0 {
		t.Fatal(err)
	}
}

func TestUnchangedHeadDelivery(t *testing.T) {
	p, _ := sessionFixture()
	g := (&reviewEnrollment{}).grant(p, 1, head, p.Sender, "12.1")
	for _, phase := range []string{"waiting", "complete", "running", "interrupted", "blocked"} {
		st := SessionStatus{State: phase, Event: head, Discussion: "before", Session: nativeID, Boot: "same"}
		ticket := sessionTicket{Event: head, Discussion: "after"}
		if ticket.due(st, g, "same") != (phase == "waiting" || phase == "complete") {
			t.Fatal(phase)
		}
		st.Discussion = ticket.Discussion
		if ticket.due(st, g, "same") {
			t.Fatal("duplicate", phase)
		}
	}
}

func TestSlackTurnPreservesFirstDiscussionBoundary(t *testing.T) {
	st := SessionStatus{State: "waiting", Started: time.Unix(100, 0)}
	st.subscribe(31, 0)
	st.Started = time.Unix(110, 0)
	st.subscribe(31, 0)
	var ticket sessionTicket
	if err := observeDiscussion(t.TempDir(), &st, &ticket, discussion{Digest: "new", Latest: time.Unix(105, 0)}); err != nil || !ticket.discussionChanged(st) || st.Discussion != "" {
		t.Fatal(err, ticket, st)
	}
	st.subscribe(0, 42)
	if !st.DiscussionSince.Equal(st.Started) {
		t.Fatal(st)
	}
}
