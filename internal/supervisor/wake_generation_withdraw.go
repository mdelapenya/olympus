package supervisor

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func nativeWakeGeneration(state reconstore.State, wake reconstore.ThreadEffect) assignment.EffectID {
	parent, _ := state.Records[reconstore.ThreadEffectKey(wake.Native.Previous)].Value.(reconstore.ThreadEffect)
	return nativeWaitGeneration(state, parent)
}

func nativeWaitWithdrawal(state reconstore.State, wait reconstore.ThreadEffect) reconstore.NativeWaitWithdrawal {
	anchor, _ := state.Records[reconstore.ThreadEffectKey(nativeWaitGeneration(state, wait))].Value.(reconstore.ThreadEffect)
	if anchor.Native == nil {
		return reconstore.NativeWaitWithdrawal{}
	}
	return anchor.Native.Withdrawal
}

// Admission uses the negative evidence's original read and generation. It
// does not advance the detail cursor or consume any relay recipient.
func (r *reconciliationOwner) admitNativeWithdrawal(ctx context.Context, member assignment.MemberKey, subject assignment.Subject,
	generations map[assignment.EffectID]bool, evidence reconstore.NativeWaitWithdrawal,
) error {
	if len(generations) == 0 {
		return nil
	}
	scope := reconstore.Scope{Members: []assignment.MemberKey{member}}
	for tries := 0; ; tries++ {
		state, versions, err := r.writer.Snapshot(ctx, scope)
		if err != nil {
			return err
		}
		readers := make(map[assignment.EffectID]string)
		for thread, wait := range newestNativeThreads(state, member) {
			if wait.Native.Waiting && wait.Native.Interest == subject && !threadBoundToIssue(state, thread) {
				coverage, _ := nativeWaitCoverage(state, wait)
				readers[nativeWaitGeneration(state, wait)] = coverage.Reader
			}
		}
		for _, row := range state.Records {
			if wake, ok := row.Value.(reconstore.ThreadEffect); ok && wake.Native != nil && wake.Effect.Key.Thread.Member == member &&
				wake.Native.Trigger.Subject == subject && wake.Native.Trigger.Reader != "" {
				generation := nativeWakeGeneration(state, wake)
				if readers[generation] == "" {
					readers[generation] = wake.Native.Trigger.Reader
				}
			}
		}
		for id := range generations {
			key := reconstore.ThreadEffectKey(id)
			anchor, _ := state.Records[key].Value.(reconstore.ThreadEffect)
			if anchor.Native == nil || anchor.Effect.Key.Thread.Member != member || anchor.Native.Interest != subject ||
				anchor.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{}) {
				continue
			}
			reader := readers[id]
			if reader == "" {
				reader = anchor.Native.Coverage.Reader
			}
			if reader != "" && reader != evidence.Reader {
				continue
			}
			attempt := *anchor.Native
			attempt.Withdrawal = evidence
			anchor.Native = &attempt
			version := versions.Records[key]
			expect := reconstore.VersionSet{Epoch: versions.Epoch, Records: map[reconstore.RecordKey]assignment.Version{key: version}}
			change := reconciliationDigest("native-withdrawal-admission", fmt.Sprintf("%x", id), evidence.Read.Scope.Identity,
				fmt.Sprint(evidence.Read.Sequence), fmt.Sprint(version))
			err = r.write(ctx, change, reconstore.Expect{VersionSet: expect}, reconstore.Delta{Records: []reconstore.Row{{Value: anchor, Version: version + 1}}})
			if err != nil {
				break
			}
		}
		if !errors.Is(err, reconstore.ErrConflict) || tries == 2 || ctx.Err() != nil {
			return err
		}
	}
}

