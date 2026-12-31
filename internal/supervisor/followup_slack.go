package supervisor

import (
	"context"
	"errors"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errFollowupAlreadyDelivered = errors.New("review follow-up source already delivered")

type reviewContinuation struct {
	route      service
	generation assignment.Generation
}

func (e *engine) retainedReviewThread(ctx context.Context, s service, input message) (service, Receipt, assignment.Generation, string, error) {
	if input.Thread == "" || input.Thread == input.Ts {
		return s, Receipt{}, 0, "", nil
	}
	member := e.reconciliation.member(s.Handle)
	state, _, err := e.reconciliation.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return s, Receipt{}, 0, "", err
	}
	var bound assignment.Assignment
	var earlier bool
	for k, row := range state.Assignments {
		if k.Member != member || k.Role != assignment.Reviewer || k.Phase != assignment.Implementation || k.Target.Kind != assignment.PR {
			continue
		}
		found, precedes := reviewThreadMatches(row, s.Policy, input)
		if !found {
			continue
		}
		if bound.Key.Valid() {
			return s, Receipt{}, 0, "review-association-ambiguous", nil
		}
		bound, earlier = row, precedes
	}
	if !bound.Key.Valid() {
		return s, Receipt{}, 0, "", nil
	}
	if bound.Retired || !bound.Subscription {
		return s, Receipt{}, 0, "review-assignment-retired", nil
	}
	if !earlier {
		return s, Receipt{}, 0, "review-reply-before-association", nil
	}
	for repo, pin := range e.reconciliation.repositories {
		if pin.key != bound.Key.Target.Repo {
			continue
		}
		p := s.Policy
		if repo != s.Repo {
			var ok bool
			p, ok = e.routes[repo]
			if !ok {
				break
			}
		}
		return followupReviewRoute(s, p), Receipt{PR: int(bound.Key.Target.Number)}, bound.Generation, "", nil
	}
	return s, Receipt{}, 0, "review-association-ineligible", nil
}

func reviewThreadMatches(row assignment.Assignment, p Policy, input message) (bound, earlier bool) {
	stamp := slackTime(input.Ts)
	check := func(ref assignment.EventRef) {
		source := ref.Recipient.Source.Slack
		if source.Workspace == p.Workspace && source.Channel == p.Channel && source.RootTS == input.Thread {
			bound = true
			earlier = earlier || slackTime(source.MessageTS).Before(stamp)
		}
	}
	check(row.Authority)
	for ref, event := range row.Events {
		if event.Generation == row.Generation && (event.State == assignment.EventQueued || event.State == assignment.EventDelivered) {
			check(ref)
		}
	}
	return bound, earlier
}

func followupReviewRoute(s service, p Policy) service {
	s.Policy = p
	if bridge, ok := s.client.Transport.(providerBridge); ok {
		client := *s.client
		bridge.repo = p.Repo
		client.Transport = bridge
		s.client = &client
	}
	return s
}
