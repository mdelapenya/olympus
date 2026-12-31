package reconstore

import (
	"reflect"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func validAssignment(a assignment.Assignment, installation string) bool {
	if !a.Key.Valid() || !validMember(a.Key.Member, installation) || a.Version == 0 ||
		(a.Retired || a.Generation == 0) && a.Subscription {
		return false
	}
	if a.Generation > 0 && (a.Grant == (assignment.GrantRevision{}) || !a.Authority.Valid() ||
		a.Authority.Recipient.Member != a.Key.Member || a.Events[a.Authority].Ref != a.Authority) {
		return false
	}
	if a.Parent != (assignment.PlanParent{}) && !validPlanLink(a.Parent.Assignment, a.Key, a.Parent.Generation) ||
		!validLinkedSource(a.Key, a.Authority, a.SlackAuthority) ||
		a.SlackAuthority != (assignment.EventRef{}) && a.Parent == (assignment.PlanParent{}) {
		return false
	}
	for ref, event := range a.Events {
		if !ref.Valid() || ref.Recipient.Member != a.Key.Member || ref != event.Ref || event.Sequence == 0 ||
			event.Generation > a.Generation {
			return false
		}
		switch event.State {
		case assignment.EventPending, assignment.EventRejected, assignment.EventQueued, assignment.EventDelivered:
		default:
			return false
		}
	}
	for id, attempt := range a.Attempts {
		r := attempt.Reservation
		if id != r.LaunchID() || r.Assignment != a.Key || r.Generation == 0 || r.Generation > a.Generation ||
			r.Version == 0 || r.Version >= a.Version || len(r.Events) == 0 ||
			!validLinkedSource(a.Key, r.Source, r.SlackAuthority) ||
			attempt.RetiredUncertain != (assignment.Digest{}) &&
				(attempt.State != assignment.AttemptAmbiguous || attempt.Reason != assignment.RetiredUncertainReason) {
			return false
		}
		for _, event := range r.Events {
			if a.Events[event].Ref != event || !event.Valid() {
				return false
			}
		}
	}
	for id, effect := range a.Effects {
		if id != effect.Key.ID() || effect.Key.Assignment != a.Key || effect.Key.Thread != (assignment.ThreadKey{}) ||
			effect.Key.Generation == 0 || effect.Key.Generation > a.Generation || !validEffect(effect, installation) {
			return false
		}
	}
	for id, protection := range a.Protections {
		if id == (assignment.Digest{}) || protection.Generation > a.Generation || protection.Proof == (assignment.Digest{}) {
			return false
		}
	}
	for generation, link := range a.PlanLinks {
		if generation == 0 || generation > a.Generation || a.Key.Role != assignment.Reviewer ||
			a.Key.Phase != assignment.Plan || link.Approval == (assignment.Digest{}) || link.Proposal == (assignment.Digest{}) ||
			link.Base == "" || link.Sequence == 0 ||
			link.Invalidation != (assignment.Digest{}) && link.WaitingReason != "plan-approval-withdrawn" ||
			link.Event != (assignment.EventRef{}) && (!link.Event.Valid() || link.Event.Recipient.Member != link.Child.Member ||
				link.Event.Recipient.Source.Forge.Kind != assignment.ForgeIssueComment || link.Event.Recipient.Source.Forge.Repo != a.Key.Target.Repo) {
			return false
		}
		if link.Child == (assignment.AssignmentKey{}) {
			if link.ChildGeneration != 0 || link.WaitingReason == "" {
				return false
			}
		} else if !validPlanLink(a.Key, link.Child, generation) {
			return false
		}
	}
	return true
}

func validLinkedSource(k assignment.AssignmentKey, event, slack assignment.EventRef) bool {
	if slack == (assignment.EventRef{}) {
		return true
	}
	forge := event.Recipient.Source.Forge
	return slack.Valid() && slack.Recipient.Member == k.Member && slack.Recipient.Source.Slack.Valid() &&
		event.Valid() && event.Recipient.Member == k.Member && forge.Kind == assignment.ForgeIssueComment && forge.Repo == k.Target.Repo
}

func validPlanLink(parent, child assignment.AssignmentKey, generation assignment.Generation) bool {
	return parent.Valid() && child.Valid() && parent.Role == assignment.Reviewer && parent.Phase == assignment.Plan &&
		child.Role == assignment.Author && child.Phase == assignment.Implementation && parent.Target == child.Target &&
		parent.Member.Installation == child.Member.Installation && parent.Member != child.Member && generation > 0
}

func validFence(f assignment.Fence, installation string) bool {
	if !f.Key.Valid() || !validMember(f.Key.Member, installation) || f.Version == 0 ||
		uint64(len(f.Barriers)) != f.Epoch {
		return false
	}
	for id, observation := range f.Observations {
		if observation.Key != id || observation.Scope != f.Key || !validFact(observation) {
			return false
		}
		for _, previous := range observation.Reconciles {
			if fact, ok := f.Observations[previous]; !ok || fact.OrderDomain == observation.OrderDomain {
				return false
			}
		}
	}
	epochs := map[uint64]bool{}
	for id, barrier := range f.Barriers {
		observation, observed := f.Observations[id]
		if !observed || observation.Status == assignment.Present || barrier.Epoch == 0 ||
			barrier.Epoch > f.Epoch || epochs[barrier.Epoch] {
			return false
		}
		epochs[barrier.Epoch] = true
		if cutoff := barrier.Cutoff; cutoff != (assignment.Cutoff{}) {
			stamp, err := assignment.ParseSlackStamp(cutoff.Upper.Raw)
			if cutoff.Scope != f.Key || cutoff.Barrier != id || cutoff.Epoch != barrier.Epoch ||
				cutoff.Workspace == "" || cutoff.Issuer == "" || cutoff.Proof == (assignment.Digest{}) ||
				err != nil || stamp != cutoff.Upper {
				return false
			}
		}
	}
	return true
}

func validFact(fact assignment.Observation) bool {
	if fact.Order == 0 || fact.OrderDomain == "" || fact.Proof == (assignment.Digest{}) ||
		fact.Key.Stream == "" || fact.Key.Sequence == 0 {
		return false
	}
	return fact.Status == assignment.Present || fact.Status == assignment.Removed || fact.Status == assignment.Closed
}

func assignmentAdvance(old, next assignment.Assignment) bool {
	if next.Generation < old.Generation || next.Generation-old.Generation > 1 ||
		old.Generation != 0 && next.Generation > old.Generation && !old.Retired ||
		old.Retired && next.Generation == old.Generation && !next.Retired {
		return false
	}
	for id, prior := range old.Effects {
		if effect, exists := next.Effects[id]; !exists || prior.Payload != effect.Payload ||
			!validEffectAdvance(prior, effect) {
			return false
		}
	}
	for id, attempt := range old.Attempts {
		updated, exists := next.Attempts[id]
		if !exists || !reflect.DeepEqual(attempt.Reservation, updated.Reservation) ||
			attempt.Superseded && !updated.Superseded ||
			attempt.RetiredUncertain != (assignment.Digest{}) && attempt.RetiredUncertain != updated.RetiredUncertain {
			return false
		}
		if attempt.Review != nil && (updated.Review == nil ||
			!reflect.DeepEqual(attempt.Review.ReviewIDs, updated.Review.ReviewIDs) ||
			!reflect.DeepEqual(attempt.Review.Discussion, updated.Review.Discussion) ||
			!attempt.Review.Started.IsZero() && !attempt.Review.Started.Equal(updated.Review.Started) ||
			attempt.Review.VerdictResolution != (assignment.Digest{}) &&
				attempt.Review.VerdictResolution != updated.Review.VerdictResolution) {
			return false
		}
		for state, proof := range attempt.Evidence {
			if updated.Evidence[state] != proof {
				return false
			}
		}
	}
	for id, event := range old.Events {
		if updated, exists := next.Events[id]; !exists || updated.Sequence != event.Sequence ||
			event.State == assignment.EventDelivered && (updated.State != event.State || updated.Receipt != event.Receipt) {
			return false
		}
	}
	for id, link := range old.PlanLinks {
		updated, exists := next.PlanLinks[id]
		if !exists || updated.Sequence < link.Sequence || link.Child != (assignment.AssignmentKey{}) && updated.Child != link.Child ||
			link.ChildGeneration > 0 && updated.ChildGeneration != link.ChildGeneration {
			return false
		}
	}
	for id, p := range old.Protections {
		n, exists := next.Protections[id]
		if !exists || p.Kind != n.Kind || p.Generation != n.Generation || p.Proof != n.Proof ||
			p.Resolution != (assignment.Digest{}) && p.Resolution != n.Resolution {
			return false
		}
	}
	return true
}

func fenceAdvance(old, next assignment.Fence) bool {
	if next.Epoch < old.Epoch {
		return false
	}
	for id, prior := range old.Observations {
		updated, exists := next.Observations[id]
		if !exists || !reflect.DeepEqual(prior, updated) {
			return false
		}
	}
	for id, prior := range old.Barriers {
		updated, exists := next.Barriers[id]
		if !exists || prior.Epoch != updated.Epoch || prior.Cutoff != (assignment.Cutoff{}) && prior.Cutoff != updated.Cutoff {
			return false
		}
	}
	return true
}

func validEffectAdvance(prior, next assignment.Effect) bool {
	if !reflect.DeepEqual(prior.EffectIntent, next.EffectIntent) ||
		prior.Authority != next.Authority || prior.Binding != next.Binding {
		return false
	}
	if prior.State == next.State {
		return prior.Proof == next.Proof
	}
	switch prior.State {
	case assignment.EffectPending:
		return next.State == assignment.EffectDispatched || next.State == assignment.EffectCancelled
	case assignment.EffectDispatched:
		return next.State == assignment.EffectAmbiguous || next.State == assignment.EffectConfirmed
	case assignment.EffectAmbiguous:
		return next.State == assignment.EffectConfirmed
	default:
		return false
	}
}

func recordsAdvance(prior, next Record, pendingReads map[ScanScope]ReadToken) bool {
	switch previous := prior.(type) {
	case Delivery, WorkAck, Audit, NativeWake:
		return false
	case Inhibitor:
		updated := next.(Inhibitor)
		if len(updated.Entries) < len(previous.Entries) {
			return false
		}
		for i, entry := range previous.Entries {
			newEntry := updated.Entries[i]
			if !reflect.DeepEqual(entry.Observation, newEntry.Observation) || entry.Applied && !newEntry.Applied {
				return false
			}
		}
	case Recipient:
		updated := next.(Recipient)
		if previous.State == assignment.EventDelivered || previous.State == assignment.EventRejected {
			return previous == updated
		}
	case ThreadEffect:
		updated := next.(ThreadEffect)
		localRefusal := previous.Native != nil && previous.Effect.State == assignment.EffectDispatched &&
			updated.Effect.State == assignment.EffectCancelled
		localRetry := previous.Native != nil && updated.Native != nil && previous.Effect.State == assignment.EffectDispatched &&
			updated.Effect.State == assignment.EffectPending && updated.Effect.Proof == NativeThreadExpiryProof(previous) &&
			updated.Native.Nonce != previous.Native.Nonce
		advance := updated.Effect
		if localRetry || localRefusal {
			advance.State, advance.Proof = previous.Effect.State, previous.Effect.Proof
		}
		if !validEffectAdvance(previous.Effect, advance) || (previous.Native == nil) != (updated.Native == nil) {
			return false
		}
		if previous.Native == nil {
			return true
		}
		priorBinding, nextBinding := *previous.Native, *updated.Native
		if localRetry {
			nextBinding.Nonce = priorBinding.Nonce
		}
		if previous.Effect.State == assignment.EffectPending && updated.Effect.State == assignment.EffectCancelled {
			nextBinding.Cancellation = priorBinding.Cancellation
		}
		// Dispatch can bind a pending turn to a newer confirmed predecessor
		// without changing the intent, trigger or exact attempt nonce.
		if previous.Effect.State == assignment.EffectPending && updated.Effect.State == assignment.EffectDispatched &&
			priorBinding.Order > 0 && nextBinding.Order > priorBinding.Order &&
			nextBinding.Previous != priorBinding.Previous {
			nextBinding.Order, nextBinding.Previous = priorBinding.Order, priorBinding.Previous
		}
		// Only the confirmed terminal state may acquire a session and
		// wait disposition. The enrolled lineage cannot be replaced.
		if updated.Effect.State == assignment.EffectConfirmed && previous.Effect.State != assignment.EffectConfirmed {
			nextBinding.Session, nextBinding.Waiting = "", false
			nextBinding.Withdrawn, nextBinding.RestartsWait = false, false
			nextBinding.Interest, nextBinding.Coverage = assignment.Subject{}, NativeThreadTarget{}
		} else if previous.Effect.State == assignment.EffectConfirmed {
			if priorBinding.Withdrawal == (NativeWaitWithdrawal{}) && nextBinding.Withdrawal != (NativeWaitWithdrawal{}) {
				nextBinding.Withdrawal = priorBinding.Withdrawal
				return priorBinding == nextBinding
			}
			// A pending marker can acquire its first verified coverage once.
			if priorBinding.Coverage == (NativeThreadTarget{}) && !priorBinding.Withdrawn {
				nextBinding.Coverage = NativeThreadTarget{}
				// Positive disqualification can clear a provisional marker
				// before it has acquired coverage.
				if updated.Native.Coverage == (NativeThreadTarget{}) && !nextBinding.Withdrawn &&
					nextBinding.Interest == (assignment.Subject{}) {
					nextBinding.Interest = priorBinding.Interest
				}
			}
			if !priorBinding.Withdrawn {
				nextBinding.Withdrawn = false
			}
		}
		return priorBinding == nextBinding
	case ScanCursor:
		updated := next.(ScanCursor)
		token := pendingReads[previous.Scope]
		return updated.Allocated == previous.Allocated && token.Sequence == updated.Allocated &&
			updated.Covered >= previous.Covered &&
			(updated.Covered != previous.Covered || updated.Checkpoint == previous.Checkpoint)
	case ApplicationCursor:
		updated := next.(ApplicationCursor)
		return updated.Covered > previous.Covered || updated == previous
	}
	return true
}

func orderMembers(members []assignment.MemberKey) []assignment.MemberKey {
	members = slices.Clone(members)
	slices.SortFunc(members, func(a, b assignment.MemberKey) int {
		if a.Member < b.Member {
			return -1
		}
		if a.Member > b.Member {
			return 1
		}
		return 0
	})
	return members
}