// The caller owns the member's authorization gate. Every effective
// withdrawal compares the current head and cancels that generation's
// unstarted work in the same commit.
func (r *reconciliationOwner) commitNativeWithdrawal(ctx context.Context, member assignment.MemberKey, id assignment.EffectID) error {
	key := reconstore.ThreadEffectKey(id)
	for tries := 0; ; tries++ {
		state, versions, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
		if err != nil {
			return err
		}
		anchor, _ := state.Records[key].Value.(reconstore.ThreadEffect)
		if anchor.Native == nil || anchor.Native.Withdrawal == (reconstore.NativeWaitWithdrawal{}) {
			return nil
		}
		evidence := anchor.Native.Withdrawal
		token := evidence.Read
		cursorState, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{token.Scope.Key()}})
		if err != nil {
			return err
		}
		cursor, _ := cursorState.Records[token.Scope.Key()].Value.(reconstore.ScanCursor)
		current := cursor.Allocated == token.Sequence && cursorState.Metadata.Epoch == token.Epoch
		head := newestNativeThreads(state, member)[anchor.Effect.Key.Thread]
		wait := anchor
		delta := reconstore.Delta{}
		expect := reconstore.VersionSet{Epoch: versions.Epoch, Records: map[reconstore.RecordKey]assignment.Version{key: versions.Records[key]}}
		add := func(effect reconstore.ThreadEffect) {
			key := effect.Key()
			version := versions.Records[key]
			expect.Records[key] = version
			delta.Records = append(delta.Records, reconstore.Row{Value: effect, Version: version + 1})
		}
		if !anchor.Native.Withdrawn {
			add(withdrawNativeWait(anchor))
		}
		if head.Native != nil && head.Key() != key && nativeWaitGeneration(state, head) == id {
			wait = head
			if !head.Native.Withdrawn {
				add(withdrawNativeWait(head))
			}
		}
		for _, row := range state.Records {
			wake, ok := row.Value.(reconstore.ThreadEffect)
			if !ok || wake.Native == nil || wake.Effect.Key.Thread != anchor.Effect.Key.Thread ||
				wake.Effect.State != assignment.EffectPending || wake.Native.Trigger.Subject != anchor.Native.Interest ||
				wake.Native.Trigger.Reader != evidence.Reader || nativeWakeGeneration(state, wake) != id {
				continue
			}
			observation := wake.Native.Observation
			if current && !evidence.Direct && (observation == (reconstore.ReadToken{}) ||
				observation.Scope == token.Scope && observation.Epoch == token.Epoch && observation.Sequence < token.Sequence) {
				attempt := *wake.Native
				attempt.Cancellation = reconstore.NativeWakeCancellation{Read: token}
				wake.Native = &attempt
				wake.Effect.State = assignment.EffectCancelled
				wake.Effect.Proof = reconstore.NativeWakeCancellationProof(wake)
				delta.Reads = []reconstore.ReadToken{token}
				add(wake)
				continue
			}
			provingWait := wait
			if !evidence.Direct {
				provingWait = anchor
			}
			add(cancelWithdrawnNativeWake(provingWait, wake))
		}
		if len(delta.Records) == 0 {
			return nil
		}
		changed := make([]string, 0, len(delta.Records))
		for _, row := range delta.Records {
			effect := row.Value.(reconstore.ThreadEffect)
			changed = append(changed, fmt.Sprintf("%x:%d:%x", effect.Key().ID, row.Version, effect.Effect.Proof))
		}
		slices.Sort(changed)
		change := reconciliationDigest(append([]string{"native-withdrawal-application", fmt.Sprintf("%x", id),
			fmt.Sprint(state.Metadata.Epoch)}, changed...)...)
		err = r.write(ctx, change, reconstore.Expect{VersionSet: expect}, delta)
		if !errors.Is(err, reconstore.ErrConflict) || tries == 2 || ctx.Err() != nil {
			return err
		}
	}
}

func (r *reconciliationOwner) reconcileNativeWithdrawal(ctx context.Context, state reconstore.State, member assignment.MemberKey,
	subject assignment.Subject, token reconstore.ReadToken, reader string, capture nativeDetailCapture,
	waiting []reconstore.ThreadEffect, candidates []reconstore.Recipient, results nativeWakeResults,
) (nativeWakeResults, error) {
	generations := make(map[assignment.EffectID]bool, len(capture.generations))
	for id := range capture.generations {
		generations[id] = true
	}
	for id := range capture.pending {
		wake, _ := state.Records[reconstore.ThreadEffectKey(id)].Value.(reconstore.ThreadEffect)
		if wake.Native != nil && wake.Native.Trigger.Reader == reader {
			generations[nativeWakeGeneration(state, wake)] = true
		}
	}
	if err := r.admitNativeWithdrawal(ctx, member, subject, generations, reconstore.NativeWaitWithdrawal{Read: token, Reader: reader}); err != nil {
		return nil, err
	}
	if len(generations) != 0 {
		if err := r.drainRetirements(ctx, member); err != nil {
			return nil, err
		}
	}
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return nil, err
	}
	uncertain := false
	for _, wait := range waiting {
		anchor, _ := state.Records[reconstore.ThreadEffectKey(nativeWaitGeneration(state, wait))].Value.(reconstore.ThreadEffect)
		if anchor.Native == nil || !anchor.Native.Withdrawn || anchor.Native.Withdrawal.Reader != reader {
			uncertain = true
			break
		}
	}
	for _, row := range state.Records {
		if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Native != nil && unresolvedThreadEffect(effect) &&
			effect.Native.Trigger.Subject == subject && generations[nativeWakeGeneration(state, effect)] {
			uncertain = true
			break
		}
	}
	for _, candidate := range candidates {
		current, ok := state.Records[candidate.Key()].Value.(reconstore.Recipient)
		if !ok || terminalRelayRecipient(current) {
			continue
		}
		key := (reconstore.NativeWake{Delivery: current.Delivery, Member: member}).Key()
		if binding, ok := state.Records[key].Value.(reconstore.NativeWake); ok {
			results[current.Key()] = nativeWakeResult{state: assignment.EventPending, exact: true}
			if binding.Target.Reader == reader && binding.Read.Scope == token.Scope && binding.Read.Epoch == token.Epoch {
				results[current.Key()] = nativeWakeApplication(state, binding)
			}
			continue
		}
		if result := results[current.Key()]; result.state == assignment.EventPending {
			continue
		}
		if len(waiting) != 0 && !uncertain {
			results[current.Key()] = nativeWakeResult{state: assignment.EventRejected}
		} else if uncertain {
			results[current.Key()] = nativeWakeResult{state: assignment.EventPending}
		}
	}
	return results, nil
}
