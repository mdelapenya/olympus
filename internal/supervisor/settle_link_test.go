package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type settlePlan struct {
	*settleFixture
	parent, child assignment.AssignmentKey
	revision      assignment.Revision
	slack         assignment.EventRef
	decision      assignment.EventRef
	invalid       assignment.PlanInvalidation
}

func newSettlePlan(t *testing.T) *settlePlan {
	t.Helper()
	x := newSettleFixture(t)
	parent := x.key("planner", assignment.Reviewer, assignment.Plan, assignment.Issue, 7)
	child := x.key("writer", assignment.Author, assignment.Implementation, assignment.Issue, 7)
	origin, rec := x.capture(parent, message{Ts: "10.1", User: "U1", Text: "<@U2> review"}, Policy{})
	slack, _ := x.capture(child, message{Ts: "11.1", User: "U1", Text: "<@U2> implement"}, Policy{})
	p := &settlePlan{settleFixture: x, parent: parent, child: child, slack: slack,
		revision: assignment.Revision{Base: base, Plan: assignment.Digest{1}}}
	x.queue(parent, settleRequest(parent, origin, p.revision, 1), rec)
	p.approve(81, 2)
	p.invalid = assignment.PlanInvalidation{
		Parent: assignment.PlanParent{Assignment: parent, Generation: 1}, Previous: p.revision, Current: p.revision,
		Approval: p.decision.Revision, Proof: assignment.Digest{7}, RevisionOrder: 3,
	}
	return p
}

func (p *settlePlan) approve(comment, sequence uint64) {
	p.t.Helper()
	p.decision = assignment.EventRef{Recipient: assignment.RecipientKey{Member: p.child.Member,
		Source: assignment.SourceKey{Forge: assignment.ForgeKey{Repo: p.child.Target.Repo, Kind: assignment.ForgeIssueComment, ID: comment}}},
		Revision: reconciliationDigest("settle-approval-fixture", fmt.Sprint(comment))}
	req := settleRequest(p.child, p.decision, p.revision, sequence)
	req.Authority.Freshness, req.SlackAuthority = p.slack.Recipient.Source.Slack, p.slack
	input := assignment.PlanApproval{Parent: assignment.PlanParent{Assignment: p.parent, Generation: 1}, Proposal: p.revision.Plan,
		Base: p.revision.Base, Approval: p.decision.Revision, Sequence: sequence, Implementation: &req}
	if err := p.owner.linkApprovedPlan(p.t.Context(), input, reconstore.ReadToken{}); err != nil {
		p.t.Fatal(err)
	}
}

func (p *settlePlan) revokeFact() assignment.Observation {
	return assignment.Observation{Scope: p.parent.Fence(), Key: assignment.ObservationKey{Stream: "plan-fixture-detail", Sequence: 4},
		OrderDomain: "plan-fixture-detail", Order: 4, Status: assignment.Closed, Proof: assignment.Digest{9}}
}

func (p *settlePlan) captureDecision() reconstore.Recipient {
	p.t.Helper()
	return p.captureForge(p.decision, "verified-plan-decision")
}

