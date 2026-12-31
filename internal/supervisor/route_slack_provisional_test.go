package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestProvisionalReclassifiesExactIssuePin(t *testing.T) {
	for _, via := range []string{"history", "socket"} {
		for _, kind := range []string{"root", "reply"} {
			for _, scope := range []string{"team", "local", "legacy"} {
				t.Run(via+"/"+kind+"/"+scope, func(t *testing.T) {
					testProvisionalIssuePin(t, via, kind, scope)
				})
			}
		}
	}
}

func testProvisionalIssuePin(t *testing.T, via, kind, scope string) {
	t.Helper()
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	x.native.EventsSince = "100.1"
	x.write("review-sessions.json", x.native)
	nativeRoleCheckoutFixture(t, x.f.dir)
	routeRuntimeMarker(t, x, "OLYMPUS WAITING")

	input := message{Ts: "102.2", User: "U1", Text: "<@U2> Please continue what we discussed.", ReplyCountKnown: true}
	root := input
	replies := []message{root}
	if kind == "reply" {
		root = message{Ts: "101.1", User: "U1", Text: "Planning context", ReplyCountKnown: true, Replies: 1, LatestReply: input.Ts}
		input.Thread = root.Ts
		replies = []message{root, input}
	}
	unrelated := message{Ts: "103.1", User: input.User, Text: "<@U2> Good morning.", ReplyCountKnown: true}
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
		if anchor == root.Ts {
			return replies
		}
		if anchor == unrelated.Ts {
			return []message{unrelated}
		}
		return nil
	})

	grant := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: "implementation",
		Workdir: "/work", TeamDir: "/team", Head: base, Sender: input.User, Request: input.Ts, Issue: 7, Scope: scope}
	transport := x.svc.client.Transport
	installDuringRelease, issueAvailable := false, false
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/conversations.info":
			if installDuringRelease {
				installDuringRelease = false
				if scope == "legacy" {
					x.write("author-handoff.json", implementationGrant{Repo: grant.Repo, Author: grant.Member, Sender: grant.Sender,
						Request: grant.Request, Issue: grant.Issue, Branch: "main"})
				} else {
					x.write("session.json", grant)
				}
			}
		case "/repos/sample/service/issues/7":
			if !issueAvailable {
				return nil, unavailable
			}
			return response(`{"number":7,"state":"open","labels":[{"name":"owner:reader"}]}`), nil
		case "/repos/sample/service/git/ref/heads/main":
			return response(fmt.Sprintf(`{"object":{"sha":%q}}`, base)), nil
		case "/repos/sample/service/pulls":
			return response(`[]`), nil
		}
		return transport.RoundTrip(req)
	})
	ingest := func(revision string, m message) {
		t.Helper()
		if via != "socket" {
			return
		}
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
	ingest("a", input)
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	member := rt.owner.member(x.Policy.Handle)
	ref := slackReviewEvent(member, slackSource(x.Policy, input))
	key := assignmentRecipient(ref).Key()
	recipient := func() reconstore.Recipient { return writer.state.Records[key].Value.(reconstore.Recipient) }
	if got := recipient(); got.State != assignment.EventPending || got.Reason != nativeThreadRoute {
		t.Fatalf("initial recipient is not provisionally native: %+v", got)
	}

	// Change the private grant after thread release checks and before the final
	// gate. An outage must keep the new issue route held across a reopen.
	installDuringRelease = true
	err := rt.executeMember(ctx, x.f)
	followupStarts(t, x, 0)
	if installDuringRelease || !errors.Is(err, assignment.ErrHeld) {
		t.Fatalf("the grant was not observed by the launch guard: installed=%t err=%v", !installDuringRelease, err)
	}
	rt = reopen()
	err = rt.slackPass(ctx, x.f)
	want := "role-source-unverified"
	if scope == "legacy" {
		want = "author-handoff-executor-unavailable"
	}
	if got := recipient(); got.State != assignment.EventPending || got.Reason != want ||
		(scope == "legacy" && err != nil || scope != "legacy" && !errors.Is(err, unavailable)) {
		t.Fatalf("exact recipient was not reclassified and held: %+v, %v", got, err)
	}
	_ = rt.executeMember(ctx, x.f)
	followupStarts(t, x, 0)

	issueAvailable = true
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if scope == "legacy" {
		if got := recipient(); got.State != assignment.EventPending || got.Reason != want || len(writer.state.Assignments) != 0 {
			t.Fatalf("legacy handoff lost its hold: %+v", got)
		}
	} else {
		row := followupRow(t, writer)
		if got := recipient(); got.State != assignment.EventQueued || row.Authority != ref || row.Key.Target.Number != 7 {
			t.Fatalf("issue work not admitted for the exact recipient: %+v, %+v", got, row)
		}
	}
	for range 2 {
		err := rt.executeMember(ctx, x.f)
		if scope == "team" && err != nil {
			t.Fatal(err)
		}
	}
	starts := 0
	if scope == "team" {
		starts = 1
		log := followupStarts(t, x, starts)
		if got := recipient(); got.State != assignment.EventDelivered || !strings.Contains(log, "--workdir /work --") ||
			!strings.Contains(log, "Role author.") || !strings.Contains(log, "exact Slack request "+input.Ts) {
			t.Fatalf("expected exact delivery from the issue turn, recipient=%+v starts=%q", got, log)
		}
	}
	followupStarts(t, x, starts)
	showUnrelated = true
	ingest("b", unrelated)
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	_ = rt.executeMember(ctx, x.f)
	if log := followupStarts(t, x, starts+1); !strings.Contains(log, "exact Slack request "+unrelated.Ts) {
		t.Fatalf("unrelated Slack message did not run: %s", log)
	}
}

