package supervisor

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// The in-memory writer deliberately accepts replacement delivery payloads.
// Reject them here to reproduce the store's immutable fan-out rule offline.
func batchFixtureWriter() *reconciliationFixtureWriter {
	w := newReconciliationFixtureWriter()
	w.fault = func(delta reconstore.Delta) error {
		for _, fanout := range delta.Fanout {
			if prior, exists := w.state.Records[fanout.Delivery.Key()]; exists && !reflect.DeepEqual(prior.Value, fanout.Delivery) {
				return reconstore.ErrConflict
			}
		}
		return nil
	}
	return w
}

func TestBatchUnitSlackAudienceReplay(t *testing.T) {
	for _, via := range []string{"history", "socket"} {
		t.Run(via, func(t *testing.T) {
			batchAudienceReplay(t, batchFixtureWriter(), func(w reconstore.Writer) reconstore.Writer { return w }, via)
		})
	}
}

func TestBatchUnitSlackConcurrentFirstCapture(t *testing.T) {
	ctx := t.Context()
	w := batchFixtureWriter()
	owner := &reconciliationOwner{writer: w, installation: "fixture", epoch: 1}
	p := Policy{Handle: "alpha", Bot: "U2", Workspace: "T1", Channel: "C1"}
	q := p
	q.Handle, q.Bot = "beta", "U3"
	e := &engine{Journal: &Journal{reconciliation: owner}}
	shared := message{Ts: "12.1", User: "U1", Text: "<@U2> <@U3> shared"}
	first, firstRecipient, err := e.slackFanout(service{Policy: p}, shared)
	if err != nil {
		t.Fatal(err)
	}
	second, lateRecipient, err := e.slackFanout(service{Policy: q}, shared)
	if err != nil {
		t.Fatal(err)
	}
	independent, otherRecipient, err := e.slackFanout(service{Policy: q}, message{Ts: "13.1", User: "U1", Text: "<@U3> independent"})
	if err != nil {
		t.Fatal(err)
	}
	initialFault := w.fault
	w.fault = func(delta reconstore.Delta) error {
		w.fault = initialFault
		if _, err := w.ObserveAndFanout(ctx, reconstore.ChangeID{2}, 1, first); err != nil {
			t.Fatal("simulate sibling capture between snapshot and write", err)
		}
		return reconstore.ErrConflict
	}
	err = owner.writeSlackBatch(ctx, assignment.Digest{3}, reconstore.Expect{VersionSet: reconstore.VersionSet{Epoch: 1}},
		reconstore.Delta{Fanout: []reconstore.Fanout{second, independent}}, nil)
	if err != nil {
		t.Fatal("sibling capture blocked the independent delivery", err)
	}
	if w.state.Records[firstRecipient.Key()].Value != firstRecipient || w.state.Records[otherRecipient.Key()].Value != otherRecipient ||
		w.state.Records[lateRecipient.Key()].Value != nil {
		t.Fatal("lost the original or independent recipient, or widened the shared one")
	}
}

