package supervisor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestReceiptUnstartedRevision(t *testing.T) {
	for _, origin := range []string{"slack", "forge"} {
		for _, stage := range []string{"queued", "reserved", "ambiguous", "source-held"} {
			t.Run(origin+"/"+stage, func(t *testing.T) {
				ctx := t.Context()
				writer := newReconciliationFixtureWriter()
				open := func() *reconciliationOwner {
					return &reconciliationOwner{writer: writer, installation: "fixture", epoch: 1}
				}
				owner := open()
				k := assignment.AssignmentKey{Member: owner.member("reviewer"), Role: assignment.Reviewer,
					Phase: assignment.Implementation, Target: assignment.Subject{
						Repo: assignment.RepoKey{Host: "github.com", ID: 10}, Kind: assignment.PR, Number: 7}}
				update := func(input assignment.Input) {
					t.Helper()
					if err := owner.update(ctx, executionScope(k), input, reconstore.ReadToken{}); err != nil {
						t.Fatalf("%T: %v", input, err)
					}
				}
				capture := func(ref assignment.EventRef) reconstore.Recipient {
					t.Helper()
					rec := assignmentRecipient(ref)
					rec.State, rec.Reason = assignment.EventQueued, "fixture-observed"
					batch := reconstore.Fanout{Delivery: reconstore.Delivery{Delivery: rec.Delivery,
						Proof: ref.Revision, Recipients: []assignment.MemberKey{k.Member}}, Recipients: []reconstore.Recipient{rec}}
					if _, err := writer.ObserveAndFanout(ctx, reconstore.ChangeID(ref.ID()), 1, batch); err != nil {
						t.Fatal(err)
					}
					return rec
				}
				reserve := func(ref assignment.EventRef) assignment.Reservation {
					t.Helper()
					row := writer.state.Assignments[k]
					res := assignment.Reservation{Assignment: k, Generation: row.Generation, Version: row.Version,
						Revision: row.Revision, Grant: row.Grant, Source: row.Authority, Nonce: ref.Revision,
						Events: []assignment.EventRef{ref}, Attempt: uint64(len(row.Attempts) + 1), Sandbox: "fixture",
						Boot: "fixture", Checkout: "/fixture", Lease: assignment.Digest{1}}
					update(assignment.Reserve{Reservation: res})
					return res
				}
				start := func(res assignment.Reservation) {
					t.Helper()
					update(assignment.Launch{Reservation: res, Version: writer.state.Assignments[k].Version, Proof: assignment.Digest{2}})
				}
				finish := func(res assignment.Reservation) {
					t.Helper()
					update(assignment.AttemptUpdate{Assignment: k, ID: res.LaunchID(), Status: assignment.AttemptFinished,
						Native: nativeID, Proof: assignment.Digest{3}, Result: assignment.TurnFinished, MayProgress: true})
				}
				revision := assignment.Revision{Head: head, Base: base}
				handoff := slackReviewEvent(k.Member, slackSource(Policy{Workspace: "T1", Channel: "C1"},
					message{Ts: "10.1", User: "U1", Text: "review"}))
				forge := func(kind assignment.ForgeKind, number uint64, digest byte) assignment.EventRef {
					return assignment.EventRef{Recipient: assignment.RecipientKey{Member: k.Member,
						Source: assignment.SourceKey{Forge: assignment.ForgeKey{
							Repo: k.Target.Repo, Kind: kind, ID: number}}}, Revision: assignment.Digest{digest}}
				}
				request := func(ref assignment.EventRef, rev assignment.Revision, seq uint64) assignment.Request {
					req := settleRequest(k, ref, rev, seq)
					if ref.Recipient.Source.Forge != (assignment.ForgeKey{}) {
						req.Authority.Freshness = handoff.Recipient.Source.Slack
					}
					return req
				}
				update(request(handoff, revision, 1))
				old := handoff
				if origin == "forge" {
					res := reserve(handoff)
					start(res)
					finish(res)
					old = forge(assignment.ForgePR, k.Target.Number, 4)
					update(request(old, revision, 2))
				}
				if origin == "slack" && stage == "source-held" {
					old = slackReviewEvent(k.Member, slackSource(Policy{Workspace: "T1", Channel: "C1"},
						message{Ts: "11.1", Thread: "10.1", User: "U1", Text: "follow-up"}))
					update(request(old, revision, 2))
				}
				prior := capture(old)
				var oldStart assignment.Reservation
				switch stage {
				case "reserved", "ambiguous":
					oldStart = reserve(old)
					if stage == "ambiguous" {
						start(oldStart)
						update(assignment.AttemptUpdate{Assignment: k, ID: oldStart.LaunchID(),
							Status: assignment.AttemptAmbiguous, Reason: "fixture-stream-lost", Proof: assignment.Digest{5}})
					}
				case "source-held":
					req := request(old, revision, writer.state.Assignments[k].Events[old].Sequence)
					req.Authority.State, req.Authority.Reason = assignment.Hold, "source-awaiting-proof"
					update(req)
				}
				nextRevision := assignment.Revision{Head: base, Base: base}
				update(assignment.RevisionUpdate{Assignment: k, Generation: 1, Sequence: 3, Grant: assignment.GrantRevision{1},
					Revision: nextRevision, Proof: assignment.Digest{6}})
				owner = open()
				stream := assignmentSubscription(writer.state.Assignments[k]).Stream
				cursor := reconstore.ApplicationCursor{Stream: stream}
				previous := writer.state.Records[cursor.Key()]
				oldAck := reconstore.WorkAck{Stream: stream, Event: old}
				if stage == "ambiguous" || stage == "source-held" {
					settleRecipientState(t, writer.state, prior, assignment.EventQueued)
					if writer.state.Records[oldAck.Key()].Value != nil {
						t.Fatal("unresolved receipt has terminal acknowledgment")
					}
				} else {
					got := settleRecipientState(t, writer.state, prior, assignment.EventRejected).Value.(reconstore.Recipient)
					ack, ok := writer.state.Records[oldAck.Key()].Value.(reconstore.WorkAck)
					if got.Reason != "revision-superseded" || !ok || ack.Proof != got.Proof {
						t.Fatal("old work has no matching rejection acknowledgment")
					}
					if stage == "reserved" && writer.state.Assignments[k].Attempts[oldStart.LaunchID()].State != assignment.AttemptRejected {
						t.Fatal("superseded reservation remained startable")
					}
				}
				if stage == "ambiguous" {
					finish(oldStart)
					settleRecipientState(t, writer.state, prior, assignment.EventDelivered)
					if writer.state.Records[cursor.Key()] != previous {
						t.Fatal("historical completion advanced the current cursor")
					}
				}
				next := forge(assignment.ForgePR, k.Target.Number, 7)
				if stage == "source-held" {
					// An unrelated open input must still block coverage. Keep the
					// source-held event separate from the assignment authority.
					next = forge(assignment.ForgeIssueComment, 8, 7)
				}
				nextRecipient := capture(next)
				update(request(next, nextRevision, 4))
				newStart := reserve(next)
				start(newStart)
				finish(newStart)
				settleRecipientState(t, writer.state, nextRecipient, assignment.EventDelivered)
				progress := writer.state.Records[cursor.Key()]
				if stage == "source-held" {
					if progress != previous {
						t.Fatal("application coverage skipped a genuinely unresolved input")
					}
				} else if c, ok := progress.Value.(reconstore.ApplicationCursor); !ok || c.Covered != 4 {
					t.Fatalf("new verified head did not advance coverage: %+v", progress)
				}
			})
		}
	}
}

