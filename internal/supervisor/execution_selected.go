package supervisor

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// The caller obtains these observations after preparing the checkout, under
// the existing lifetime lock. Proof producers re-read current private policy,
// the independent provider identities, exact triggers and claim evidence.
type selectedExecutionProof struct {
	member                  reconpolicy.MemberPolicy
	grant                   reconpolicy.RepoGrant
	request                 reconpolicy.Request
	facts                   reconpolicy.Evidence
	boot, sandbox, checkout string
	lease                   assignment.Digest
	checkoutBoundary        string
	reviewEvents            []assignment.EventRef
	reviewBaseline          *assignment.ReviewTurnEvidence
	plan                    selectedPlanRead
	roleApproval            assignment.EventRef
	roleEvent               assignment.EventRef
	checkLocal              func() error
}

func (p selectedExecutionProof) validate(a assignment.Reservation, at time.Time) (reconpolicy.Authorization, error) {
	k := a.Assignment
	action := reconpolicy.ImplementationAuthor
	switch {
	case k.Role == assignment.Reviewer && k.Phase == assignment.Implementation:
		action = reconpolicy.ImplementationReviewer
	case k.Role == assignment.Reviewer && k.Phase == assignment.Plan:
		action = reconpolicy.PlanReviewer
	case k.Role == assignment.Author && k.Phase == assignment.Plan:
		action = reconpolicy.PlanAuthor
	}
	target := executionSubject(k.Target)
	var bound reconpolicy.Subject
	if a.Binding != (assignment.PRBinding{}) {
		bound = executionSubject(a.Binding.Subject)
		if p.facts.Pull.Author.Login != a.Binding.Author {
			return reconpolicy.Authorization{}, assignment.ErrStale
		}
	}
	if p.request.Assignment != (reconpolicy.Assignment{
		Member: reconpolicy.MemberKey{Installation: k.Member.Installation, Member: k.Member.Member}, Action: action, Target: target,
	}) || p.request.Mode != reconpolicy.Native || p.request.Base != a.Revision.Base || p.request.Head != a.Revision.Head ||
		p.request.Proposal != reconpolicy.Digest(a.Revision.Plan) || p.request.BoundPR != bound ||
		p.boot != a.Boot || p.sandbox != a.Sandbox || p.checkout != a.Checkout || p.lease != a.Lease {
		return reconpolicy.Authorization{}, assignment.ErrStale
	}
	if p.facts.Checkout.State == reconpolicy.Verified && p.facts.Checkout.Root != a.Checkout &&
		(k.Role != assignment.Reviewer || k.Phase != assignment.Implementation || p.checkoutBoundary != p.facts.Checkout.Root || !reviewCheckoutRoot(p.checkoutBoundary, a.Checkout)) {
		return reconpolicy.Authorization{}, assignment.ErrStale
	}
	p.request.Stage, p.request.Now, p.request.AcceptedGrant = reconpolicy.Release, at, reconpolicy.Digest(a.Grant)
	authority := a.Source
	if p.request.Trigger == reconpolicy.LinkedPlan {
		authority = a.SlackAuthority
		forge := a.Source.Recipient.Source.Forge
		if p.roleApproval != a.Source || forge.Kind != assignment.ForgeIssueComment || forge.Repo != k.Target.Repo ||
			forge.ID != p.request.Event.ObjectID || len(a.Events) != 1 || p.roleEvent != a.Events[0] {
			return reconpolicy.Authorization{}, assignment.ErrStale
		}
	}
	if p.facts.Native.Binding.Sandbox != a.Sandbox || slackReviewEvent(k.Member, p.request.Source) != authority || !p.verifiesEvents(a) {
		return reconpolicy.Authorization{}, assignment.ErrStale
	}
	auth, decision := reconpolicy.Validate(p.member, p.grant, p.request, p.facts)
	if decision.Outcome == reconpolicy.Pending {
		return reconpolicy.Authorization{}, fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	if decision.Outcome != reconpolicy.Allowed {
		return reconpolicy.Authorization{}, fmt.Errorf("%w: %s", assignment.ErrStale, decision.Reason)
	}
	if assignment.GrantRevision(auth.GrantRevision()) != a.Grant {
		return reconpolicy.Authorization{}, assignment.ErrStale
	}
	return auth, nil
}

func executionSubject(s assignment.Subject) reconpolicy.Subject {
	kind := reconpolicy.Issue
	if s.Kind == assignment.PR {
		kind = reconpolicy.PullRequest
	}
	return reconpolicy.Subject{Repo: reconpolicy.RepoKey{Host: s.Repo.Host, ID: s.Repo.ID}, Kind: kind, Number: s.Number}
}

func executionScope(k assignment.AssignmentKey) reconstore.Scope {
	return reconstore.Scope{Members: []assignment.MemberKey{k.Member}, Assignments: []assignment.AssignmentKey{k},
		Fences: []assignment.FenceKey{k.Fence()}, Records: []reconstore.RecordKey{(reconstore.Inhibitor{Fence: k.Fence()}).Key()}}
}

func executableMember(state reconstore.State, k assignment.AssignmentKey, allowed assignment.LaunchID) bool {
	if !memberFreeOfAssignmentAttempts(state, k.Member, allowed) {
		return false
	}
	for _, row := range state.Records {
		if thread, ok := row.Value.(reconstore.ThreadEffect); ok && thread.Effect.Key.Thread.Member == k.Member && unresolvedThreadEffect(thread) {
			return false
		}
	}
	if pendingFenceInhibition(state, k.Fence()) {
		return false
	}
	parent := state.Assignments[k].Parent
	return parent == (assignment.PlanParent{}) || !pendingFenceInhibition(state, parent.Assignment.Fence())
}

func pendingFenceInhibition(state reconstore.State, fence assignment.FenceKey) bool {
	inhibition, _ := state.Records[(reconstore.Inhibitor{Fence: fence}).Key()].Value.(reconstore.Inhibitor)
	for _, revocation := range inhibition.Entries {
		if !revocation.Applied {
			return true
		}
	}
	return false
}

func memberFreeOfAssignmentAttempts(state reconstore.State, member assignment.MemberKey, allowed assignment.LaunchID) bool {
	for key, row := range state.Assignments {
		if key.Member != member {
			continue
		}
		for id, attempt := range row.Attempts {
			if id == allowed {
				continue
			}
			switch attempt.State {
			case assignment.AttemptReserved, assignment.AttemptStarting, assignment.AttemptLocalStarted, assignment.AttemptRunning, assignment.AttemptAmbiguous:
				return false
			}
		}
	}
	return true
}

func (r *reconciliationOwner) reserveSelected(ctx context.Context, k assignment.AssignmentKey, event assignment.EventRef, sandbox, boot, checkout string, lease assignment.Digest) (assignment.Reservation, error) {
	if r.memberDirectory == nil || k.Member != r.member(k.Member.Member) || r.memberDirectory(k.Member) == "" {
		return assignment.Reservation{}, assignment.ErrHeld
	}
	gate, err := authorizationGate(ctx, r.memberDirectory(k.Member))
	if err != nil {
		return assignment.Reservation{}, err
	}
	defer gate.Close()
	ctx, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	scope := executionScope(k)
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return assignment.Reservation{}, err
	}
	row := state.Assignments[k]
	if versions.Epoch != r.epoch || !executableMember(state, k, assignment.LaunchID{}) {
		return assignment.Reservation{}, assignment.ErrHeld
	}
	res := assignment.Reservation{Assignment: k, Generation: row.Generation, Version: row.Version, Revision: row.Revision,
		Grant: row.Grant, Source: row.Authority, SlackAuthority: row.SlackAuthority, Binding: row.Binding, Events: []assignment.EventRef{event},
		Attempt: uint64(len(row.Attempts)) + 1, Sandbox: sandbox, Boot: boot, Checkout: checkout, Lease: lease}
	if _, err = rand.Read(res.Nonce[:]); err != nil {
		return assignment.Reservation{}, err
	}
	delta, err := assignment.Reduce(state.State, assignment.Reserve{Reservation: res})
	if err == nil {
		err = r.write(ctx, reconciliationDigest("reserve-launch", fmt.Sprintf("%x", res.LaunchID())), reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta})
	}
	return res, err
}

