package supervisor

import (
	"context"
	"errors"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func (rt *selectedRuntime) admitAdditionalFollowup(ctx context.Context, f *subscription, s service, g SessionGrant, input message, rec reconstore.Recipient) (bool, error) {
	if g.Scope != "team" || input.User != g.Sender || input.Thread == "" ||
		!addressed(input, s.Bot) || len(input.Text) > 8000 || sensitive.MatchString(input.Text) {
		return false, nil
	}
	target, reason := slackAssociation(s.Policy, input)
	if reason != "" || target.number != 0 && (target.repo != s.Repo || target.number != g.Issue || target.kind == "pull") {
		return false, nil
	}
	k := assignment.AssignmentKey{Member: rt.owner.member(s.Handle), Role: assignment.Role(g.Role), Phase: assignment.Phase(g.Phase),
		Target: assignment.Subject{Repo: rt.config.Repositories[s.Repo], Kind: assignment.Issue, Number: uint64(g.Issue)}}
	state, _, err := rt.owner.writer.Snapshot(ctx, executionScope(k))
	if err != nil {
		return false, err
	}
	row := state.Assignments[k]
	source := issueRoleSlackSource(row)
	if row.Generation == 0 || !source.Valid() || source.RootTS != rootOf(input) ||
		!slackTime(input.Ts).After(slackTime(source.MessageTS)) {
		return false, nil
	}
	if row.Retired || !row.Subscription && row.Parent == (assignment.PlanParent{}) {
		return true, rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "role-thread-retired")
	}
	if !row.Subscription {
		return true, rt.owner.slackDisposition(ctx, rec, assignment.EventPending, "linked-plan-not-approved")
	}
	ref := slackReviewEvent(k.Member, slackSource(s.Policy, input))
	if rec.Member != k.Member || rec.Delivery.Source != ref.Recipient.Source || rec.Delivery.Revision != ref.Revision {
		return true, changed
	}
	var admission roleAdmissionRead
	proof, _, binding, err := rt.readAdditionalTrigger(ctx, f, row, ref, &admission)
	if err = roleReleaseBaseline(row, proof, binding, err); err != nil {
		return true, errors.Join(err, rt.owner.slackDisposition(ctx, rec, assignment.EventPending, "role-source-unverified"))
	}
	return rt.commitAdditionalRole(ctx, k, ref, rec, proof, binding, admission, row)
}

func issueRoleSlackSource(row assignment.Assignment) assignment.SlackKey {
	if row.Parent != (assignment.PlanParent{}) {
		return row.SlackAuthority.Recipient.Source.Slack
	}
	return row.Authority.Recipient.Source.Slack
}

func (rt *selectedRuntime) verifyAdditionalFollowup(ctx context.Context, f *subscription, original selectedExecutionProof, row assignment.Assignment, ref assignment.EventRef) (assignment.EventRef, error) {
	if ref.Recipient.Member != row.Key.Member || !ref.Recipient.Source.Slack.Valid() {
		return assignment.EventRef{}, changed
	}
	source := ref.Recipient.Source.Slack
	prior := issueRoleSlackSource(row)
	if source.Workspace != prior.Workspace || source.Channel != prior.Channel || source.RootTS != prior.RootTS ||
		!slackTime(source.MessageTS).After(slackTime(prior.MessageTS)) {
		return assignment.EventRef{}, changed
	}
	p, _, err := rt.currentSlackRole(f, row.Key.Member)
	if err != nil {
		return assignment.EventRef{}, err
	}
	s := rt.client(f.dir, p)
	live, err := s.reviewSlackRead(ctx, ref)
	if err != nil {
		return assignment.EventRef{}, err
	}
	input, found, err := exactSlackInput(ctx, s, source.RootTS, source.MessageTS)
	if err != nil {
		return assignment.EventRef{}, err
	}
	target, reason := slackAssociation(s.Policy, input)
	if !found || input.User != original.request.Source.Actor || !addressed(input, p.Bot) ||
		len(input.Text) > 8000 || sensitive.MatchString(input.Text) || slackReviewEvent(row.Key.Member, slackSource(p, input)) != ref ||
		reason != "" || target.number != 0 && (target.repo != p.Repo || uint64(target.number) != row.Key.Target.Number || target.kind == "pull") {
		return assignment.EventRef{}, changed
	}
	// The original private grant authorizes the role. The new event only
	// supplies another exact turn for that already verified authority.
	request := reconpolicy.Request{Assignment: reconpolicy.Assignment{Member: original.request.Member, Action: reconpolicy.Conversation},
		Stage: reconpolicy.Intake, Mode: reconpolicy.Bounded, Trigger: reconpolicy.SlackIntake, Source: live.Source}
	if _, decision := reconpolicy.Validate(original.member, reconpolicy.RepoGrant{}, request, reconpolicy.Evidence{Slack: live}); decision.Outcome != reconpolicy.Allowed {
		return assignment.EventRef{}, assignment.ErrHeld
	}
	return ref, nil
}

func nativeIssueResume(row assignment.Assignment, next assignment.Reservation) string {
	var latest assignment.Attempt
	for _, attempt := range row.Attempts {
		a := attempt.Reservation
		if a.Generation == next.Generation && a.Attempt > latest.Reservation.Attempt &&
			(attempt.Process != "" || attempt.Native != "" || attempt.State == assignment.AttemptStarting || attempt.State == assignment.AttemptAmbiguous) {
			latest = attempt
		}
	}
	a := latest.Reservation
	if latest.State != assignment.AttemptFinished || latest.Result != assignment.TurnWaiting || !sessionUUID.MatchString(latest.Native) ||
		a.Assignment != next.Assignment || a.Generation != next.Generation || a.Revision != next.Revision || a.Grant != next.Grant ||
		a.Source != next.Source || a.SlackAuthority != next.SlackAuthority || a.Sandbox != next.Sandbox || a.Boot != next.Boot || a.Checkout != next.Checkout {
		return ""
	}
	return latest.Native
}
