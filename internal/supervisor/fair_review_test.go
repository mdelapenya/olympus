package supervisor

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type fairReviewCase struct {
	name, sibling         string
	siblingFirst, late    bool
	settlementUncertain   bool
	delegated, wrongActor bool
}

func TestFairReviewHeldContinuation(t *testing.T) {
	tests := []fairReviewCase{
		{name: "stable pin before later review", sibling: "review"},
		{name: "stable pin after earlier review", sibling: "review", siblingFirst: true},
		{name: "stable pin before ordinary Slack", sibling: "slack"},
		{name: "stable pin after ordinary Slack", sibling: "slack", siblingFirst: true},
		{name: "delegated origin differs from held author reply", sibling: "review", delegated: true},
		{name: "original actor cannot pin a different author's reply", sibling: "review", delegated: true, wrongActor: true},
		{name: "late pin before later review", sibling: "review", late: true},
		{name: "late pin before ordinary Slack", sibling: "slack", late: true},
		{name: "uncertain rejection keeps exclusion", sibling: "review", late: true, settlementUncertain: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testFairReviewHeldContinuation(t, test)
		})
	}
}

func testFairReviewHeldContinuation(t *testing.T, test fairReviewCase) {
	t.Helper()
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	routeRuntimeMarker(t, x, "OLYMPUS WAITING")
	root := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
	reply := message{Ts: "104.1", Thread: root.Ts, User: root.User, Text: "<@U2> Please continue the review."}
	sibling := message{Ts: "105.1", User: root.User, Text: "<@U2> Good morning.", ReplyCountKnown: true}
	if test.delegated {
		x.native.Operator = Candidate{Bot: "U8", Login: "coordinator[bot]"}
		x.write("review-sessions.json", x.native)
		x.write("mentions.json", mentionConfig{Since: "2.0", Senders: []string{"U8"}})
		x.rows[0].Body = "Reviewers: @reader\nOperator: @coordinator"
		root.User, root.Text = "U8", "<@U2> resume review #31"
	}
	if test.sibling == "review" {
		sibling.Text = "<@U2> Please review #32"
	}
	showReply, showSibling := false, false
	routeSlackFixture(t, x, func() []message {
		m := root
		if showReply {
			m.Replies, m.LatestReply = 1, reply.Ts
		}
		if showSibling {
			return []message{m, sibling}
		}
		return []message{m}
	}, func(anchor string) []message {
		switch {
		case anchor == sibling.Ts:
			return []message{sibling}
		case showReply:
			return []message{root, reply}
		default:
			return []message{root}
		}
	})

	member := rt.owner.member(x.Policy.Handle)
	target := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: rt.config.Repositories[x.Policy.Repo]}}
	other := target
	other.Target.Number = 32
	g := conflictIssueGrant(x, reply)
	installed := false
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/pulls/31":
			if test.late && !installed {
				for _, a := range writer.state.Assignments[target].Attempts {
					if a.State == assignment.AttemptReserved && a.Reservation.Events[0].Recipient.Source.Slack.MessageTS == reply.Ts {
						x.write("session.json", g)
						installed = true
						break
					}
				}
			}
		case "/repos/sample/service/pulls/32":
			pr := x.rows[0]
			pr.Number = 32
			raw, err := json.Marshal(pr)
			return response(string(raw)), err
		case "/repos/sample/service/issues/32/comments", "/repos/sample/service/pulls/32/comments", "/repos/sample/service/pulls/32/reviews":
			return response("[]"), nil
		}
		return transport.RoundTrip(req)
	})
	intake := func() {
		t.Helper()
		if err := rt.slackPass(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	intake()
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	followupStarts(t, x, 1)
	if test.siblingFirst {
		showSibling = true
		intake()
	}
	showReply = true
	intake()
	showSibling = true
	intake()

	replyRef := slackReviewEvent(member, slackSource(x.Policy, reply))
	siblingRef := slackReviewEvent(member, slackSource(x.Policy, sibling))
	replyKey := assignmentRecipient(replyRef).Key()
	siblingKey := assignmentRecipient(siblingRef).Key()
	queued := writer.state.Records[replyKey]
	prior := writer.state.Assignments[target]
	replyEvent := prior.Events[replyRef]
	if queued.Value.(reconstore.Recipient).State != assignment.EventQueued || replyEvent.State != assignment.EventQueued {
		t.Fatalf("fixture did not queue the exact reply: %+v", replyEvent)
	}
	if test.sibling == "review" {
		otherSequence := writer.state.Assignments[other].Events[siblingRef].Sequence
		if otherSequence == 0 || otherSequence == replyEvent.Sequence || (otherSequence < replyEvent.Sequence) != test.siblingFirst {
			t.Fatalf("unexpected store arrival order: reply=%d sibling=%d", replyEvent.Sequence, otherSequence)
		}
	}
	if !test.late {
		if test.wrongActor {
			g.Sender = root.User
		}
		x.write("session.json", g)
		installed = true
	}
	if test.wrongActor {
		for i, key := range []reconstore.RecordKey{replyKey, siblingKey} {
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, i+2)
			if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != assignment.EventDelivered {
				t.Fatalf("another actor's exact pin blocked eligible work: %+v", got)
			}
			rt = reopen()
		}
		return
	}

	if test.settlementUncertain {
		writer.fault = func(delta reconstore.Delta) error {
			for _, attempt := range delta.Assignments[target].Attempts {
				if attempt.State == assignment.AttemptRejected && attempt.Reason == "local-release-changed" {
					return reconstore.ErrUnknownCommit
				}
			}
			return nil
		}
		if err := rt.executeMember(ctx, x.f); !errors.Is(err, reconstore.ErrUnknownCommit) {
			t.Fatalf("expected unresolved settlement, got %v", err)
		}
		followupStarts(t, x, 1)
		if got := writer.state.Records[siblingKey].Value.(reconstore.Recipient); got.State == assignment.EventDelivered {
			t.Fatalf("uncertain settlement allowed independent work: %+v", got)
		}
		writer.fault = nil
		rt = reopen()
		if err := rt.executeMember(ctx, x.f); err != nil {
			t.Fatal(err)
		}
		followupStarts(t, x, 1)
	}

	for pass := range 3 {
		_ = rt.executeMember(ctx, x.f)
		if !installed || writer.state.Records[siblingKey].Value.(reconstore.Recipient).State != assignment.EventDelivered {
			t.Fatalf("independent recipient was not delivered on pass %d", pass)
		}
		followupStarts(t, x, 2)
		if got := writer.state.Records[replyKey]; got != queued {
			t.Fatalf("held recipient changed on pass %d: %+v", pass, got)
		}
		row := writer.state.Assignments[target]
		want := len(prior.Attempts)
		if test.late {
			want++
		}
		if len(row.Attempts) != want || row.Events[replyRef].State != assignment.EventQueued {
			t.Fatalf("held turn allocated reservations or changed disposition on pass %d: attempts=%d want=%d", pass, len(row.Attempts), want)
		}
		for id, attempt := range row.Attempts {
			if _, old := prior.Attempts[id]; old {
				continue
			}
			reason := "local-release-changed"
			if test.settlementUncertain {
				reason = "abandoned-before-launch"
			}
			if attempt.State != assignment.AttemptRejected || attempt.Reason != reason ||
				attempt.Evidence[assignment.AttemptRejected] == (assignment.Digest{}) ||
				attempt.Evidence[assignment.AttemptStarting] != (assignment.Digest{}) {
				t.Fatalf("no-start proof is invalid: %+v", attempt)
			}
		}
		rt = reopen()
		intake()
	}
	if err := os.Remove(filepath.Join(x.f.dir, "session.json")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := rt.executeMember(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	if log := followupStarts(t, x, 3); strings.Count(log, "exact Slack follow-up "+reply.Ts) != 1 {
		t.Fatalf("released follow-up did not run exactly once: %s", log)
	}
	if got := writer.state.Records[replyKey].Value.(reconstore.Recipient); got.State != assignment.EventDelivered {
		t.Fatalf("released follow-up did not settle: %+v", got)
	}
}

func TestFairReviewUncertainNativeStartKeepsExclusion(t *testing.T) {
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	origin := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
	unrelated := message{Ts: "105.1", User: origin.User, Text: "<@U2> Good morning.", ReplyCountKnown: true}
	routeSlackFixture(t, x, func() []message { return []message{origin, unrelated} }, func(anchor string) []message {
		if anchor == unrelated.Ts {
			return []message{unrelated}
		}
		return []message{origin}
	})
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	row := followupRow(t, writer)
	key := routeRecipient(row.Key.Member, x.Policy, unrelated).Key()
	before := writer.state.Records[key]
	writer.fault = func(delta reconstore.Delta) error {
		for _, attempt := range delta.Assignments[row.Key].Attempts {
			if attempt.State == assignment.AttemptLocalStarted {
				return reconstore.ErrUnknownCommit
			}
		}
		return nil
	}
	if err := rt.executeMember(ctx, x.f); !errors.Is(err, reconstore.ErrUnknownCommit) {
		t.Fatalf("expected unknown outcome of local start write, got %v", err)
	}
	followupStarts(t, x, 1)
	writer.fault = nil
	for range 2 {
		rt = reopen()
		if err := rt.executeMember(ctx, x.f); !errors.Is(err, interrupted) {
			t.Fatalf("unknown guest attempt did not retain the member slot: %v", err)
		}
		followupStarts(t, x, 1)
		if got := writer.state.Records[key]; got != before {
			t.Fatalf("uncertain review start changed unrelated work: %+v", got)
		}
		row = followupRow(t, writer)
		if len(row.Attempts) != 1 {
			t.Fatalf("uncertain review start was retried: %+v", row.Attempts)
		}
		for _, attempt := range row.Attempts {
			if attempt.State != assignment.AttemptAmbiguous || attempt.Evidence[assignment.AttemptStarting] == (assignment.Digest{}) {
				t.Fatalf("launch evidence did not survive recovery: %+v", attempt)
			}
		}
	}
}
