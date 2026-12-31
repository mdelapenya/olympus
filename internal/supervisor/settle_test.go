package supervisor

import (
	"errors"
	"reflect"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type settleFixture struct {
	t     *testing.T
	dsn   string
	meta  reconstore.Metadata
	store *reconstore.Store
	owner *reconciliationOwner
	dirs  map[assignment.MemberKey]string
}

func newSettleFixture(t *testing.T) *settleFixture {
	t.Helper()
	dsn, meta, store := e2eStore(t)
	x := &settleFixture{t: t, dsn: dsn, meta: meta, store: store, dirs: map[assignment.MemberKey]string{}}
	x.owner = &reconciliationOwner{writer: store, installation: meta.Installation, epoch: meta.Epoch,
		memberDirectory: func(key assignment.MemberKey) string { return x.dirs[key] }}
	return x
}

func (x *settleFixture) reopen() {
	x.t.Helper()
	if err := x.store.Close(); err != nil {
		x.t.Fatal(err)
	}
	store, err := reconstore.Open(x.t.Context(), x.dsn, x.meta)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = store.Close() })
	x.store, x.owner.writer = store, store
}

func (x *settleFixture) key(member string, role assignment.Role, phase assignment.Phase, kind assignment.SubjectKind, number uint64) assignment.AssignmentKey {
	m := x.owner.member(member)
	if x.dirs[m] == "" {
		x.dirs[m] = x.t.TempDir()
	}
	target := assignment.Subject{Kind: kind, Number: number, Repo: assignment.RepoKey{Host: "github.com", ID: 10}}
	return assignment.AssignmentKey{Member: m, Role: role, Phase: phase, Target: target}
}

func (x *settleFixture) state(scope reconstore.Scope) reconstore.State {
	x.t.Helper()
	state, _, err := x.store.Snapshot(x.t.Context(), scope)
	if err != nil {
		x.t.Fatal(err)
	}
	return state
}

func (x *settleFixture) update(k assignment.AssignmentKey, in assignment.Input) {
	x.t.Helper()
	if err := x.owner.update(x.t.Context(), executionScope(k), in, reconstore.ReadToken{}); err != nil {
		x.t.Fatalf("%T: %v", in, err)
	}
}

func (x *settleFixture) capture(k assignment.AssignmentKey, input message, other Policy) (assignment.EventRef, reconstore.Recipient) {
	x.t.Helper()
	p := Policy{Handle: k.Member.Member, Bot: "U2", Workspace: "T1", Channel: "C1"}
	engine := &engine{Journal: &Journal{reconciliation: x.owner, feed: &subscription{audience: []Policy{p, other}}}}
	rec, err := engine.captureSlack(x.t.Context(), service{Policy: p}, input)
	if err != nil {
		x.t.Fatal(err)
	}
	return slackReviewEvent(k.Member, slackSource(p, input)), rec
}

func (x *settleFixture) captureForge(ref assignment.EventRef, reason string) reconstore.Recipient {
	x.t.Helper()
	rec := assignmentRecipient(ref)
	rec.State, rec.Reason = assignment.EventQueued, reason
	batch := reconstore.Fanout{Delivery: reconstore.Delivery{Delivery: rec.Delivery,
		Recipients: []assignment.MemberKey{rec.Member}, Proof: ref.Revision}, Recipients: []reconstore.Recipient{rec}}
	if _, err := x.store.ObserveAndFanout(x.t.Context(), reconstore.ChangeID(ref.ID()), x.meta.Epoch, batch); err != nil {
		x.t.Fatal(err)
	}
	return rec
}

func (x *settleFixture) queue(k assignment.AssignmentKey, req assignment.Request, rec reconstore.Recipient) {
	x.t.Helper()
	x.update(k, req)
	if err := x.owner.slackDisposition(x.t.Context(), rec, assignment.EventQueued, "constituent-admitted"); err != nil {
		x.t.Fatal(err)
	}
}