func TestReceiptReviewHeadRecurrence(t *testing.T) {
	x := newExecutionFixture(t)
	ctx := t.Context()
	owner := x.reconciliationOwner
	pin := owner.repositories[x.x.Policy.Repo]
	owner.reviewProof = func(_ context.Context, _ service, saved assignment.EventRef, pull Pull) (reviewProof, error) {
		if saved != x.res.Source {
			t.Fatal("review release used different Slack authority")
		}
		proof := x.proof
		proof.request.Head, proof.request.Base, proof.facts.Pull.Head = pull.Head, pull.Base, pull.Head
		return reviewProof{member: proof.member, grant: proof.grant, request: proof.request, facts: proof.facts}, nil
	}
	scan := func(head string) error {
		t.Helper()
		x.x.rows[0].Head.SHA = head
		return owner.reconcileExact(ctx, x.x.svc, pin, x.k.Target, nil)
	}
	first, second := strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, h := range []string{first, second} {
		if err := scan(h); err != nil {
			t.Fatal(err)
		}
	}
	row := x.state.Assignments[x.k]
	old := reviewHeadEvent(x.k, row.Generation, assignment.Revision{Head: first, Base: row.Revision.Base}, 0)
	oldRecipient := assignmentRecipient(old)
	rejected := settleRecipientState(t, x.state, oldRecipient, assignment.EventRejected)
	// Lose fan-out after the recurrence's authoritative revision write.
	x.fault = func(delta reconstore.Delta) error {
		for _, batch := range delta.Fanout {
			if batch.Delivery.Delivery.Source.Forge.Kind == assignment.ForgePR {
				return reconstore.ErrUnavailable
			}
		}
		return nil
	}
	if err := scan(first); !errors.Is(err, reconstore.ErrUnavailable) {
		t.Fatalf("expected interruption during recurrence fan-out: %v", err)
	}
	row = x.state.Assignments[x.k]
	if row.Revision.Head != first {
		t.Fatal("recurrence order was not durable before fan-out")
	}
	x.fault = nil
	copy := *owner
	owner = &copy
	for range 2 {
		if err := scan(first); err != nil {
			t.Fatal(err)
		}
	}
	row = x.state.Assignments[x.k]
	next := reviewHeadEvent(x.k, row.Generation, row.Revision, row.RevisionOrder)
	event := row.Events[next]
	if next == old || event.State != assignment.EventQueued || event.Sequence != row.RevisionOrder ||
		x.state.Records[oldRecipient.Key()] != rejected || x.fanouts != 3 {
		t.Fatalf("recurrence duplicated or reused old work: event=%+v fanouts=%d", event, x.fanouts)
	}
	reservation, err := owner.reserveSelected(ctx, x.k, next, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease)
	if err != nil {
		t.Fatal(err)
	}
	pull, err := x.x.svc.convert(x.x.rows[0])
	if err != nil {
		t.Fatal(err)
	}
	rt := &selectedRuntime{owner: owner}
	verified, err := rt.verifyReviewTriggers(ctx, x.x.svc, pull, reviewProof{}, reservation)
	if err != nil || !slices.Equal(verified, reservation.Events) {
		t.Fatalf("returning head lacked exact release evidence: %v %v", verified, err)
	}
	wrong := pull
	wrong.Head = second
	if _, err := rt.verifyReviewTriggers(ctx, x.x.svc, wrong, reviewProof{}, reservation); !errors.Is(err, errReviewTriggerInvalid) {
		t.Fatalf("mismatching head obtained release evidence: %v", err)
	}
	scope := executionScope(x.k)
	if err := owner.update(ctx, scope, assignment.Launch{Reservation: reservation, Version: x.state.Assignments[x.k].Version,
		FenceVersion: x.state.Fences[x.k.Fence()].Version, Proof: assignment.Digest{3}}, reconstore.ReadToken{}); err != nil {
		t.Fatal(err)
	}
	if err := owner.launchUpdate(ctx, reservation, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); err != nil {
		t.Fatal(err)
	}
	settleRecipientState(t, x.state, assignmentRecipient(next), assignment.EventDelivered)
	// Skip unrelated discussion work to isolate the completed head replay.
	if err := scan(first); err != nil {
		t.Fatal(err)
	}
	if state := x.state.Assignments[x.k]; len(state.Attempts) != 2 || state.Events[next].State != assignment.EventDelivered ||
		x.state.Records[oldRecipient.Key()] != rejected || x.fanouts != 3 {
		t.Fatal("same-head replay created fresh work or rewrote the old receipt")
	}
}