func (r *reconciliationOwner) launchUpdate(ctx context.Context, a assignment.Reservation, status assignment.AttemptState, reason, process, native string, turn assignment.TurnState, progress bool) error {
	id := a.LaunchID()
	return r.update(ctx, executionScope(a.Assignment), assignment.AttemptUpdate{Assignment: a.Assignment, ID: id, Status: status,
		Proof:  reconciliationDigest("launch-outcome", fmt.Sprintf("%x", id), string(status), reason, process, native, string(turn)),
		Reason: reason, Process: process, Native: native, Result: turn, MayProgress: progress, Retryable: status == assignment.AttemptRejected && reason != "release-proof-invalid"}, reconstore.ReadToken{})
}

var errSelectedNoStart = errors.New("selected no-start settled")

// Pass on the no-start outcome only after the exact settlement is durable.
func selectedNoStart(cause, settlement error) error {
	if settlement != nil {
		return errors.Join(cause, settlement)
	}
	return errors.Join(cause, errSelectedNoStart)
}

func (r *reconciliationOwner) rejectSelectedStart(ctx context.Context, a assignment.Reservation, reason string, cause error) error {
	return selectedNoStart(cause, r.launchUpdate(ctx, a, assignment.AttemptRejected, reason, "", "", "", false))
}