func batchAudienceReplay(t *testing.T, w reconstore.Writer, reopen func(reconstore.Writer) reconstore.Writer, via string) {
	t.Helper()
	ctx := t.Context()
	p := Policy{Handle: "alpha", Bot: "U2", Workspace: "T1", Channel: "C1"}
	beta, gamma := p, p
	beta.Handle, beta.Bot = "beta", "U3"
	gamma.Handle, gamma.Bot = "gamma", "U4"
	cfg := mentionConfig{Since: "10.0"}
	old := message{Ts: "12.1", User: "U1", Text: "<@U2> <@U3> <@U4> first"}
	newAlpha := message{Ts: "13.1", User: "U1", Text: "<@U2> second"}
	newShared := message{Ts: "14.1", User: "U1", Text: "<@U2> <@U4> third"}
	newGamma := message{Ts: "14.2", User: "U1", Text: "<@U4> disjoint"}
	conflicting := message{Ts: "15.1", User: "U1", Text: "<@U2> evidence conflict"}
	blocked := message{Ts: "16.1", User: "U1", Text: "<@U2> shares conflict page"}
	var page []message
	s := service{Policy: p, bot: "fixture", reader: "fixture", client: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		list := page
		if req.URL.Path == "/api/conversations.replies" {
			list = slices.DeleteFunc(slices.Clone(page), func(m message) bool { return m.Ts != req.URL.Query().Get("ts") })
		} else if req.URL.Path != "/api/conversations.history" {
			t.Fatal("unexpected Slack URL", req.URL.Path)
		}
		data, err := json.Marshal(map[string]any{"ok": true, "messages": list})
		return response(string(data)), err
	})}}
	runtime := func() *selectedRuntime {
		return &selectedRuntime{owner: &reconciliationOwner{writer: w, installation: "fixture", epoch: 1}}
	}
	f := &subscription{policy: p, audience: []Policy{p, beta}, wake: make(chan struct{}, 1)}
	rt := runtime()
	scan := func(revision string, inputs ...message) error {
		t.Helper()
		page = inputs
		e := rt.slackEngine(f)
		if via == "history" {
			return rt.slackHistory(ctx, e, s, cfg)
		}
		box := inbox{Revision: strings.Repeat(revision, 64)}
		for _, m := range inputs {
			box.Refs = append(box.Refs, struct{ Channel, Ts, Thread, User string }{p.Channel, m.Ts, m.Ts, m.User})
		}
		raw, err := json.Marshal(box)
		if err != nil {
			t.Fatal(err)
		}
		return rt.acceptSocket(ctx, e, s, cfg, raw)
	}
	delivery := func(m message) reconstore.Delivery {
		event := slackReviewEvent(rt.owner.member(p.Handle), slackSource(p, m))
		return reconstore.Delivery{Delivery: reconstore.DeliveryKey{Source: event.Recipient.Source, Revision: event.Revision}}
	}
	snapshot := func() reconstore.State {
		t.Helper()
		state, _, err := w.Snapshot(ctx, reconstore.Scope{All: true})
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	cursor := func(state reconstore.State) reconstore.ScanCursor {
		t.Helper()
		scope := rt.socketScope(s, cfg)
		if via == "history" {
			scope.Endpoint, scope.Filters = "channel-history", key(cfg.Since, cfg.Senders)
		}
		row, ok := state.Records[scope.Key()].Value.(reconstore.ScanCursor)
		if !ok {
			t.Fatal("missing scan cursor")
		}
		return row
	}
	present := func(state reconstore.State, m message, members ...Policy) {
		t.Helper()
		d, ok := state.Records[delivery(m).Key()].Value.(reconstore.Delivery)
		if !ok || len(d.Recipients) != len(members) {
			t.Fatalf("delivery %s recipients: %v", m.Ts, d.Recipients)
		}
		for _, member := range members {
			r := reconstore.Recipient{Delivery: d.Delivery, Member: rt.owner.member(member.Handle)}
			if _, ok := state.Records[r.Key()].Value.(reconstore.Recipient); !ok {
				t.Fatalf("delivery %s missing recipient %s", m.Ts, member.Handle)
			}
		}
	}
	absent := func(state reconstore.State, m message, member Policy) {
		t.Helper()
		r := reconstore.Recipient{Delivery: delivery(m).Delivery, Member: rt.owner.member(member.Handle)}
		if _, ok := state.Records[r.Key()]; ok {
			t.Fatalf("delivery %s unexpectedly added %s", m.Ts, member.Handle)
		}
	}

	if err := scan("a", old); err != nil {
		t.Fatal("capture original fan-out", err)
	}
	present(snapshot(), old, p, beta)
	rec := reconstore.Recipient{Delivery: delivery(old).Delivery, Member: rt.owner.member(beta.Handle)}
	if err := rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "fixture-policy-denied"); err != nil {
		t.Fatal(err)
	}
	initial := snapshot()
	covered := cursor(initial).Covered
	w = reopen(w)
	rt, f.audience = runtime(), []Policy{p}
	if err := scan("b", newAlpha, old); err != nil {
		t.Fatal("removal stalled a newer message in the same scan", err)
	}
	after := snapshot()
	present(after, newAlpha, p)
	present(after, old, p, beta)
	absent(after, newAlpha, beta)
	if cursor(after).Covered <= covered || !reflect.DeepEqual(after.Records[delivery(old).Key()], initial.Records[delivery(old).Key()]) ||
		after.Records[rec.Key()] != initial.Records[rec.Key()] {
		t.Fatal("first delivery, exact rejection or later scan coverage changed")
	}

	f.audience = []Policy{p, gamma}
	if err := scan("c", newShared, newAlpha, old); err != nil {
		t.Fatal("new member stalled a later shared message", err)
	}
	after = snapshot()
	present(after, newShared, p, gamma)
	absent(after, old, gamma)
	s.Policy, f.policy = gamma, gamma
	if err := scan("d", newGamma, newShared, old); err != nil {
		t.Fatal("new member's overlapping scan stalled independent delivery", err)
	}
	after = snapshot()
	present(after, newGamma, gamma)
	absent(after, old, gamma)
	absent(after, newGamma, p)
	if _, err := rt.slackEngine(f).captureSlack(ctx, s, old); !errors.Is(err, errSlackAudience) {
		t.Fatal("direct capture enrolled a member into an old delivery", err)
	}

	s.Policy, f.policy = p, p

	fanout, _, err := rt.slackEngine(f).slackFanout(s, conflicting)
	if err != nil {
		t.Fatal(err)
	}
	fanout.Delivery.Proof = assignment.Digest{1}
	if _, err := w.ObserveAndFanout(ctx, reconstore.ChangeID{2}, 1, fanout); err != nil {
		t.Fatal(err)
	}
	before := cursor(snapshot()).Covered
	if err := scan("e", blocked, conflicting); !errors.Is(err, reconstore.ErrConflict) {
		t.Fatal("conflicting evidence accepted", err)
	}
	after = snapshot()
	absent(after, blocked, p)
	if cursor(after).Covered != before {
		t.Fatal("committed scan coverage despite a payload conflict")
	}
}