type provisionalSlackDriver struct {
	runtimeRolesSlackDriver
	beforeAttest func()
}

func (d *provisionalSlackDriver) Attest(ctx context.Context, thread assignment.ThreadKey, source assignment.EventRef) (selectedSlackProfile, error) {
	d.beforeAttest()
	return d.runtimeRolesSlackDriver.Attest(ctx, thread, source)
}

func TestProvisionalBoundedGateChecksCurrentExactPin(t *testing.T) {
	for _, test := range []struct {
		name, sender, ts string
		held             bool
	}{
		{name: "exact", sender: "U1", ts: "102.2", held: true},
		{name: "other sender", sender: "U5", ts: "102.2"},
		{name: "other request", sender: "U1", ts: "102.3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rt, x := runtimeFixture(t, newReconciliationFixtureWriter(), "active")
			x.native.EventsSince = "200.1"
			x.write("review-sessions.json", x.native)
			m := message{Ts: "102.2", User: "U1", Text: "<@U2> Good morning.", ReplyCountKnown: true}
			routeSlackFixture(t, x, func() []message { return []message{m} }, func(string) []message { return []message{m} })
			ctx := t.Context()
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			ref := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, m)
			state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{ref.Key()}})
			if err != nil {
				t.Fatal(err)
			}
			rec := state.Records[ref.Key()].Value.(reconstore.Recipient)
			if rec.Reason != "slack-only" {
				t.Fatalf("initial recipient is not provisionally bounded: %+v", rec)
			}
			driver := &provisionalSlackDriver{beforeAttest: func() {
				x.write("session.json", SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: "implementation",
					Workdir: "/work", TeamDir: "/team", Head: base, Sender: test.sender, Request: test.ts, Issue: 7, Scope: "local"})
			}}
			rt.slackOnly = driver
			started, err := rt.executeSlackRecipient(ctx, x.f, rec)
			if test.held {
				if started || !errors.Is(err, assignment.ErrHeld) || driver.starts != 0 {
					t.Fatalf("exact pin installed during attest started generic work: started=%t err=%v calls=%d", started, err, driver.starts)
				}
			} else if !started || err != nil || driver.starts != 1 {
				t.Fatalf("unrelated pin blocked generic work: started=%t err=%v calls=%d", started, err, driver.starts)
			}
		})
	}
}

func TestProvisionalEarlierPinnedRequestBlocksReply(t *testing.T) {
	writer := newReconciliationFixtureWriter()
	rt, x := runtimeFixture(t, writer, "active")
	root := message{Ts: "102.2", User: "U1", Text: "<@U2> Please continue what we discussed.", ReplyCountKnown: true, Replies: 1, LatestReply: "103.1"}
	reply := message{Ts: root.LatestReply, Thread: root.Ts, User: root.User, Text: "<@U2> Adding more context."}
	routeSlackFixture(t, x, func() []message { return []message{root} }, func(string) []message { return []message{root, reply} })
	ctx := t.Context()
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	for _, m := range []message{root, reply} {
		key := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, m).Key()
		if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != assignment.EventPending || got.Reason != nativeThreadRoute {
			t.Fatalf("initial recipient is not provisionally native: %+v", got)
		}
	}
	x.write("session.json", SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: "implementation",
		Workdir: "/work", TeamDir: "/team", Head: base, Sender: root.User, Request: root.Ts, Issue: 7, Scope: "team"})
	key := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, reply).Key()
	rec := writer.state.Records[key].Value.(reconstore.Recipient)
	if started, err := rt.executeSlackRecipient(ctx, x.f, rec); started || !errors.Is(err, assignment.ErrHeld) {
		t.Fatalf("reply escaped the earlier exact work pin before reclassification: started=%t err=%v", started, err)
	}
	followupStarts(t, x, 0)
}
