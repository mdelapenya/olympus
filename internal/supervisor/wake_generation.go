package supervisor

import (
	"crypto/rand"
	"fmt"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const legacyNativeWakeReason = "pending-native-thread-discussion"

type nativeWakeResult struct {
	state assignment.EventState
	exact bool
	proof assignment.Digest
}

type nativeWakeResults map[reconstore.RecordKey]nativeWakeResult

type nativeWakeProposal struct {
	wait   reconstore.RecordKey
	effect reconstore.ThreadEffect
}

// Future work comes from the current waiting turn. A completed effect is
// insufficient to assign an obligation to a newly captured hint.
func observeNativeWait(state reconstore.State, wait reconstore.ThreadEffect, target reconstore.NativeThreadTarget, reader string, token reconstore.ReadToken,
	add func(reconstore.Record), proposed *[]nativeWakeProposal,
) (assignment.EffectID, bool, bool, error) {
	if nativeWaitWithdrawal(state, wait) != (reconstore.NativeWaitWithdrawal{}) {
		return assignment.EffectID{}, true, false, nil
	}
	coverage, forgeApplied := nativeWaitCoverage(state, wait)
	if coverage != (reconstore.NativeThreadTarget{}) && coverage.Reader != reader {
		return assignment.EffectID{}, true, false, nil
	}
	thread := wait.Effect.Key.Thread
	var predecessors map[assignment.EffectID]bool
	if coverage == (reconstore.NativeThreadTarget{}) {
		predecessors = make(map[assignment.EffectID]bool)
		for parent := wait; parent.Native != nil; parent = inheritedNativeWait(state, parent) {
			predecessors[parent.Effect.Key.ID()] = true
		}
	}
	var unresolved, pending bool
	for _, row := range state.Records {
		effect, ok := row.Value.(reconstore.ThreadEffect)
		if !ok || effect.Native == nil || effect.Effect.Key.Thread != thread {
			continue
		}
		if effect.Native.Trigger.Subject == wait.Native.Interest {
			unresolved = unresolved || unresolvedThreadEffect(effect)
			pending = pending || effect.Effect.State == assignment.EffectPending &&
				predecessors[effect.Native.Previous]
		}
	}
	current := *wait.Native
	if coverage == (reconstore.NativeThreadTarget{}) {
		if unresolved || pending {
			return assignment.EffectID{}, true, false, nil
		}
		current.Coverage = target
		wait.Native = &current
		add(wait)
		return assignment.EffectID{}, false, true, nil
	}
	if coverage.Discussion == target.Discussion {
		return assignment.EffectID{}, unresolved, !forgeApplied, nil
	}
	if current.Order == ^uint64(0) {
		return assignment.EffectID{}, true, false, assignment.ErrHeld
	}
	if existing := nativeThreadObservedWake(state, wait, target); existing.Native != nil {
		if existing.Effect.State == assignment.EffectPending || unresolvedThreadEffect(existing) {
			return existing.Effect.Key.ID(), false, false, nil
		}
		return assignment.EffectID{}, false, false, nil
	}
	if unresolved {
		return assignment.EffectID{}, true, false, nil
	}
	wake := nativeThreadWake(wait, target, token)
	if _, err := rand.Read(wake.Native.Nonce[:]); err != nil {
		return assignment.EffectID{}, true, false, err
	}
	*proposed = append(*proposed, nativeWakeProposal{wait: wait.Key(), effect: wake})
	return wake.Effect.Key.ID(), false, false, nil
}

func retireObsoleteNativeWakes(state reconstore.State, latest map[assignment.ThreadKey]reconstore.ThreadEffect, member assignment.MemberKey,
	subject assignment.Subject, reader string, token reconstore.ReadToken, target reconstore.NativeThreadTarget, pending map[assignment.EffectID]bool, add func(reconstore.Record),
) {
	for _, row := range state.Records {
		wake, ok := row.Value.(reconstore.ThreadEffect)
		if !ok || wake.Native == nil || wake.Effect.Key.Thread.Member != member || wake.Effect.State != assignment.EffectPending ||
			wake.Native.Trigger.Subject != subject || wake.Native.Trigger.Reader != reader || !pending[wake.Effect.Key.ID()] {
			continue
		}
		observation := wake.Native.Observation
		if observation != (reconstore.ReadToken{}) &&
			(observation.Scope != token.Scope || observation.Epoch != token.Epoch || observation.Sequence >= token.Sequence) {
			continue
		}
		evidence := reconstore.NativeWakeCancellation{Read: token, Observed: target}
		if target == wake.Native.Trigger {
			evidence.Successor = nativeWakeEndingSuccessor(state, latest[wake.Effect.Key.Thread], wake)
			if evidence.Successor == (assignment.EffectID{}) {
				continue
			}
		}
		attempt := *wake.Native
		attempt.Cancellation = evidence
		wake.Native = &attempt
		wake.Effect.State = assignment.EffectCancelled
		wake.Effect.Proof = reconstore.NativeWakeCancellationProof(wake)
		add(wake)
	}
}

func nativeWakeEndingSuccessor(state reconstore.State, latest, wake reconstore.ThreadEffect) assignment.EffectID {
	for latest.Native != nil && latest.Native.Order >= wake.Native.Order {
		if reconstore.NativeTurnEndsWake(latest, wake) {
			return latest.Effect.Key.ID()
		}
		prior, ok := state.Records[reconstore.ThreadEffectKey(latest.Native.Previous)].Value.(reconstore.ThreadEffect)
		if !ok || prior.Native == nil || prior.Effect.State != assignment.EffectConfirmed ||
			prior.Effect.Key.Thread != latest.Effect.Key.Thread || prior.Native.Order >= latest.Native.Order {
			break
		}
		latest = prior
	}
	return assignment.EffectID{}
}

func nativeWakeApplication(state reconstore.State, binding reconstore.NativeWake) nativeWakeResult {
	disposition := assignment.EventDelivered
	held := nativeWakeResult{state: assignment.EventPending, exact: true}
	evidence := []string{"exact-native-wake-outcome", fmt.Sprintf("%x", binding.Key().ID)}
	for _, id := range binding.Effects {
		wake, ok := state.Records[reconstore.ThreadEffectKey(id)].Value.(reconstore.ThreadEffect)
		if !ok || wake.Native == nil || wake.Native.Trigger != binding.Target || wake.Effect.Key.Thread.Member != binding.Member {
			return held
		}
		evidence = append(evidence, fmt.Sprintf("%x", id), string(wake.Effect.State), fmt.Sprintf("%x", wake.Effect.Proof))
		switch wake.Effect.State {
		case assignment.EffectConfirmed:
		case assignment.EffectCancelled:
			if !provedNativeWakeCancellation(state, wake) {
				return held
			}
			disposition = mergeNativeThreadDisposition(disposition, assignment.EventRejected)
		case assignment.EffectPending:
			disposition = mergeNativeThreadDisposition(disposition, assignment.EventQueued)
		default:
			return held
		}
	}
	outcome := nativeWakeResult{state: disposition, exact: true}
	if disposition == assignment.EventDelivered || disposition == assignment.EventRejected {
		outcome.proof = reconciliationDigest(evidence...)
	}
	return outcome
}

func provedNativeWakeCancellation(state reconstore.State, wake reconstore.ThreadEffect) bool {
	if cancellation := wake.Native.Cancellation; cancellation != (reconstore.NativeWakeCancellation{}) {
		if cancellation.Successor != (assignment.EffectID{}) {
			successor, ok := state.Records[reconstore.ThreadEffectKey(cancellation.Successor)].Value.(reconstore.ThreadEffect)
			if !ok || !reconstore.NativeTurnEndsWake(successor, wake) {
				return false
			}
		}
		return wake.Effect.Proof == reconstore.NativeWakeCancellationProof(wake)
	}
	if wake.Effect.Proof == nativeThreadLocalRefusalProof(wake) {
		return true
	}
	// The withdrawing turn may differ from the original predecessor or the
	// current head. Only the exact retained turn can validate its proof.
	for _, row := range state.Records {
		wait, ok := row.Value.(reconstore.ThreadEffect)
		if ok && wait.Native != nil && wait.Effect.State == assignment.EffectConfirmed &&
			wait.Effect.Key.Thread == wake.Effect.Key.Thread && wait.Native.Withdrawn &&
			wait.Native.Interest == wake.Native.Trigger.Subject && wake.Effect.Proof == nativeWakeWithdrawalProof(wait, wake) {
			coverage, _ := nativeWaitCoverage(state, wait)
			return coverage.Reader == wake.Native.Trigger.Reader || wait.Native.Withdrawal.Reader == wake.Native.Trigger.Reader
		}
	}
	return false
}
