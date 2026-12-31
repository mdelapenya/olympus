package supervisor

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type inlineReviewComment struct {
	feedback
	ReplyTo int64 `json:"in_reply_to_id"`
}

func compareReviewDiscussionKey(a, b assignment.ForgeKey) int {
	if order := cmp.Compare(a.Kind, b.Kind); order != 0 {
		return order
	}
	return cmp.Compare(a.ID, b.ID)
}

type reviewDiscussionRead struct {
	events    map[assignment.EventRef]reconpolicy.ForgeSource
	created   map[assignment.EventRef]time.Time
	inventory []assignment.ForgeKey
}

func (s service) reviewDiscussion(ctx context.Context, k assignment.AssignmentKey, generation assignment.Generation, p Pull) (reviewDiscussionRead, error) {
	var result reviewDiscussionRead
	if p.Author == "" || s.senderFor(p.Author) == "" || p.Author == s.Reviewer {
		return result, changed
	}
	issueComments, err := pages[feedback](ctx, s, fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), p.Number))
	if err != nil {
		return result, err
	}
	inline, err := pages[inlineReviewComment](ctx, s, fmt.Sprintf("%s/%d/comments", s.pulls(), p.Number))
	if err != nil {
		return result, err
	}
	result.events = make(map[assignment.EventRef]reconpolicy.ForgeSource)
	result.created = make(map[assignment.EventRef]time.Time)
	result.inventory = make([]assignment.ForgeKey, 0, len(issueComments)+len(inline))
	seen := map[assignment.ForgeKey]bool{}
	retain := func(id int64, kind assignment.ForgeKind) error {
		key := assignment.ForgeKey{Repo: k.Target.Repo, Kind: kind, ID: uint64(id)}
		if id <= 0 || seen[key] {
			return unavailable
		}
		seen[key] = true
		result.inventory = append(result.inventory, key)
		return nil
	}
	add := func(comment feedback, objectKind assignment.ForgeKind, kind reconpolicy.ForgeObjectKind, anchor string, parent int64) error {
		if comment.URL != fmt.Sprintf("%s#%s%d", s.url(p.Number), anchor, comment.ID) || comment.Created.IsZero() ||
			!comment.Updated.IsZero() && comment.Updated.Before(comment.Created) {
			return unavailable
		}
		key := assignment.ForgeKey{Repo: k.Target.Repo, Kind: objectKind, ID: uint64(comment.ID)}
		digest := reconciliationDigest("review-discussion-source", fmt.Sprintf("%x", k.ID()), fmt.Sprint(generation), p.Head, p.Base,
			string(objectKind), fmt.Sprint(comment.ID), comment.User.Login, comment.URL, comment.Created.UTC().String(),
			comment.Updated.UTC().String(), comment.Body, fmt.Sprint(parent))
		ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: k.Member, Source: assignment.SourceKey{Forge: key}}, Revision: digest}
		result.events[ref] = reconpolicy.ForgeSource{Kind: kind, Subject: executionSubject(k.Target), ObjectID: key.ID, Digest: reconpolicy.Digest(digest), Head: p.Head}
		result.created[ref] = comment.Created
		return nil
	}
	for _, comment := range issueComments {
		if err := retain(comment.ID, assignment.ForgeIssueComment); err != nil {
			return result, err
		}
		if comment.User.Login == p.Author && strings.HasPrefix(comment.Body, "/olympus review "+p.Head+"\n") {
			if err := add(comment, assignment.ForgeIssueComment, reconpolicy.IssueComment, "issuecomment-", 0); err != nil {
				return result, err
			}
		}
	}
	reviewerThreads := make(map[int64]bool)
	for _, comment := range inline {
		if err := retain(comment.ID, assignment.ForgeReply); err != nil {
			return result, err
		}
		if comment.ReplyTo == 0 && comment.User.Login == s.Reviewer && comment.Commit == p.Head &&
			comment.ID > 0 && comment.URL == fmt.Sprintf("%s#discussion_r%d", s.url(p.Number), comment.ID) {
			reviewerThreads[comment.ID] = true
		}
	}
	for _, comment := range inline {
		if comment.User.Login != p.Author || comment.Commit != p.Head || comment.ReplyTo == 0 {
			continue
		}
		if !seen[assignment.ForgeKey{Repo: k.Target.Repo, Kind: assignment.ForgeReply, ID: uint64(comment.ReplyTo)}] {
			return result, unavailable
		}
		if reviewerThreads[comment.ReplyTo] {
			if err := add(comment.feedback, assignment.ForgeReply, reconpolicy.InlineReviewReply, "discussion_r", comment.ReplyTo); err != nil {
				return result, err
			}
		}
	}
	slices.SortFunc(result.inventory, compareReviewDiscussionKey)
	return result, nil
}