func settleRequest(k assignment.AssignmentKey, ref assignment.EventRef, revision assignment.Revision, sequence uint64) assignment.Request {
	return assignment.Request{Sequence: sequence, RevisionOrder: sequence, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: k, Event: ref, Revision: revision, Proof: ref.Revision,
		Grant: assignment.GrantRevision{1}, Freshness: ref.Recipient.Source.Slack}}
}

func (x *settleFixture) reserve(k assignment.AssignmentKey, ref assignment.EventRef) assignment.Reservation {
	x.t.Helper()
	res, err := x.owner.reserveSelected(x.t.Context(), k, ref, "sandbox", "boot", "/fixture", assignment.Digest{1})
	if err != nil {
		x.t.Fatal(err)
	}
	return res
}

func (x *settleFixture) launch(a assignment.Reservation) error {
	ctx := x.t.Context()
	state, versions, err := x.store.Snapshot(ctx, executionScope(a.Assignment))
	if err != nil {
		return err
	}
	delta, err := assignment.Reduce(state.State, assignment.Launch{Reservation: a, Version: state.Assignments[a.Assignment].Version,
		FenceVersion: state.Fences[a.Assignment.Fence()].Version, Proof: assignment.Digest{9}})
	if err != nil {
		return err
	}
	id := a.LaunchID()
	return x.owner.write(ctx, reconciliationDigest("settle-launch", string(id[:])), reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta})
}

func (x *settleFixture) outcome(a assignment.Reservation, status assignment.AttemptState, roleProgress bool) {
	x.t.Helper()
	var native, process, reason string
	var turn assignment.TurnState
	switch status {
	case assignment.AttemptLocalStarted:
		process = "custom-fixture-pid"
	case assignment.AttemptRunning:
		native = nativeID
	case assignment.AttemptAmbiguous:
		reason = "fixture-native-result-unavailable"
	case assignment.AttemptFinished:
		native, turn = nativeID, assignment.TurnFinished
	}
	if err := x.owner.launchUpdate(x.t.Context(), a, status, reason, process, native, turn, roleProgress); err != nil {
		x.t.Fatal(err)
	}
}

func settleRecipientState(t *testing.T, state reconstore.State, rec reconstore.Recipient, want assignment.EventState) reconstore.Row {
	t.Helper()
	row := state.Records[rec.Key()]
	got, ok := row.Value.(reconstore.Recipient)
	if !ok || got.State != want || (want == assignment.EventDelivered || want == assignment.EventRejected) && got.Proof == (assignment.Digest{}) {
		t.Fatalf("recipient state=%+v, want %s and exact proof for terminal state", row, want)
	}
	return row
}

func settleRejection(t *testing.T, state reconstore.State, k assignment.AssignmentKey, ref assignment.EventRef, reason string, wantRecipient bool) reconstore.Row {
	t.Helper()
	row := state.Assignments[k]
	event := row.Events[ref]
	if event.State != assignment.EventRejected || event.Reason != reason || event.Receipt == (assignment.Digest{}) {
		t.Fatalf("rejected event = %+v, want reason %q and exact proof", event, reason)
	}
	ack := reconstore.WorkAck{Stream: assignmentSubscription(row).Stream, Event: ref, Sequence: event.Sequence,
		State: assignment.EventRejected, Reason: reason, Proof: event.Receipt}
	if got := state.Records[ack.Key()]; got != (reconstore.Row{Value: ack, Version: 1}) {
		t.Fatalf("stored acknowledgment = %+v, want %+v", got, ack)
	}
	rec := assignmentRecipient(ref)
	if !wantRecipient {
		if got := state.Records[rec.Key()]; got.Value != nil {
			t.Fatalf("rejection created a recipient that was never captured: %+v", got)
		}
		return reconstore.Row{}
	}
	got := settleRecipientState(t, state, rec, ack.State)
	if recipient := got.Value.(reconstore.Recipient); recipient.Reason != ack.Reason || recipient.Proof != ack.Proof {
		t.Fatalf("recipient disposition = %+v, want reason and proof from %+v", recipient, ack)
	}
	return got
}

