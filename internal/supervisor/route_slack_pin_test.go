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

func reviewPinFixture(x *slackReviewFixture, m message, scope string) SessionGrant {
	g := x.native.grant(x.Policy, 31, x.rows[0].Head.SHA, m.User, m.Ts)
	g.Issue, g.Scope = 7, scope
	return g
}

func TestPinReviewerReservesOrdinarySlack(t *testing.T) {
	for _, via := range []string{"history", "socket"} {
		for _, kind := range []string{"root", "reply"} {
			for _, timing := range []string{"after-classification", "during-release"} {
				t.Run(via+"/"+kind+"/"+timing, func(t *testing.T) {
					testPinReviewerReservesOrdinarySlack(t, via, kind, timing)
				})
			}
		}
	}
}

func testPinReviewerReservesOrdinarySlack(t *testing.T, via, kind, timing string) {
	t.Helper()
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	routeRuntimeMarker(t, x, "OLYMPUS WAITING")
	input := message{Ts: slackReviewTS, User: "U1", Text: "<@U2> Please continue what we discussed.", ReplyCountKnown: true}
	unrelated := message{Ts: "104.1", User: input.User, Text: "<@U2> Good morning.", ReplyCountKnown: true}
	root := input
	replies := []message{root}
	if kind == "reply" {
		root = message{Ts: "101.1", User: input.User, Text: "Planning context", ReplyCountKnown: true, Replies: 1, LatestReply: input.Ts}
		input.Thread = root.Ts
		replies = []message{root, input}
	}
	showUnrelated := false
	routeSlackFixture(t, x, func() []message {
		if via == "socket" {
			return nil
		}
		if showUnrelated {
			return []message{root, unrelated}
		}
		return []message{root}
	}, func(anchor string) []message {
		switch anchor {
		case root.Ts:
			return replies
		case unrelated.Ts:
			return []message{unrelated}
		}
		return nil
	})
	ingest := func(revision string, m message) {
		t.Helper()
		if via == "socket" {
			box := inbox{Revision: strings.Repeat(revision, 64), Connected: true}
			box.Refs = append(box.Refs, struct{ Channel, Ts, Thread, User string }{x.Policy.Channel, m.Ts, rootOf(m), m.User})
			raw, err := json.Marshal(box)
			if err != nil {
				t.Fatal(err)
			}
			if err := rt.acceptSocket(ctx, rt.slackEngine(x.f), x.svc, x.f.config, raw); err != nil {
				t.Fatal(err)
			}
		}
		if err := rt.slackPass(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	member := rt.owner.member(x.Policy.Handle)
	key := routeRecipient(member, x.Policy, input).Key()
	recipient := func() reconstore.Recipient { return writer.state.Records[key].Value.(reconstore.Recipient) }
	ingest("a", input)
	if got := recipient(); got.State != assignment.EventPending || got.Reason != nativeThreadRoute {
		t.Fatalf("initial recipient is not provisionally native: %+v", got)
	}
	g := reviewPinFixture(x, input, "local")
	install := func() { x.write("session.json", g) }
	if timing == "after-classification" {
		install()
	} else {
		transport := x.svc.client.Transport
		x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/conversations.info" && install != nil {
				install()
				install = nil
			}
			return transport.RoundTrip(req)
		})
	}
	err := rt.executeMember(ctx, x.f)
	followupStarts(t, x, 0)
	if !errors.Is(err, assignment.ErrHeld) || timing == "during-release" && install != nil {
		t.Fatalf("generic release did not observe the reviewer pin: %v", err)
	}
	ingest("a", input)
	held := recipient()
	if held.State != assignment.EventPending || held.Reason != "review-pin-execution-profile-unavailable" || len(writer.state.Assignments) != 0 {
		t.Fatalf("reviewer pin did not reserve the exact recipient: %+v", held)
	}
	version := writer.state.Records[key].Version
	rt = reopen()
	ingest("a", input)
	if got := recipient(); got != held || writer.state.Records[key].Version != version {
		t.Fatalf("replayed input changed the held receipt: %+v", got)
	}
	_ = rt.executeMember(ctx, x.f)
	followupStarts(t, x, 0)

	showUnrelated = true
	ingest("b", unrelated)
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if log := followupStarts(t, x, 1); !strings.Contains(log, "exact Slack request "+unrelated.Ts) {
		t.Fatalf("unrelated Slack message did not run: %s", log)
	}
}