// runSelectedNative is used by the selected owner. Preparation and proof
// collection run on the lifetime lock, with no authorization gate held.
func (r *reconciliationOwner) runSelectedNative(ctx context.Context, dir string, p Policy, g SessionGrant, a assignment.Reservation, native string,
	prepare func(context.Context, assignment.Reservation) (selectedExecutionProof, error)) error {
	lock, err := sessionLock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	return r.runSelectedNativeLocked(ctx, dir, lock, p, g, a, native, prepare, r.verifyTurn)
}

type selectedTurnVerifier func(context.Context, assignment.Reservation, string, assignment.TurnState, time.Time) (assignment.Digest, error)

func (r *reconciliationOwner) runSelectedNativeLocked(ctx context.Context, dir string, lock *os.File, p Policy, g SessionGrant, a assignment.Reservation, native string,
	prepare func(context.Context, assignment.Reservation) (selectedExecutionProof, error), verifyTurn selectedTurnVerifier, review ...assignment.ReviewTurnEvidence) error {
	if r.memberDirectory == nil || r.memberDirectory(a.Assignment.Member) != dir || a.Assignment.Member != r.member(p.Handle) ||
		p.SandboxID != a.Sandbox || g.Member != p.Handle || g.Workdir != a.Checkout || g.Role != string(a.Assignment.Role) || g.Phase != string(a.Assignment.Phase) ||
		g.Head != a.Revision.Head && (a.Assignment.Target.Kind == assignment.PR || g.Head != a.Revision.Base) || native != "" && !sessionUUID.MatchString(native) || prepare == nil {
		return assignment.ErrStale
	}
	pin, ok := r.repositories[g.Repo]
	if !ok || pin.key != a.Assignment.Target.Repo || a.Assignment.Target.Kind == assignment.PR && uint64(g.PR) != a.Assignment.Target.Number ||
		a.Assignment.Target.Kind == assignment.Issue && uint64(g.Issue) != a.Assignment.Target.Number || a.Binding != (assignment.PRBinding{}) && uint64(g.PR) != a.Binding.Subject.Number {
		return assignment.ErrStale
	}
	if lock == nil {
		return assignment.ErrHeld
	}
	if native != "" {
		state, _, err := r.writer.Snapshot(ctx, executionScope(a.Assignment))
		if err != nil {
			return err
		}
		if !selectedResumeKnown(state.Assignments[a.Assignment], a, native, g.selectedReview) {
			return assignment.ErrStale
		}
	}
	args := g.args(p, native)
	source := a.Source.Recipient.Source.Slack
	if a.SlackAuthority != (assignment.EventRef{}) {
		source = a.SlackAuthority.Recipient.Source.Slack
		args[len(args)-1] += fmt.Sprintf(" Read the verified plan decision https://github.com/%s/issues/%d#issuecomment-%d.",
			g.Repo, a.Assignment.Target.Number, a.Source.Recipient.Source.Forge.ID)
	}
	args[len(args)-1] += fmt.Sprintf(" Read the exact Slack request %s in channel %s thread %s.", source.MessageTS, source.Channel, source.RootTS)
	if roleAction(a.Assignment) != 0 {
		for _, event := range a.Events {
			if follow := event.Recipient.Source.Slack; event != a.Source && follow.Valid() {
				args[len(args)-1] += fmt.Sprintf(" Read the exact Slack follow-up %s in channel %s thread %s.", follow.MessageTS, follow.Channel, follow.RootTS)
			}
		}
	}
	args[len(args)-1] += reviewTriggerPrompt(a)
	args[len(args)-1] += (sessionTicket{}).markerInstructions()
	cmd := exec.Command("sbx", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	cmd.ExtraFiles = []*os.File{lock}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	currentProof := func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
		if a.Assignment.Role == assignment.Reviewer && a.Assignment.Phase == assignment.Implementation {
			if err := g.prepareReview(ctx, p); err != nil {
				return selectedExecutionProof{}, err
			}
		}
		observed := time.Now()
		probe := g.boot
		if a.Assignment.Role == assignment.Reviewer && a.Assignment.Phase == assignment.Implementation {
			probe = g.selectedReviewBoot
		}
		boot, err := probe(ctx, p)
		if err != nil {
			return selectedExecutionProof{}, err
		}
		if boot != a.Boot {
			return selectedExecutionProof{}, assignment.ErrStale
		}
		proof, err := prepare(ctx, a)
		if proof.facts.ReadAt.After(observed) {
			proof.facts.ReadAt = observed
		}
		if err == nil && (proof.facts.Native.Binding.Guest != p.Guest || proof.facts.Native.Binding.Runtime != p.Runtime) {
			err = assignment.ErrStale
		}
		return proof, err
	}
	started := time.Now()
	if err = r.startSelected(ctx, dir, g, a, currentProof, cmd, &started); err != nil {
		if cmd.Process != nil {
			_, _ = io.Copy(io.Discard, stdout)
			_ = cmd.Wait()
		}
		return err
	}
	st := SessionStatus{Session: native, Updated: time.Now()}
	var summary, readBack string
	state, streamErr := sessionEvents(stdout, p.Runtime, &st, func() error { return nil }, &summary, func(id string) error {
		readBack = id
		return r.launchUpdate(ctx, a, assignment.AttemptRunning, "", "", id, "", false)
	})
	if streamErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if streamErr != nil || waitErr != nil || readBack == "" {
		return errors.Join(interrupted, r.launchUpdate(ctx, a, assignment.AttemptAmbiguous, "native-terminal-evidence-unavailable", "", "", "", false))
	}
	turn := assignment.TurnWaiting
	switch state {
	case "complete":
		turn = assignment.TurnFinished
	case "blocked":
		turn = assignment.TurnBlocked
	}
	if len(review) == 1 && g.selectedReview {
		if turn == assignment.TurnWaiting && (st.Issue != 0 || st.PR != 0 && st.PR != g.PR) {
			return errors.Join(interrupted, r.launchUpdate(ctx, a, assignment.AttemptAmbiguous, "native-wait-target-mismatch", "", "", "", false))
		}
		review[0].Started = started.UTC()
		proof := reconciliationDigest("review-native-terminal", fmt.Sprintf("%x", a.LaunchID()), readBack, string(turn))
		return r.update(ctx, executionScope(a.Assignment), assignment.AttemptUpdate{Assignment: a.Assignment, ID: a.LaunchID(),
			Status: assignment.AttemptFinished, Proof: proof, Native: readBack, Result: turn,
			MayProgress: turn == assignment.TurnWaiting, Review: &review[0]}, reconstore.ReadToken{})
	}
	// The runtime marker identifies a terminal attempt. Independent role
	// read-back is required before applying assignment progress or effects.
	var verifyErr error
	if verifyTurn != nil {
		var proof assignment.Digest
		check, cancel := context.WithTimeout(ctx, launchWindow)
		proof, verifyErr = verifyTurn(check, a, readBack, turn, started)
		cancel()
		if verifyErr == nil && proof != (assignment.Digest{}) {
			return r.update(ctx, executionScope(a.Assignment), assignment.AttemptUpdate{Assignment: a.Assignment, ID: a.LaunchID(),
				Status: assignment.AttemptFinished, Proof: proof, Native: readBack, Result: turn, MayProgress: true}, reconstore.ReadToken{})
		}
	}
	return errors.Join(verifyErr, r.launchUpdate(ctx, a, assignment.AttemptFinished, "", "", readBack, turn, false))
}