func TestSettleScopedPlanProjectionDolt(t *testing.T) {
	p := newSettlePlan(t)
	other := p.key(p.child.Member.Member, assignment.Author, assignment.Implementation, assignment.Issue, 8)
	otherRef, otherRec := p.capture(other, message{Ts: "12.1", User: "U1", Text: "<@U2> other issue"}, Policy{})
	p.queue(other, settleRequest(other, otherRef, assignment.Revision{Base: base}, 3), otherRec)
	parentScope, otherScope := executionScope(p.parent), executionScope(other)
	oldDecision := p.decision
	stream := assignmentSubscription(p.state(executionScope(p.child)).Assignments[p.child]).Stream
	oldAck := reconstore.WorkAck{Stream: stream, Event: oldDecision}
	parentScope.Records = append(parentScope.Records, oldAck.Key(), assignmentRecipient(oldDecision).Key())
	first, independent := p.state(parentScope), p.state(otherScope)
	childSub := assignmentSubscription(first.Assignments[p.child]).Key()
	parentSub := assignmentSubscription(first.Assignments[p.parent]).Key()
	otherSub := assignmentSubscription(independent.Assignments[other]).Key()
	checkSub := func(state reconstore.State, key reconstore.RecordKey, version assignment.Version, active bool) {
		t.Helper()
		got := state.Records[key]
		sub, ok := got.Value.(reconstore.Subscription)
		if !ok || got.Version != version || sub.Active != active {
			t.Fatalf("subscription %+v, want version %d active %t", got, version, active)
		}
	}
	checkSub(first, childSub, 1, true)
	if _, leaked := first.Records[otherSub]; leaked {
		t.Fatal("scoped read pulled in an unrelated assignment's subscription")
	}
	p.update(p.parent, p.invalid)
	p.reopen()
	withdrawn := p.state(parentScope)
	checkSub(withdrawn, childSub, 2, false)
	checkSub(withdrawn, parentSub, 1, true)
	child := withdrawn.Assignments[p.child]
	parent := withdrawn.Assignments[p.parent]
	if child.Version != first.Assignments[p.child].Version+1 || child.Subscription || child.Events[oldDecision].State != assignment.EventRejected ||
		parent.Version != first.Assignments[p.parent].Version+1 || parent.PlanLinks[1].Invalidation != p.invalid.Proof {
		t.Fatal("withdrawal missed the assignment, exact decision or link")
	}
	settleRejection(t, withdrawn, p.child, oldDecision, "plan-approval-withdrawn", false)
	p.update(p.parent, p.invalid)
	if !reflect.DeepEqual(withdrawn, p.state(parentScope)) {
		t.Fatal("replayed withdrawal changed projections")
	}
	p.approve(82, 4)
	p.reopen()
	approved := p.state(parentScope)
	checkSub(approved, childSub, 3, true)
	child, parent = approved.Assignments[p.child], approved.Assignments[p.parent]
	if child.Version != withdrawn.Assignments[p.child].Version+1 || child.Generation != 1 || child.Authority != p.decision ||
		child.Events[oldDecision].State != assignment.EventRejected || parent.PlanLinks[1].Event != p.decision ||
		parent.Version != withdrawn.Assignments[p.parent].Version+1 || parent.PlanLinks[1].Invalidation != (assignment.Digest{}) {
		t.Fatal("reapproval failed to restore only the live linked decision")
	}
	p.approve(82, 4)
	if !reflect.DeepEqual(approved, p.state(parentScope)) {
		t.Fatal("replayed reapproval changed projections")
	}
	fact := p.revokeFact()
	if err := p.owner.applyRetirement(t.Context(), fact); err != nil {
		t.Fatal(err)
	}
	p.reopen()
	retired := p.state(parentScope)
	checkSub(retired, childSub, 4, false)
	checkSub(retired, parentSub, 2, false)
	if !retired.Assignments[p.parent].Retired || retired.Assignments[p.child].Subscription ||
		retired.Assignments[p.child].Version != child.Version+1 ||
		retired.Assignments[p.parent].Version != parent.Version+1 {
		t.Fatal("parent retirement did not persist both projections")
	}
	if err := p.owner.applyRetirement(t.Context(), fact); err != nil {
		t.Fatal(err)
	}
	current := p.state(otherScope)
	if !reflect.DeepEqual(current.Assignments[other], independent.Assignments[other]) ||
		current.Records[otherSub] != independent.Records[otherSub] ||
		!reflect.DeepEqual(retired, p.state(parentScope)) {
		t.Fatal("retirement replay changed a linked or independent binding")
	}
}

