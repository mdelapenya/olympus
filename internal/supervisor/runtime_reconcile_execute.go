package supervisor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errExecutionProfile = errors.New("native execution profile unavailable")

// executeReview stops the member pass after a start or unsettled reservation.
func (rt *selectedRuntime) executeReview(ctx context.Context, f *subscription, row assignment.Assignment, ref assignment.EventRef) (bool, error) {
	if rt.selector.Mode != "active" {
		return false, errSelected
	}
	k := row.Key
	repo := rt.repositoryName(k.Target.Repo)
	s, primary, native, _, err := rt.current(k.Member.Member, repo)
	if err != nil || native == nil {
		return false, errors.Join(err, badHandoff)
	}
	pull := Pull{Number: int(k.Target.Number), Head: row.Revision.Head, Base: row.Revision.Base}
	proof, err := rt.reviewProof(ctx, s, row.Authority, pull)
	if err != nil {
		return false, err
	}
	pull.Author = proof.facts.Pull.Author.Login
	_, decision := proof.validateReview(k, pull, row.Grant)
	if decision.Outcome != reconpolicy.Allowed || slackReviewEvent(k.Member, proof.request.Source) != row.Authority {
		return false, fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	g := native.grant(s.Policy, pull.Number, pull.Head, proof.request.Source.Actor, proof.request.Source.Key.MessageTS)
	g.selectedReview = true
	g.reviewHeadRef = proof.facts.Pull.SameRepositoryHeadRef()
	if err := preflightTeamReviewPin(ctx, f.dir, primary, s, g, proof.request.Source, ref); err != nil {
		return false, err
	}
	if !reviewCheckoutRoot(native.Root, g.Workdir) || g.paused(f.dir) {
		return false, changed
	}
	lock, err := sessionLock(f.dir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	// The lifetime lock proves host exclusion for this native review. This
	// workflow never borrows a Beads claim or a bounded job's grant.
	var lease assignment.Digest
	if _, err := rand.Read(lease[:]); err != nil {
		return false, err
	}
	// The native roster pins the member to their primary enrollment.
	// The checkout and provider proof still follow the selected repository.
	if err = g.prepareReview(ctx, primary); err != nil {
		return false, err
	}
	boot, err := g.selectedReviewBoot(ctx, primary)
	if err != nil {
		return false, err
	}
	baseline, err := initialReviewEvidence(ctx, s, row, pull)
	if err != nil {
		return false, errors.Join(unavailable, err)
	}
	reservation, err := rt.owner.reserveSelected(ctx, k, ref, s.SandboxID, boot, g.Workdir, lease)
	if err != nil {
		return errors.Is(err, reconstore.ErrUnknownCommit), err
	}
	if reservation.Generation != row.Generation || reservation.Revision != row.Revision || reservation.Grant != row.Grant || reservation.Source != row.Authority {
		err := rt.owner.rejectSelectedStart(ctx, reservation, "dispatch-baseline-changed", assignment.ErrStale)
		return !errors.Is(err, errSelectedNoStart), err
	}
	prepare := func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
		fresh, roster, current, _, err := rt.current(k.Member.Member, repo)
		if err != nil || current == nil || fresh.Policy != s.Policy || roster != primary ||
			current.Root != native.Root || current.TeamDir != native.TeamDir {
			return selectedExecutionProof{}, errors.Join(changed, err)
		}
		verified, err := rt.reviewProof(ctx, fresh, a.Source, pull)
		if err != nil {
			return selectedExecutionProof{}, err
		}
		if verified.facts.Pull.SameRepositoryHeadRef() != g.reviewHeadRef {
			return selectedExecutionProof{}, assignment.ErrStale
		}
		sources := []reconpolicy.SlackSource{verified.request.Source}
		events, err := rt.verifyReviewTriggersWithSlack(ctx, fresh, pull, verified, a, &sources)
		if err != nil {
			return selectedExecutionProof{}, err
		}
		// The shared launcher just checked the primary inventory and this
		// exact checkout, including its boot. The repository proof above
		// read back the independent repo ID, viewer, PR and Slack source.
		verified.facts.Native = reconpolicy.NativeRead{State: reconpolicy.Verified,
			Binding: reconpolicy.NativeBinding{Guest: roster.Guest, Sandbox: roster.SandboxID, Runtime: roster.Runtime}}
		verified.facts.Checkout = reconpolicy.CheckoutRead{State: reconpolicy.Verified,
			Repo: executionSubject(k.Target).Repo, Root: current.Root, Branch: "main", Revision: g.Head}
		verified.facts.TeamReview = reconpolicy.Verified
		return selectedExecutionProof{
			member: verified.member, grant: verified.grant, request: verified.request, facts: verified.facts,
			boot: boot, sandbox: roster.SandboxID, checkout: g.Workdir, lease: lease, checkoutBoundary: current.Root,
			reviewEvents: events, reviewBaseline: &baseline,
			checkLocal: func() error { return checkTeamReviewPin(f.dir, roster, g, sources...) },
		}, nil
	}
	nativeID := reviewResumeID(row, reservation)
	if err := rt.owner.runSelectedNativeLocked(ctx, f.dir, lock, primary, g, reservation, nativeID, prepare, nil, baseline); err != nil {
		return !errors.Is(err, errSelectedNoStart), err
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, executionScope(k))
	if err != nil {
		return true, err
	}
	return true, rt.retryReviewVerifications(ctx, state.Assignments[k])
}