func (r *reconciliationOwner) startSelected(ctx context.Context, dir string, g SessionGrant, a assignment.Reservation,
	prepare func(context.Context, assignment.Reservation) (selectedExecutionProof, error), cmd *exec.Cmd, startedAt ...*time.Time) error {
	scope := executionScope(a.Assignment)
	baseline, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	id := a.LaunchID()
	row := baseline.Assignments[a.Assignment]
	if versions.Epoch != r.epoch || row.Attempts[id].State != assignment.AttemptReserved || !executableMember(baseline, a.Assignment, id) {
		return assignment.ErrHeld
	}
	proof, err := prepare(ctx, a)
	if err != nil {
		reason := "release-proof-unavailable"
		if errors.Is(err, errReviewTriggerInvalid) {
			reason = "release-proof-invalid"
		}
		return r.rejectSelectedStart(ctx, a, reason, err)
	}
	auth, err := proof.validate(a, time.Now())
	team := auth.Scope() == reconpolicy.Team
	if err == nil && (proof.request.Source.Actor != g.Sender || proof.request.Source.Key.MessageTS != g.Request || proof.facts.Repo.Repo.FullName != g.Repo ||
		g.Scope != "local" && g.Scope != "team" || (g.Scope == "team") != team || auth.NativeTeamReview() != g.selectedReview ||
		g.selectedReview && proof.facts.Pull.SameRepositoryHeadRef() != g.reviewHeadRef) {
		err = assignment.ErrStale
	}
	if err != nil {
		reason := "release-proof-invalid"
		if errors.Is(err, assignment.ErrHeld) {
			reason = "release-proof-unavailable"
		}
		return r.rejectSelectedStart(ctx, a, reason, err)
	}
	deadline := auth.ExpiresAt()
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	gate, err := authorizationGate(ctx, dir)
	if err != nil {
		return err
	}
	defer gate.Close()
	if g.paused(dir) {
		return r.rejectSelectedStart(ctx, a, "paused-before-launch", changed)
	}
	if proof.checkLocal != nil {
		if err := proof.checkLocal(); err != nil {
			return r.rejectSelectedStart(ctx, a, "local-release-changed", err)
		}
	}
	launch := assignment.Launch{Reservation: a, Version: row.Version, FenceVersion: baseline.Fences[a.Assignment.Fence()].Version,
		Review: proof.reviewBaseline,
		Proof:  reconciliationDigest("release-launch", fmt.Sprintf("%x", id), fmt.Sprintf("%x", a.Source.ID()), deadline.String())}
	delta, err := assignment.Reduce(baseline.State, launch)
	if err != nil {
		return err
	}
	if err = r.write(ctx, reconciliationDigest("authorize-launch", fmt.Sprintf("%x", id), deadline.String()), reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta}); err != nil {
		return err
	}
	// The write context may have expired after the commit. Resolve a proven
	// local refusal using a fresh bounded context while still under the gate.
	outcome, finish := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer finish()
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		return r.rejectSelectedStart(outcome, a, "release-window-expired", changed)
	}
	if len(startedAt) == 1 {
		*startedAt[0] = time.Now()
	}
	if err = cmd.Start(); err != nil {
		return r.rejectSelectedStart(outcome, a, "local-exec-refused", failed)
	}
	return r.launchUpdate(outcome, a, assignment.AttemptLocalStarted, "", fmt.Sprint(cmd.Process.Pid), "", "", false)
}