func TestPinReviewerTextScope(t *testing.T) {
	for _, test := range []struct {
		name, scope, reason string
		mismatch, late      bool
	}{
		{name: "local", scope: "local", reason: "review-pin-execution-profile-unavailable"},
		{name: "different target", scope: "local", reason: "review-pin-target-mismatch", mismatch: true},
		{name: "compatible team", scope: "team"},
		{name: "independent team"},
		{name: "local during team release", scope: "local", late: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			input := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
			g := reviewPinFixture(x, input, test.scope)
			if test.mismatch {
				g.PR++
			}
			if test.scope != "" && !test.late {
				x.write("session.json", g)
			}
			installed := false
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if test.late && !installed && req.URL.Path == "/repos/sample/service/pulls/31" {
					for _, row := range writer.state.Assignments {
						for _, attempt := range row.Attempts {
							if attempt.State == assignment.AttemptReserved {
								x.write("session.json", g)
								installed = true
							}
						}
					}
				}
				return transport.RoundTrip(req)
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			key := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, input).Key()
			if test.reason != "" {
				want := assignment.EventPending
				if test.mismatch {
					want = assignment.EventRejected
				}
				version := writer.state.Records[key].Version
				rt = reopen()
				if err := rt.slackPass(ctx, x.f); err != nil {
					t.Fatal(err)
				}
				if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != want || got.Reason != test.reason ||
					writer.state.Records[key].Version != version || len(writer.state.Assignments) != 0 {
					t.Fatalf("text substituted for the exact review pin: %+v", got)
				}
				_ = rt.executeMember(ctx, x.f)
				followupStarts(t, x, 0)
				return
			}
			if row := followupRow(t, writer); row.Key.Target.Number != 31 || row.Events[row.Authority].State != assignment.EventQueued {
				t.Fatalf("valid team review was not admitted: %+v", row)
			}
			err := rt.executeMember(ctx, x.f)
			if test.late {
				followupStarts(t, x, 0)
				if !installed || !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("team review ignored a current local pin: installed=%t error=%v", installed, err)
				}
				rt = reopen()
				_ = rt.executeMember(ctx, x.f)
				followupStarts(t, x, 0)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				followupStarts(t, x, 1)
				if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != assignment.EventDelivered {
					t.Fatalf("valid team review was not delivered: %+v", got)
				}
			}
		})
	}
}

func TestPinReviewerBoundedRelease(t *testing.T) {
	for _, sender := range []string{"U1", "U5"} {
		t.Run(sender, func(t *testing.T) {
			rt, x, writer, _ := followupFixture(t)
			x.native.EventsSince = "200.1"
			x.write("review-sessions.json", x.native)
			m := message{Ts: slackReviewTS, User: "U1", Text: "<@U2> Can we talk tomorrow?", ReplyCountKnown: true}
			routeSlackFixture(t, x, func() []message { return []message{m} }, func(string) []message { return []message{m} })
			ctx := t.Context()
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			key := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, m).Key()
			rec := writer.state.Records[key].Value.(reconstore.Recipient)
			if rec.Reason != "slack-only" {
				t.Fatalf("initial recipient is not provisionally bounded: %+v", rec)
			}
			driver := &provisionalSlackDriver{beforeAttest: func() {
				g := reviewPinFixture(x, m, "local")
				g.Sender = sender
				x.write("session.json", g)
			}}
			rt.slackOnly = driver
			started, err := rt.executeSlackRecipient(ctx, x.f, rec)
			if sender == m.User {
				if started || !errors.Is(err, assignment.ErrHeld) || driver.starts != 0 {
					t.Fatalf("exact reviewer pin escaped the bounded gate: started=%t err=%v calls=%d", started, err, driver.starts)
				}
			} else if !started || err != nil || driver.starts != 1 {
				t.Fatalf("unrelated reviewer pin blocked bounded Slack: started=%t err=%v calls=%d", started, err, driver.starts)
			}
		})
	}
}

func TestPinReviewerQueuedSlackFollowup(t *testing.T) {
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	routeRuntimeMarker(t, x, "OLYMPUS WAITING")
	root := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
	reply := message{Ts: "104.1", Thread: root.Ts, User: root.User, Text: "<@U2> Please continue the review."}
	visible := false
	routeSlackFixture(t, x, func() []message {
		m := root
		if visible {
			m.Replies, m.LatestReply = 1, reply.Ts
		}
		return []message{m}
	}, func(string) []message {
		if visible {
			return []message{root, reply}
		}
		return []message{root}
	})
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	followupStarts(t, x, 1)
	visible = true
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	row := followupRow(t, writer)
	ref := slackReviewEvent(row.Key.Member, slackSource(x.Policy, reply))
	if row.Events[ref].State != assignment.EventQueued {
		t.Fatalf("team follow-up was not queued: %+v", row.Events[ref])
	}
	x.write("session.json", reviewPinFixture(x, reply, "local"))
	for range 2 {
		if err := rt.executeMember(ctx, x.f); !errors.Is(err, assignment.ErrHeld) {
			t.Fatalf("queued team follow-up ignored its current local pin: %v", err)
		}
		followupStarts(t, x, 1)
		rt = reopen()
	}
	if err := os.Remove(filepath.Join(x.f.dir, "session.json")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := rt.executeMember(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	log := followupStarts(t, x, 2)
	if got := followupRow(t, writer).Events[ref]; got.State != assignment.EventDelivered ||
		strings.Count(log, "exact Slack follow-up "+reply.Ts) != 1 {
		t.Fatalf("eligible follow-up did not resume exactly once: %+v, %q", got, log)
	}
}