func (p *settlePlan) queueRetirement() func() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 5*time.Second)
	gate, err := authorizationGate(ctx, p.dirs[p.parent.Member])
	if err != nil {
		cancel()
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = gate.Close(); cancel() })
	result := make(chan error, 1)
	go func() { result <- p.owner.applyRetirement(ctx, p.revokeFact()) }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for !pendingFenceInhibition(p.state(executionScope(p.child)), p.parent.Fence()) {
		select {
		case err := <-result:
			p.t.Fatalf("retirement finished before the parent gate was released: %v", err)
		case <-ctx.Done():
			p.t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	return func() {
		p.t.Helper()
		_ = gate.Close()
		defer cancel()
		if err := <-result; err != nil {
			p.t.Fatal(err)
		}
	}
}

func TestSettleLinkedStartingDolt(t *testing.T) {
	for _, negative := range []string{"parent-inhibitor", "withdrawal"} {
		for _, startingFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/starting-first=%t", negative, startingFirst), func(t *testing.T) {
				p := newSettlePlan(t)
				rec := p.captureDecision()
				res := p.reserve(p.child, p.decision)
				childGate, err := authorizationGate(t.Context(), p.dirs[p.child.Member])
				if err != nil {
					t.Fatal(err)
				}
				defer childGate.Close()
				var finishRetirement func()
				negativeFact := func() {
					t.Helper()
					if negative == "parent-inhibitor" {
						finishRetirement = p.queueRetirement()
					} else {
						p.update(p.parent, p.invalid)
					}
				}
				if !startingFirst {
					negativeFact()
				}
				err = p.launch(res)
				if startingFirst {
					if err != nil {
						t.Fatal(err)
					}
					negativeFact()
				} else if negative == "parent-inhibitor" && !errors.Is(err, reconstore.ErrConflict) ||
					negative == "withdrawal" && !errors.Is(err, assignment.ErrStale) {
					t.Fatalf("stale authorization result: %v", err)
				}
				path := filepath.Join(p.dirs[p.child.Member], "starts")
				if err == nil {
					cmd := exec.Command("/bin/sh", "-c", `printf 'start\n' >> "$1"`, "sh", path)
					if err := cmd.Run(); err != nil {
						t.Fatal(err)
					}
					p.outcome(res, assignment.AttemptLocalStarted, false)
				}
				_ = childGate.Close()
				if finishRetirement != nil {
					finishRetirement()
				}
				p.reopen()
				scope := executionScope(p.child)
				if startingFirst {
					body, err := os.ReadFile(path)
					if err != nil || string(body) != "start\n" {
						t.Fatalf("local starts = %q, err=%v", body, err)
					}
					settleRecipientState(t, p.state(scope), rec, assignment.EventQueued)
					reapproved := negative == "withdrawal"
					if reapproved {
						p.approve(82, 4)
						if _, err := p.owner.reserveSelected(t.Context(), p.child, p.decision, "sandbox", "boot", "/fixture", assignment.Digest{1}); !errors.Is(err, assignment.ErrHeld) {
							t.Fatalf("reapproval bypassed the unsettled start: %v", err)
						}
					}
					p.outcome(res, assignment.AttemptFinished, true)
					once := p.state(scope)
					receipt := settleRecipientState(t, once, rec, assignment.EventDelivered)
					p.outcome(res, assignment.AttemptFinished, true)
					if got := settleRecipientState(t, p.state(scope), rec, assignment.EventDelivered); got != receipt {
						t.Fatal("duplicate completion changed exact recipient")
					}
					if a := once.Assignments[p.child]; a.Subscription != reapproved || a.Turn != "" ||
						a.Attempts[res.LaunchID()].Progress != (assignment.Digest{}) || len(a.Effects) != 0 {
						t.Fatal("one authorized local start restored stale progress")
					}
					if reapproved {
						next := p.reserve(p.child, p.decision)
						if err := p.launch(next); err != nil {
							t.Fatal(err)
						}
						p.outcome(next, assignment.AttemptFinished, true)
						if a := p.state(scope).Assignments[p.child]; a.Turn != assignment.TurnFinished ||
							a.Events[res.Events[0]].State != assignment.EventDelivered ||
							a.Events[p.decision].State != assignment.EventDelivered {
							t.Fatal("fresh reapproval failed to progress after exact old settlement")
						}
					}
				} else if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("negative winner had a local start: %v", err)
				} else if negative == "withdrawal" {
					settleRejection(t, p.state(scope), p.child, p.decision, "plan-approval-withdrawn", true)
				}
				if err := p.launch(res); !errors.Is(err, assignment.ErrStale) {
					t.Fatalf("same authorization launched again: %v", err)
				}
			})
		}
	}
}