func (p selectedExecutionProof) verifiesEvents(a assignment.Reservation) bool {
	for _, event := range a.Events {
		if event == a.Source || roleAction(a.Assignment) != 0 && event == p.roleEvent {
			continue
		}
		if a.Assignment.Role == assignment.Reviewer && a.Assignment.Phase == assignment.Implementation &&
			a.Assignment.Target.Kind == assignment.PR && slices.Contains(p.reviewEvents, event) {
			continue
		}
		// The automatic head wake derives exactly one event from this
		// generation and the freshly verified head and base.
		if a.Assignment.Role == assignment.Reviewer && a.Assignment.Target.Kind == assignment.PR && event == (assignment.EventRef{
			Recipient: assignment.RecipientKey{Member: a.Assignment.Member, Source: assignment.SourceKey{Forge: assignment.ForgeKey{
				Repo: a.Assignment.Target.Repo, Kind: assignment.ForgePR, ID: a.Assignment.Target.Number,
			}}},
			Revision: reconciliationDigest("review-head", fmt.Sprintf("%x", a.Assignment.ID()), fmt.Sprint(a.Generation), a.Revision.Head, a.Revision.Base),
		}) {
			continue
		}
		return false
	}
	return len(a.Events) != 0
}

// A lookup must obtain its evidence from a trusted runtime boundary. Existing
// sbx invocations preserve host event streams but expose no guest lookup.
// A missing lookup never implies that Start did not reach the guest.
type guestReceiptState string