func (proof reviewProof) allowsReviewDiscussion(source reconpolicy.ForgeSource, grant assignment.GrantRevision) bool {
	req, facts := proof.request, proof.facts
	req.Trigger, req.Event, req.AcceptedGrant = reconpolicy.ForgeWake, source, reconpolicy.Digest(grant)
	facts.ForgeEvent = reconpolicy.ForgeEventRead{State: reconpolicy.Verified, Source: source}
	allowed, decision := reconpolicy.Validate(proof.member, proof.grant, req, facts)
	return decision.Outcome == reconpolicy.Allowed && assignment.GrantRevision(allowed.GrantRevision()) == grant
}

func firstReviewDiscussionAttempt(row assignment.Assignment) assignment.Attempt {
	var first assignment.Attempt
	for _, a := range row.Attempts {
		if a.State != assignment.AttemptFinished ||
			a.Reservation.Generation != row.Generation || a.Reservation.Revision != row.Revision {
			continue
		}
		if first.Reservation.Attempt == 0 || a.Reservation.Attempt < first.Reservation.Attempt {
			first = a
		}
	}
	return first
}

func (r *reconciliationOwner) reconcileReviewDiscussion(ctx context.Context, s service, p Pull, token reconstore.ReadToken,
	row assignment.Assignment, proof reviewProof) (assignment.EventState, string, error) {
	// Compare with the first verified inventory for this exact revision.
	// An unrelated or historical comment is never inferred from a relay hint.
	first := firstReviewDiscussionAttempt(row)
	if first.Reservation.Attempt == 0 {
		return "", "", nil
	}
	var boundary time.Time
	if first.Review == nil || first.Review.Discussion == nil {
		var err error
		boundary, err = s.reviewDiscussionBoundary(ctx, p.Number, first)
		if err != nil || boundary.IsZero() {
			return assignment.EventPending, "review-discussion-baseline-unavailable", err
		}
	}
	observed, err := s.reviewDiscussion(ctx, row.Key, row.Generation, p)
	if err != nil {
		return assignment.EventPending, "review-discussion-unverified", err
	}
	events := make([]assignment.EventRef, 0, len(observed.events))
	var unordered bool
	for ref := range observed.events {
		if boundary.IsZero() {
			if slices.Contains(first.Review.Discussion, ref.Recipient.Source.Forge) {
				continue
			}
		} else {
			stamp := observed.created[ref]
			unordered = unordered || stamp.Equal(boundary)
			if !stamp.After(boundary) {
				continue
			}
		}
		events = append(events, ref)
	}
	slices.SortFunc(events, func(a, b assignment.EventRef) int {
		return compareReviewDiscussionKey(a.Recipient.Source.Forge, b.Recipient.Source.Forge)
	})
	var disposition assignment.EventState
	for _, event := range events {
		if !proof.allowsReviewDiscussion(observed.events[event], row.Grant) {
			continue
		}
		if prior := row.Events[event]; prior.State == assignment.EventQueued {
			disposition = assignment.EventQueued
			continue
		} else if prior.State == assignment.EventDelivered || prior.State == assignment.EventRejected {
			continue
		}
		if followupAlreadyDelivered(row, event) {
			continue
		}
		delivery := reconstore.DeliveryKey{Source: event.Recipient.Source, Revision: event.Revision}
		recipient := reconstore.Recipient{Delivery: delivery, Member: row.Key.Member, State: assignment.EventPending, Reason: "pending-review-discussion"}
		id := reconstore.ChangeID(event.ID())
		_, err := r.writer.ObserveAndFanout(ctx, id, r.epoch, reconstore.Fanout{Delivery: reconstore.Delivery{
			Delivery: delivery, Proof: event.Revision, Recipients: []assignment.MemberKey{row.Key.Member},
		}, Recipients: []reconstore.Recipient{recipient}})
		if err = r.committed(ctx, id, err); err != nil {
			return assignment.EventPending, "review-discussion-uncommitted", err
		}
		scope := executionScope(row.Key)
		sequence := token.Sequence
		if prior := row.Events[event]; prior.Sequence != 0 {
			sequence = prior.Sequence
		}
		if err := r.update(ctx, scope, assignment.Request{Authority: assignment.Authority{
			State: assignment.Allow, Assignment: row.Key, Event: event, Revision: row.Revision, Grant: row.Grant,
			Proof: event.Revision, Freshness: row.Authority.Recipient.Source.Slack,
		}, Sequence: sequence, RevisionOrder: token.Sequence, Generation: row.Generation}, token); err != nil {
			return assignment.EventPending, "review-discussion-uncommitted", err
		}
		state, _, err := r.writer.Snapshot(ctx, scope)
		if err != nil {
			return assignment.EventPending, "review-discussion-uncommitted", err
		}
		if applied := state.Assignments[row.Key].Events[event]; applied.State != assignment.EventQueued && applied.State != assignment.EventDelivered {
			return assignment.EventPending, applied.Reason, assignment.ErrHeld
		}
		disposition = assignment.EventQueued
	}
	if disposition != "" {
		return disposition, "review-discussion-queued", nil
	}
	if unordered {
		return assignment.EventPending, "review-discussion-order-unverified", nil
	}
	return "", "", nil
}