func TestSettleReviewEditDolt(t *testing.T) {
	for _, order := range []string{"before-reserve", "after-reserve", "after-starting"} {
		t.Run(order, func(t *testing.T) {
			x := newSettleFixture(t)
			k := x.key("reviewer", assignment.Reviewer, assignment.Implementation, assignment.PR, 31)
			sibling := Policy{Handle: "sibling", Bot: "U3", Workspace: "T1", Channel: "C1"}
			scope := executionScope(k)
			scope.Members = append(scope.Members, x.owner.member(sibling.Handle))
			origin, originRec := x.capture(k, message{Ts: "10.1", User: "U1", Text: "<@U2> review"}, sibling)
			revision := assignment.Revision{Head: head, Base: base}
			x.queue(k, settleRequest(k, origin, revision, 1), originRec)
			originStart := x.reserve(k, origin)
			if err := x.launch(originStart); err != nil {
				t.Fatal(err)
			}
			x.outcome(originStart, assignment.AttemptFinished, false)
			reply := message{Ts: "11.1", Thread: "10.1", User: "U1", Text: "<@U2> <@U3> review this reply"}
			original, originalRec := x.capture(k, reply, sibling)
			x.queue(k, settleRequest(k, original, revision, 2), originalRec)
			other := originalRec
			other.Member = x.owner.member(sibling.Handle)
			before := x.state(scope)
			var attempt assignment.Reservation
			if order != "before-reserve" {
				attempt = x.reserve(k, original)
				if order == "after-starting" {
					if err := x.launch(attempt); err != nil {
						t.Fatal(err)
					}
				}
			}
			reply.EditTS, reply.Text = "12.1", "<@U2> <@U3> corrected reply"
			edited, editedRec := x.capture(k, reply, sibling)
			req := settleRequest(k, edited, revision, 3)
			x.update(k, req)
			x.reopen()
			state := x.state(scope)
			settleRecipientState(t, state, editedRec, assignment.EventPending)
			if state.Records[other.Key()] != before.Records[other.Key()] {
				t.Fatal("a different member's exact recipient changed")
			}
			if order == "after-starting" {
				settleRecipientState(t, state, originalRec, assignment.EventQueued)
				ack := reconstore.WorkAck{Stream: assignmentSubscription(state.Assignments[k]).Stream, Event: original}
				if got := state.Records[ack.Key()]; got.Value != nil {
					t.Fatalf("unresolved edit has an acknowledgment: %+v", got)
				}
				if got := state.Assignments[k].Events[edited].State; got != assignment.EventPending {
					t.Fatalf("replacement during unresolved launch is %s", got)
				}
				x.outcome(attempt, assignment.AttemptRunning, false)
				once := settleRecipientState(t, x.state(scope), originalRec, assignment.EventDelivered)
				x.outcome(attempt, assignment.AttemptFinished, true)
				x.update(k, req)
				settled := x.state(scope)
				settleRecipientState(t, settled, editedRec, assignment.EventRejected)
				row := settled.Assignments[k]
				if row.Turn != "" || row.Attempts[attempt.LaunchID()].Progress != (assignment.Digest{}) ||
					row.Events[edited].State == assignment.EventQueued || row.Events[edited].State == assignment.EventDelivered {
					t.Fatal("old edit advanced stale work or replacement became runnable")
				}
				if got := settleRecipientState(t, x.state(scope), originalRec, assignment.EventDelivered); got != once {
					t.Fatal("late finish changed the exact delivery receipt")
				}
				return
			}
			old := settleRejection(t, state, k, original, "source-revision-superseded", true)
			if order == "after-reserve" && !errors.Is(x.launch(attempt), assignment.ErrStale) {
				t.Fatal("superseded reservation remained launchable")
			}
			x.queue(k, req, editedRec)
			if after := settleRejection(t, x.state(scope), k, original, "source-revision-superseded", true); after != old {
				t.Fatal("replaying the edit changed the old recipient")
			}
			next := x.reserve(k, edited)
			if err := x.launch(next); err != nil {
				t.Fatal(err)
			}
			x.outcome(next, assignment.AttemptFinished, true)
			state = x.state(scope)
			settleRecipientState(t, state, editedRec, assignment.EventDelivered)
			if state.Assignments[k].Events[original].State == assignment.EventDelivered ||
				state.Records[other.Key()] != before.Records[other.Key()] {
				t.Fatal("replacement credited another source or member")
			}
		})
	}
}