const (
	guestStarted    guestReceiptState = "started"
	guestFinished   guestReceiptState = "finished"
	guestNotStarted guestReceiptState = "proven-not-started"
	guestUnknown    guestReceiptState = "unknown"
)

type guestExecutionReceipt struct {
	state   guestReceiptState
	launch  assignment.LaunchID
	binding assignment.Digest
	native  string
	turn    assignment.TurnState
	proof   assignment.Digest
	reason  string
}

type guestReceiptRead func(context.Context, assignment.LaunchID, string) (guestExecutionReceipt, error)

func unsupportedGuestReceipt(_ context.Context, launch assignment.LaunchID, _ string) (guestExecutionReceipt, error) {
	return guestExecutionReceipt{state: guestUnknown, launch: launch, reason: "native-receipt-lookup-unsupported"}, nil
}

func executionBinding(a assignment.Reservation) assignment.Digest {
	encoded, _ := json.Marshal(a) // Reservation contains only JSON-compatible typed values.
	return sha256.Sum256(encoded)
}

func (r *reconciliationOwner) recoverSelected(ctx context.Context, dir string, a assignment.Reservation, read guestReceiptRead) error {
	if r.memberDirectory == nil || dir == "" || r.memberDirectory(a.Assignment.Member) != dir {
		return assignment.ErrHeld
	}
	lock, err := sessionLock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	state, versions, err := r.writer.Snapshot(ctx, executionScope(a.Assignment))
	if err != nil {
		return err
	}
	id := a.LaunchID()
	attempt := state.Assignments[a.Assignment].Attempts[id]
	if versions.Epoch != r.epoch || executionBinding(attempt.Reservation) != executionBinding(a) {
		return assignment.ErrStale
	}
	switch attempt.State {
	case assignment.AttemptReserved:
		return r.launchUpdate(ctx, a, assignment.AttemptRejected, "abandoned-before-launch", "", "", "", false)
	case assignment.AttemptRejected, assignment.AttemptFinished:
		return nil
	}
	if read == nil {
		read = unsupportedGuestReceipt
	}
	lookup, cancel := context.WithTimeout(ctx, launchWindow)
	receipt, err := read(lookup, id, a.Boot)
	cancel()
	if err != nil {
		return errors.Join(interrupted, err)
	}
	if receipt.state == guestUnknown {
		if attempt.State != assignment.AttemptAmbiguous {
			reason := "exact-native-receipt-unavailable"
			if receipt.reason == "native-receipt-lookup-unsupported" {
				reason = receipt.reason
			}
			err = r.launchUpdate(ctx, a, assignment.AttemptAmbiguous, reason, "", "", "", false)
		}
		return errors.Join(interrupted, err)
	}
	if receipt.launch != id || receipt.binding != executionBinding(a) || receipt.proof == (assignment.Digest{}) {
		return assignment.ErrStale
	}
	update := assignment.AttemptUpdate{Assignment: a.Assignment, ID: id, Proof: receipt.proof, Native: receipt.native, Result: receipt.turn}
	switch receipt.state {
	case guestStarted:
		if !sessionUUID.MatchString(receipt.native) {
			return assignment.ErrStale
		}
		if attempt.State == assignment.AttemptRunning && attempt.Native == receipt.native {
			return nil
		}
		update.Status = assignment.AttemptRunning
	case guestFinished:
		if !sessionUUID.MatchString(receipt.native) {
			return assignment.ErrStale
		}
		update.Status = assignment.AttemptFinished
	case guestNotStarted:
		if receipt.native != "" {
			return assignment.ErrStale
		}
		update.Status, update.Reason, update.Retryable = assignment.AttemptRejected, "guest-proved-no-start", true
	default:
		return assignment.ErrStale
	}
	return r.update(ctx, executionScope(a.Assignment), update, reconstore.ReadToken{})
}

func launchMutationMember(input assignment.Input) assignment.MemberKey {
	switch mutation := input.(type) {
	case assignment.Request:
		return mutation.Authority.Assignment.Member
	case assignment.LinkedFollowup:
		return mutation.Request.Authority.Assignment.Member
	case assignment.RevisionUpdate:
		return mutation.Assignment.Member
	case assignment.PlanInvalidation:
		return mutation.Parent.Assignment.Member
	case assignment.PlanApproval:
		if mutation.Implementation != nil {
			return mutation.Implementation.Authority.Assignment.Member
		}
		return mutation.Parent.Assignment.Member
	}
	return assignment.MemberKey{}
}
