package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errReviewTriggerInvalid = errors.New("review trigger no longer eligible")

func selectedResumeKnown(row assignment.Assignment, next assignment.Reservation, native string, teamReview bool) bool {
	if teamReview {
		return reviewResumeID(row, next) == native
	}
	for _, attempt := range row.Attempts {
		if attempt.State == assignment.AttemptFinished && attempt.Native == native && attempt.Reservation.Generation == next.Generation {
			return true
		}
	}
	return false
}

func reviewResumeID(row assignment.Assignment, next assignment.Reservation) string {
	var latest assignment.Attempt
	for _, attempt := range row.Attempts {
		a := attempt.Reservation
		if a.Generation == next.Generation && a.Attempt > latest.Reservation.Attempt &&
			(attempt.Process != "" || attempt.Native != "" || attempt.State == assignment.AttemptStarting || attempt.State == assignment.AttemptAmbiguous) {
			latest = attempt
		}
	}
	a := latest.Reservation
	if row.Turn != assignment.TurnWaiting || latest.State != assignment.AttemptFinished || latest.Result != assignment.TurnWaiting ||
		latest.Review == nil || latest.Progress == (assignment.Digest{}) || !sessionUUID.MatchString(latest.Native) ||
		a.Assignment != next.Assignment || a.Generation != next.Generation || a.Revision != next.Revision || a.Grant != next.Grant ||
		a.Source != next.Source || a.Sandbox != next.Sandbox || a.Boot != next.Boot || a.Checkout != next.Checkout {
		return ""
	}
	return latest.Native
}

func reviewTriggerPrompt(a assignment.Reservation) string {
	if a.Assignment.Role != assignment.Reviewer || a.Assignment.Phase != assignment.Implementation || a.Assignment.Target.Kind != assignment.PR {
		return ""
	}
	var text string
	for _, ref := range a.Events {
		if ref == a.Source {
			continue
		}
		if source := ref.Recipient.Source.Slack; source.Valid() {
			text += fmt.Sprintf(" Read the exact Slack follow-up %s in channel %s thread %s.", source.MessageTS, source.Channel, source.RootTS)
		}
		switch forge := ref.Recipient.Source.Forge; forge.Kind {
		case assignment.ForgeIssueComment:
			text += fmt.Sprintf(" Read the exact GitHub discussion comment #issuecomment-%d on this pull request.", forge.ID)
		case assignment.ForgeReply:
			text += fmt.Sprintf(" Read the exact GitHub inline discussion reply #discussion_r%d on this pull request.", forge.ID)
		}
	}
	return text
}

func (rt *selectedRuntime) verifyReviewTriggers(ctx context.Context, s service, pull Pull, original reviewProof, a assignment.Reservation) ([]assignment.EventRef, error) {
	return rt.verifyReviewTriggersWithSlack(ctx, s, pull, original, a, nil)
}

func (rt *selectedRuntime) verifyReviewTriggersWithSlack(ctx context.Context, s service, pull Pull, original reviewProof, a assignment.Reservation, sources *[]reconpolicy.SlackSource) ([]assignment.EventRef, error) {
	var verified []assignment.EventRef
	for _, event := range a.Events {
		if event == a.Source {
			continue
		}
		switch {
		case event.Recipient.Source.Forge.Kind == assignment.ForgePR:
			if event == reviewHeadEvent(a.Assignment, a.Generation, a.Revision, 0) {
				continue
			}
			scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{a.Assignment}}
			state, _, err := rt.owner.writer.Snapshot(ctx, scope)
			if err != nil {
				return nil, err
			}
			read := state.Assignments[a.Assignment].Events[event]
			if read.Sequence == 0 || read.Generation != a.Generation || read.Revision != a.Revision ||
				pull.Head != a.Revision.Head || pull.Base != a.Revision.Base ||
				event != reviewHeadEvent(a.Assignment, a.Generation, a.Revision, read.Sequence) {
				return nil, errReviewTriggerInvalid
			}
			verified = append(verified, event)
		case event.Recipient.Source.Slack.Valid():
			proof, err := rt.reviewProof(ctx, s, event, pull)
			if err != nil {
				return nil, err
			}
			if err := verifySlackReviewContinuation(original, proof, a.Assignment, pull, a.Grant, a.Source, event); err != nil {
				return nil, err
			}
			if sources != nil {
				*sources = append(*sources, proof.request.Source)
			}
			verified = append(verified, event)
		case event.Recipient.Source.Forge.Kind == assignment.ForgeIssueComment || event.Recipient.Source.Forge.Kind == assignment.ForgeReply:
			events, err := s.reviewDiscussion(ctx, a.Assignment, a.Generation, pull)
			if err != nil {
				return nil, err
			}
			source, ok := events.events[event]
			if !ok || !original.allowsReviewDiscussion(source, a.Grant) {
				return nil, errReviewTriggerInvalid
			}
			verified = append(verified, event)
		}
	}
	return verified, nil
}