func TestBatchUnitRecipientTerminalProjection(t *testing.T) {
	batchTerminalProjection(t, batchFixtureWriter())
}

func batchTerminalProjection(t *testing.T, w reconstore.Writer) {
	t.Helper()
	for i, scenario := range []struct {
		name, reason                string
		retire, starting, retryable bool
		want                        assignment.EventState
	}{
		{name: "retirement-before-start", reason: "retired", retire: true, want: assignment.EventRejected},
		{name: "permanent-release-refusal", reason: "release-proof-invalid", want: assignment.EventRejected},
		{name: "retryable-refusal", reason: "preparation-unavailable", retryable: true, want: assignment.EventQueued},
		{name: "retirement-after-start-winner", retire: true, starting: true, want: assignment.EventDelivered},
		{name: "retirement-keeps-delivery", retire: true, want: assignment.EventDelivered},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			owner := &reconciliationOwner{writer: w, installation: "fixture", epoch: 1}
			p := Policy{Handle: scenario.name, Bot: "U2", Workspace: "T1", Channel: "C1"}
			source := message{Ts: "12." + strconv.Itoa(i+1), User: "U1", Text: "<@U2> please review"}
			k := assignment.AssignmentKey{Member: owner.member(p.Handle), Role: assignment.Reviewer, Phase: assignment.Implementation,
				Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: assignment.RepoKey{Host: "github.com", ID: 10}}}
			other := p
			other.Handle, other.Bot = "sibling", "U3"
			source.Text += " <@U3>"
			x := &engine{Journal: &Journal{reconciliation: owner, feed: &subscription{audience: []Policy{p, other}}}}
			rec, err := x.captureSlack(ctx, service{Policy: p}, source)
			if err != nil {
				t.Fatal(err)
			}
			sibling := rec
			sibling.Member = owner.member(other.Handle)
			editedSource := source
			editedSource.EditTS = "15.1"
			edited, err := x.captureSlack(ctx, service{Policy: p}, editedSource)
			if err != nil {
				t.Fatal(err)
			}
			ref := slackReviewEvent(k.Member, slackSource(p, source))
			rev := assignment.Revision{Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}
			proof := assignment.Digest{1}
			change := func(input assignment.Input) {
				t.Helper()
				if err := owner.update(ctx, executionScope(k), input, reconstore.ReadToken{}); err != nil {
					t.Fatal(err)
				}
			}
			snapshot := func() reconstore.State {
				t.Helper()
				scope := executionScope(k)
				scope.Records = append(scope.Records, sibling.Key())
				state, _, err := owner.writer.Snapshot(ctx, scope)
				if err != nil {
					t.Fatal(err)
				}
				return state
			}
			change(assignment.Request{Sequence: 1, RevisionOrder: 1, Authority: assignment.Authority{
				State: assignment.Allow, Assignment: k, Event: ref, Revision: rev,
				Grant: assignment.GrantRevision{1}, Proof: proof, Freshness: ref.Recipient.Source.Slack}})
			if err := owner.slackDisposition(ctx, rec, assignment.EventQueued, "review-admitted"); err != nil {
				t.Fatal(err)
			}
			row := snapshot().Assignments[k]
			r := assignment.Reservation{Assignment: k, Generation: row.Generation, Version: row.Version, Nonce: proof,
				Revision: rev, Grant: row.Grant, Source: ref, Events: []assignment.EventRef{ref}, Attempt: 1,
				Sandbox: "sandbox", Boot: "boot", Checkout: "/fixture", Lease: proof}
			change(assignment.Reserve{Reservation: r})
			deliver := func() {
				t.Helper()
				change(assignment.AttemptUpdate{Assignment: k, ID: r.LaunchID(), Status: assignment.AttemptRunning, Proof: proof, Native: "session"})
			}
			if scenario.starting || scenario.want == assignment.EventDelivered {
				change(assignment.Launch{Reservation: r, Version: snapshot().Assignments[k].Version, Proof: proof})
				if !scenario.starting {
					deliver()
				}
			}
			before := snapshot()
			if scenario.retire {
				fact := assignment.Observation{Scope: k.Fence(), Key: assignment.ObservationKey{Stream: scenario.name, Sequence: 1},
					OrderDomain: scenario.name, Order: 1, Status: assignment.Removed, Proof: proof}
				if err := owner.applyRetirement(ctx, fact); err != nil {
					t.Fatal(err)
				}
				once := snapshot()
				if err := owner.applyRetirement(ctx, fact); err != nil {
					t.Fatal("duplicate retirement", err)
				}
				if !reflect.DeepEqual(once, snapshot()) {
					t.Fatal("duplicate retirement changed state")
				}
				if scenario.starting {
					if got := once.Records[rec.Key()].Value.(reconstore.Recipient); got.State != assignment.EventQueued {
						t.Fatalf("retirement discarded an exact unresolved start: %s", got.State)
					}
					deliver()
				}
			} else if err := owner.launchUpdate(ctx, r, assignment.AttemptRejected, scenario.reason, "", "", "", false); err != nil {
				t.Fatal(err)
			}
			state := snapshot()
			got := state.Records[rec.Key()].Value.(reconstore.Recipient)
			if got.State != scenario.want || scenario.want == assignment.EventRejected && (got.Reason != scenario.reason || got.Proof == (assignment.Digest{})) {
				t.Fatalf("exact recipient state=%s reason=%q, want %s reason=%q", got.State, got.Reason, scenario.want, scenario.reason)
			}
			if !scenario.retire && scenario.want == assignment.EventRejected {
				settleRejection(t, state, k, ref, scenario.reason, true)
			}
			if scenario.retryable {
				ack := reconstore.WorkAck{Stream: assignmentSubscription(state.Assignments[k]).Stream, Event: ref}
				if got := state.Records[ack.Key()]; got.Value != nil {
					t.Fatalf("retryable refusal has an acknowledgment: %+v", got)
				}
			}
			if state.Records[sibling.Key()] != before.Records[sibling.Key()] {
				t.Fatal("another recipient changed")
			}
			if state.Records[edited.Key()] != before.Records[edited.Key()] {
				t.Fatal("another revision of the same Slack message changed")
			}
			if scenario.want == assignment.EventDelivered && got.Proof != proof {
				t.Fatal("lost the exact positive delivery proof")
			}
			var status, priorStatus selectedReport
			status.add(state)
			priorStatus.add(before)
			for _, a := range status.Associations {
				if a.Delivery == key(rec.Key().ID) && (a.State != string(got.State) || a.Reason != got.Reason) {
					t.Fatalf("operator association differs: %+v", a)
				}
			}
			if scenario.want == assignment.EventRejected && (status.Rejected != priorStatus.Rejected+1 || status.Queued != priorStatus.Queued-1) {
				t.Fatalf("operator counts rejected=%d queued=%d", status.Rejected, status.Queued)
			}
			if scenario.want != assignment.EventQueued {
				state.Records[rec.Key()] = before.Records[rec.Key()]
				var retained selectedReport
				retained.add(state)
				if !reflect.DeepEqual(retained, status) {
					t.Fatal("status of an older recipient differs from its exact terminal event")
				}
			}
		})
	}
}

func TestBatchDolt(t *testing.T) {
	for _, name := range []string{"history", "socket", "projection"} {
		t.Run(name, func(t *testing.T) {
			dsn := e2eDatabase(t)
			meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1, Manifest: assignment.Digest{1}}
			store, err := reconstore.Initialize(t.Context(), dsn, meta)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			if name == "projection" {
				batchTerminalProjection(t, store)
				return
			}
			batchAudienceReplay(t, store, func(w reconstore.Writer) reconstore.Writer {
				if err := w.(*reconstore.Store).Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := reconstore.Open(t.Context(), dsn, meta)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = reopened.Close() })
				return reopened
			}, name)
		})
	}
}