// An existing exact verdict proof may establish a boundary within GitHub.
// A late discussion snapshot or the host's attempt clock cannot establish it.
func (s service) reviewDiscussionBoundary(ctx context.Context, number int, attempt assignment.Attempt) (time.Time, error) {
	if attempt.Review == nil || attempt.Review.ReviewIDs == nil || attempt.Progress == (assignment.Digest{}) ||
		attempt.Result != assignment.TurnFinished || !sessionUUID.MatchString(attempt.Native) {
		return time.Time{}, nil
	}
	reviews, err := pages[feedback](ctx, s, fmt.Sprintf("%s/%d/reviews", s.pulls(), number))
	if err != nil {
		return time.Time{}, err
	}
	seen := map[int64]bool{}
	var boundary time.Time
	for _, review := range reviews {
		if review.ID <= 0 || seen[review.ID] {
			return time.Time{}, unavailable
		}
		seen[review.ID] = true
		if slices.Contains(attempt.Review.ReviewIDs, review.ID) || review.User.Login != s.Reviewer ||
			review.Commit != attempt.Reservation.Revision.Head || review.Submitted.IsZero() ||
			review.State != "APPROVED" && review.State != "CHANGES_REQUESTED" {
			continue
		}
		if reviewVerdictDigest(attempt.Reservation, attempt.Native, review) == attempt.Progress {
			boundary = review.Submitted
		}
	}
	return boundary, nil
}

func followupAlreadyDelivered(row assignment.Assignment, current assignment.EventRef) bool {
	if current.Recipient == row.Authority.Recipient {
		return false
	}
	for ref, event := range row.Events {
		if ref != current && ref.Recipient == current.Recipient && event.Generation == row.Generation && event.State == assignment.EventDelivered {
			return true
		}
	}
	return false
}