func TestSettleRevisionDeliveryDolt(t *testing.T) {
	for _, scenario := range []struct {
		name              string
		stage             assignment.AttemptState
		forge, sourceHeld bool
	}{
		{name: "reserved", stage: assignment.AttemptReserved},
		{name: "local-started", stage: assignment.AttemptLocalStarted},
		{name: "running", stage: assignment.AttemptRunning},
		{name: "ambiguous", stage: assignment.AttemptAmbiguous},
		{name: "queued"},
		{name: "forge-queued", forge: true},
		{name: "forge-reserved", stage: assignment.AttemptReserved, forge: true},
		{name: "source-held", sourceHeld: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			x := newSettleFixture(t)
			k := x.key("reviewer", assignment.Reviewer, assignment.Implementation, assignment.PR, 31)
			before := assignment.Revision{Head: head, Base: base}
			after := assignment.Revision{Head: base, Base: base}
			follower := Policy{Handle: "sibling", Bot: "U3", Workspace: "T1", Channel: "C1"}
			origin, originRec := x.capture(k, message{Ts: "10.1", User: "U1", Text: "<@U2> review"}, follower)
			x.queue(k, settleRequest(k, origin, before, 1), originRec)
			source, rec, sequence := origin, originRec, uint64(1)
			forge := func(proof byte) assignment.EventRef {
				return assignment.EventRef{Recipient: assignment.RecipientKey{Member: k.Member,
					Source: assignment.SourceKey{Forge: assignment.ForgeKey{Repo: k.Target.Repo, Kind: assignment.ForgePR, ID: k.Target.Number}}},
					Revision: assignment.Digest{proof}}
			}
			if scenario.forge {
				first := x.reserve(k, origin)
				if err := x.launch(first); err != nil {
					t.Fatal(err)
				}
				x.outcome(first, assignment.AttemptFinished, true)
				source, sequence = forge(2), 2
				rec = x.captureForge(source, "verified-head")
				req := settleRequest(k, source, before, sequence)
				req.Authority.Freshness = origin.Recipient.Source.Slack
				x.update(k, req)
			}
			if scenario.sourceHeld {
				source, rec = x.capture(k, message{Ts: "11.1", Thread: "10.1", User: "U1", Text: "<@U2> follow-up"}, follower)
				sequence = 2
				x.queue(k, settleRequest(k, source, before, sequence), rec)
				hold := settleRequest(k, source, before, sequence)
				hold.Authority.State, hold.Authority.Reason = assignment.Hold, "source-awaiting-proof"
				x.update(k, hold)
			}
			var res assignment.Reservation
			stage := scenario.stage
			if stage != "" {
				res = x.reserve(k, source)
				if stage != assignment.AttemptReserved {
					if err := x.launch(res); err != nil {
						t.Fatal(err)
					}
					x.outcome(res, stage, false)
				}
			}
			scope := executionScope(k)
			old := x.state(scope)
			row := old.Assignments[k]
			update := assignment.RevisionUpdate{Assignment: k, Generation: row.Generation, Sequence: sequence + 1,
				Grant: row.Grant, Revision: after, Proof: assignment.Digest{3}}
			x.update(k, update)
			x.reopen()
			newSource, nextSequence := forge(4), sequence+2
			newRequest := settleRequest(k, newSource, after, nextSequence)
			newRequest.Authority.Freshness = origin.Recipient.Source.Slack
			x.update(k, newRequest)
			stream := assignmentSubscription(row).Stream
			cursor := (reconstore.ApplicationCursor{Stream: stream}).Key()
			oldAck := reconstore.WorkAck{Stream: stream, Event: source}
			switch stage {
			case "", assignment.AttemptReserved:
				once := x.state(scope)
				if scenario.sourceHeld {
					settleRecipientState(t, once, rec, assignment.EventQueued)
					if got := once.Records[oldAck.Key()]; got.Value != nil {
						t.Fatalf("source-held event has an acknowledgment: %+v", got)
					}
				} else {
					settleRejection(t, once, k, source, "revision-superseded", true)
					if got := once.Assignments[k].Events[source].Receipt; got != update.Proof {
						t.Fatalf("old revision rejection proof = %x, want %x", got, update.Proof)
					}
				}
				if stage == assignment.AttemptReserved && !errors.Is(x.launch(res), assignment.ErrStale) {
					t.Fatal("old checkout launched after revision")
				}
				x.update(k, update)
				if !reflect.DeepEqual(once, x.state(scope)) {
					t.Fatal("replayed revision changed settled evidence")
				}
			case assignment.AttemptAmbiguous:
				once := x.state(scope)
				settleRecipientState(t, once, rec, assignment.EventQueued)
				if got := once.Records[oldAck.Key()]; got.Value != nil {
					t.Fatalf("ambiguous launch has an acknowledgment: %+v", got)
				}
				if _, err := x.owner.reserveSelected(t.Context(), k, newSource, "sandbox", "boot", "/fixture", assignment.Digest{1}); !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("ambiguous launch permitted replacement: %v", err)
				}
				if !reflect.DeepEqual(once, x.state(scope)) {
					t.Fatal("ambiguous launch was changed during recovery")
				}
				return
			default:
				x.update(k, settleRequest(k, source, after, 1))
				if got := x.state(scope).Assignments[k].Events[source].Revision; got != before {
					t.Fatalf("exact replay changed authorized revision from %v to %v", before, got)
				}
				x.outcome(res, assignment.AttemptFinished, true)
				once := x.state(scope)
				settleRecipientState(t, once, rec, assignment.EventDelivered)
				event := once.Assignments[k].Events[source]
				stream := assignmentSubscription(once.Assignments[k]).Stream
				ack := reconstore.WorkAck{Stream: stream, Event: source}
				if got, ok := once.Records[ack.Key()].Value.(reconstore.WorkAck); !ok || got.Proof != event.Receipt {
					t.Fatal("historical exact acknowledgment did not survive")
				}
				if once.Assignments[k].Turn != "" || once.Assignments[k].Attempts[res.LaunchID()].Progress != (assignment.Digest{}) ||
					once.Records[cursor] != old.Records[cursor] {
					t.Fatal("superseded delivery advanced application progress")
				}
				x.outcome(res, assignment.AttemptFinished, true)
				if !reflect.DeepEqual(once, x.state(scope)) {
					t.Fatal("duplicate completion mutated settled state")
				}
			}
			next := x.reserve(k, newSource)
			if err := x.launch(next); err != nil {
				t.Fatal(err)
			}
			x.outcome(next, assignment.AttemptFinished, true)
			state := x.state(scope)
			if row := state.Assignments[k]; row.Turn != assignment.TurnFinished ||
				row.Events[newSource].State != assignment.EventDelivered || row.Attempts[next.LaunchID()].Progress == (assignment.Digest{}) {
				t.Fatal("current verified revision failed to progress")
			}
			progress := state.Records[cursor]
			if scenario.sourceHeld {
				if progress != old.Records[cursor] {
					t.Fatal("application coverage skipped a source-held event")
				}
			} else if c, ok := progress.Value.(reconstore.ApplicationCursor); !ok || c.Covered != nextSequence {
				t.Fatalf("verified delivery did not advance application coverage: %+v", progress)
			}
		})
	}
}