func initialReviewEvidence(ctx context.Context, s service, row assignment.Assignment, pull Pull) (assignment.ReviewTurnEvidence, error) {
	check, cancel := context.WithTimeout(ctx, launchWindow)
	ids := reviewIDs(check, s, pull.Number)
	cancel()
	var baseline assignment.ReviewTurnEvidence
	if ids != nil {
		baseline.ReviewIDs = make([]int64, 0, len(ids))
		for id := range ids {
			baseline.ReviewIDs = append(baseline.ReviewIDs, id)
		}
		slices.Sort(baseline.ReviewIDs)
	}
	first := firstReviewDiscussionAttempt(row)
	if first.Review != nil && first.Review.Discussion != nil {
		baseline.Discussion = slices.Clone(first.Review.Discussion)
		return baseline, nil
	}
	check, cancel = context.WithTimeout(ctx, launchWindow)
	defer cancel()
	events, err := s.reviewDiscussion(check, row.Key, row.Generation, pull)
	if err != nil {
		return baseline, err
	}
	baseline.Discussion = events.inventory
	return baseline, nil
}

func (rt *selectedRuntime) retryReviewVerifications(ctx context.Context, row assignment.Assignment) error {
	var problems error
	for id, attempt := range row.Attempts {
		if !attempt.ReviewVerificationPending() {
			continue
		}
		a := attempt.Reservation
		var proof assignment.Digest
		if !row.Retired && row.Generation == a.Generation && row.Revision == a.Revision && row.Grant == a.Grant && row.Authority == a.Source {
			baseline := make(map[int64]bool, len(attempt.Review.ReviewIDs))
			for _, known := range attempt.Review.ReviewIDs {
				baseline[known] = true
			}
			check, cancel := context.WithTimeout(ctx, launchWindow)
			var err error
			proof, err = rt.verifyReviewTurn(check, a, attempt.Native, attempt.Result, attempt.Review.Started, baseline)
			cancel()
			if err != nil {
				problems = errors.Join(problems, err)
				continue
			}
		}
		progress := proof != (assignment.Digest{})
		if !progress {
			proof = reconciliationDigest("review-verdict-uncredited", fmt.Sprintf("%x", id))
		}
		problems = errors.Join(problems, rt.owner.update(ctx, executionScope(row.Key), assignment.AttemptUpdate{
			Assignment: row.Key, ID: id, Status: assignment.AttemptFinished, Result: assignment.TurnFinished,
			Proof: proof, Native: attempt.Native, VerifyReview: true, MayProgress: progress,
		}, reconstore.ReadToken{}))
	}
	return problems
}

// A delegated grant belongs to the exact operator origin. The later
// author's message is an independent trigger under the accepted grant.
func verifySlackReviewContinuation(original, trigger reviewProof, k assignment.AssignmentKey, pull Pull, grant assignment.GrantRevision, origin, event assignment.EventRef) error {
	accepted, decision := original.validateReview(k, pull, grant)
	if decision.Outcome == reconpolicy.Pending {
		return fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	if decision.Outcome != reconpolicy.Allowed || assignment.GrantRevision(accepted.GrantRevision()) != grant ||
		slackReviewEvent(k.Member, accepted.Source()) != origin {
		return errReviewTriggerInvalid
	}
	triggerGrant := grant
	if original.request.Delegation != nil {
		a, b := origin.Recipient.Source.Slack, event.Recipient.Source.Slack
		if a.Workspace != b.Workspace || a.Channel != b.Channel || a.RootTS != b.RootTS ||
			!slackTime(b.MessageTS).After(slackTime(a.MessageTS)) || trigger.request.Delegation != nil ||
			trigger.facts.Repo != original.facts.Repo {
			return errReviewTriggerInvalid
		}
		triggerGrant = assignment.GrantRevision{}
	}
	_, decision = trigger.validateReview(k, pull, triggerGrant)
	if decision.Outcome == reconpolicy.Pending {
		return fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	if decision.Outcome != reconpolicy.Allowed || slackReviewEvent(k.Member, trigger.request.Source) != event {
		return errReviewTriggerInvalid
	}
	return nil
}
