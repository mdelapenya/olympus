package supervisor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"reflect"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// The lifetime lock still belongs to this turn. A continuing native turn
// settles its exact result alongside the predecessor's current wait state.
func (rt *selectedRuntime) settleNativeThread(ctx context.Context, dispatched, terminal reconstore.ThreadEffect, rec *reconstore.Recipient,
	disposition assignment.EventState, reason string, continuesWait bool,
) error {
	scope := reconstore.Scope{Records: []reconstore.RecordKey{dispatched.Key()}}
	fencesHead := terminal.Effect.State == assignment.EffectConfirmed && terminal.Native.Previous != (assignment.EffectID{})
	if fencesHead {
		scope.Members = []assignment.MemberKey{terminal.Effect.Key.Thread.Member}
	}
	var completed *reconstore.Recipient
	if rec != nil {
		exact := *rec
		exact.State, exact.Reason, exact.Proof = disposition, reason, terminal.Effect.Proof
		completed = &exact
		scope.Records = append(scope.Records, exact.Key())
	}
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchWindow)
	defer cancel()
	for tries := 0; ; tries++ {
		state, versions, err := rt.owner.writer.Snapshot(check, scope)
		if err != nil {
			return err
		}
		settled := terminal
		var predecessor reconstore.ThreadEffect
		var generation reconstore.RecordKey
		if fencesHead {
			predecessor, _ = state.Records[reconstore.ThreadEffectKey(terminal.Native.Previous)].Value.(reconstore.ThreadEffect)
		}
		if continuesWait {
			if predecessor.Native == nil {
				return assignment.ErrStale
			}
			attempt := *terminal.Native
			attempt.Withdrawn = nativeWaitWithdrawn(state, predecessor)
			if attempt.Trigger != (reconstore.NativeThreadTarget{}) && !reconstore.NativeTurnsShareWait(terminal, predecessor) {
				// A new subscription needs the source generation's anchor
				// in its compare set, even while withdrawal is only admitted.
				generation = reconstore.ThreadEffectKey(nativeWaitGeneration(state, predecessor))
				anchor, _ := state.Records[generation].Value.(reconstore.ThreadEffect)
				attempt.Withdrawn = attempt.Withdrawn || anchor.Native != nil && anchor.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{})
			}
			switch {
			case attempt.Withdrawn:
				attempt.Coverage = reconstore.NativeThreadTarget{}
			case attempt.Trigger == (reconstore.NativeThreadTarget{}):
				if !reconstore.NativeTurnsShareWait(terminal, predecessor) {
					return assignment.ErrStale
				}
				attempt.Coverage, _ = nativeWaitCoverage(state, predecessor)
			}
			settled.Native = &attempt
		}
		current := state.Records[dispatched.Key()].Value
		if reflect.DeepEqual(current, settled) && (rec == nil || state.Records[rec.Key()].Value == *completed) {
			return nil
		}
		if !reflect.DeepEqual(current, dispatched) || rec != nil && state.Records[rec.Key()].Value != *rec {
			return assignment.ErrStale
		}
		if predecessor.Native != nil {
			err = rt.settleNativeThreadHead(check, versions, settled, predecessor, completed, generation)
		} else {
			err = rt.writeSlackRole(check, versions, settled, completed)
		}
		if !errors.Is(err, reconstore.ErrConflict) || tries == 2 || check.Err() != nil {
			return err
		}
	}
}

// Bump the predecessor's version even when its value is unchanged. A
// detail read that selected the predecessor before settlement must compare
// the current head before committing a subscription change.
func (rt *selectedRuntime) settleNativeThreadHead(ctx context.Context, versions reconstore.VersionSet,
	settled, predecessor reconstore.ThreadEffect, recipient *reconstore.Recipient, generation reconstore.RecordKey,
) error {
	expected := reconstore.VersionSet{Epoch: versions.Epoch, Records: map[reconstore.RecordKey]assignment.Version{}}
	if generation != (reconstore.RecordKey{}) {
		expected.Records[generation] = versions.Records[generation]
	}
	delta := reconstore.Delta{}
	records := []reconstore.Record{settled, predecessor}
	if recipient != nil {
		records = append(records, *recipient)
	}
	for _, record := range records {
		key := record.Key()
		version := versions.Records[key]
		expected.Records[key] = version
		delta.Records = append(delta.Records, reconstore.Row{Value: record, Version: version + 1})
	}
	id := reconciliationDigest("native-thread-wait-settlement", fmt.Sprintf("%x", settled.Key().ID),
		fmt.Sprintf("%x", settled.Effect.Proof), fmt.Sprint(versions.Records[settled.Key()]))
	return rt.owner.write(ctx, id, reconstore.Expect{VersionSet: expected}, delta)
}

func nativeThreadLocalRefusalProof(effect reconstore.ThreadEffect) assignment.Digest {
	return reconciliationDigest("native-thread-local-rejection", fmt.Sprintf("%x", effect.Native.Nonce))
}

func (rt *selectedRuntime) rejectUnstartedThread(ctx context.Context, dispatched reconstore.ThreadEffect, rec *reconstore.Recipient) error {
	// Keep the consumed intent, including the GitHub trigger of a wake that
	// has no Slack recipient of its own.
	terminal := dispatched
	terminal.Effect.State = assignment.EffectCancelled
	terminal.Effect.Proof = nativeThreadLocalRefusalProof(terminal)
	return selectedNoStart(assignment.ErrHeld, rt.settleNativeThread(ctx, dispatched, terminal, rec, assignment.EventRejected, "native-local-start-refused", false))
}

func (rt *selectedRuntime) retryExpiredNativeThread(ctx context.Context, dispatched reconstore.ThreadEffect) error {
	// The gate owner knows Start was never called. Keep the intent and
	// its inbox disposition, and reserve a new nonce for a fresh release.
	pending := dispatched
	next := *dispatched.Native
	if _, err := rand.Read(next.Nonce[:]); err != nil {
		return err
	}
	pending.Native = &next
	pending.Effect.State = assignment.EffectPending
	pending.Effect.Proof = reconstore.NativeThreadExpiryProof(dispatched)
	if dispatched.Native.Trigger != (reconstore.NativeThreadTarget{}) {
		return selectedNoStart(assignment.ErrStale, rt.retryExpiredNativeWake(ctx, dispatched, pending))
	}
	return selectedNoStart(assignment.ErrStale, rt.settleNativeThread(ctx, dispatched, pending, nil, "", "", false))
}

func withdrawNativeWait(latest reconstore.ThreadEffect) reconstore.ThreadEffect {
	binding := *latest.Native
	binding.Withdrawn = true
	latest.Native = &binding
	return latest
}

func nativeWakeWithdrawalProof(latest, wake reconstore.ThreadEffect) assignment.Digest {
	return reconciliationDigest("native-thread-wake-withdrawn", fmt.Sprintf("%x", latest.Key().ID),
		fmt.Sprintf("%x", wake.Key().ID), fmt.Sprintf("%x", wake.Native.Nonce))
}

func cancelWithdrawnNativeWake(latest, wake reconstore.ThreadEffect) reconstore.ThreadEffect {
	wake.Effect.State = assignment.EffectCancelled
	wake.Effect.Proof = nativeWakeWithdrawalProof(latest, wake)
	return wake
}

// The gate owner knows Start was never called. Keep a revoked attempt
// terminal and only rotate the nonce while its subscription is still live.
func (rt *selectedRuntime) retryExpiredNativeWake(ctx context.Context, dispatched, pending reconstore.ThreadEffect) error {
	member := dispatched.Effect.Key.Thread.Member
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchWindow)
	defer cancel()
	for tries := 0; ; tries++ {
		state, versions, err := rt.owner.writer.Snapshot(check, reconstore.Scope{Members: []assignment.MemberKey{member}})
		if err != nil {
			return err
		}
		key := dispatched.Key()
		if !reflect.DeepEqual(state.Records[key].Value, dispatched) {
			return assignment.ErrStale
		}
		generation := reconstore.ThreadEffectKey(nativeWakeGeneration(state, dispatched))
		anchor, _ := state.Records[generation].Value.(reconstore.ThreadEffect)
		result := pending
		if anchor.Native == nil || anchor.Native.Withdrawn || anchor.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{}) {
			result = dispatched
			result.Effect.State = assignment.EffectCancelled
			result.Effect.Proof = nativeThreadLocalRefusalProof(dispatched)
		}
		version := versions.Records[key]
		expect := reconstore.VersionSet{Epoch: versions.Epoch, Records: map[reconstore.RecordKey]assignment.Version{
			key: version, generation: versions.Records[generation],
		}}
		change := reconciliationDigest("native-wake-expired", fmt.Sprintf("%x", key.ID), string(result.Effect.State),
			fmt.Sprint(version), fmt.Sprint(versions.Records[generation]))
		delta := reconstore.Delta{Records: []reconstore.Row{{Value: result, Version: version + 1}}}
		err = rt.owner.write(check, change, reconstore.Expect{VersionSet: expect}, delta)
		if !errors.Is(err, reconstore.ErrConflict) || tries == 2 || check.Err() != nil {
			return err
		}
	}
}

func (rt *selectedRuntime) withdrawNativeThreadWake(ctx context.Context, state reconstore.State, latest, wake reconstore.ThreadEffect, token reconstore.ReadToken) error {
	member := wake.Effect.Key.Thread.Member
	generation := nativeWaitGeneration(state, latest)
	evidence := reconstore.NativeWaitWithdrawal{Read: token, Reader: wake.Native.Trigger.Reader, Direct: true}
	if err := rt.owner.admitNativeWithdrawal(ctx, member, wake.Native.Trigger.Subject, map[assignment.EffectID]bool{generation: true}, evidence); err != nil {
		return err
	}
	return rt.owner.drainRetirements(ctx, member)
}

func (rt *selectedRuntime) finishNativeThread(ctx context.Context, p Policy, state reconstore.State, dispatched reconstore.ThreadEffect, rec *reconstore.Recipient,
	latest reconstore.ThreadEffect, st SessionStatus, nativeID, result, resume string) error {
	attempt := *dispatched.Native
	attempt.Session, attempt.Waiting = nativeID, result == "waiting"
	if attempt.Waiting && (st.PR > 0 || st.Issue > 0) {
		kind, number := assignment.PR, st.PR
		if st.Issue > 0 {
			kind, number = assignment.Issue, st.Issue
		}
		attempt.Interest = assignment.Subject{Repo: rt.config.Repositories[p.Repo], Kind: kind, Number: uint64(number)}
		if attempt.Trigger.Subject == attempt.Interest {
			attempt.Coverage = attempt.Trigger
		}
	}
	terminal := dispatched
	terminal.Native = &attempt
	terminal.Effect.State = assignment.EffectConfirmed
	terminal.Effect.Proof = reconstore.NativeThreadTerminalProof(&attempt, result, attempt.Interest)
	sharesWait := rec != nil && resume == nativeID && reconstore.NativeTurnsShareWait(terminal, latest)
	attempt.RestartsWait = sharesWait && nativeWaitWithdrawn(state, latest)
	continues := sharesWait && !attempt.RestartsWait
	forgeWait := rec == nil && attempt.Interest != (assignment.Subject{})
	settleAgainstWait := continues || forgeWait
	if err := rt.settleNativeThread(ctx, dispatched, terminal, rec, assignment.EventDelivered, "", settleAgainstWait); err != nil {
		return err
	}
	if continues || attempt.Interest == (assignment.Subject{}) || attempt.Coverage != (reconstore.NativeThreadTarget{}) {
		return nil
	}
	return rt.establishNativeThreadCoverage(ctx, p, terminal)
}

func (rt *selectedRuntime) establishNativeThreadCoverage(ctx context.Context, p Policy, terminal reconstore.ThreadEffect) error {
	check, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	attempt := *terminal.Native
	scope := reconstore.Scope{Records: []reconstore.RecordKey{terminal.Key()}}
	state, versions, err := rt.owner.writer.Snapshot(check, scope)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(state.Records[terminal.Key()].Value, terminal) {
		return nil
	}
	reader := rt.owner.repositoryReader(service{Policy: p})
	coverage, token, err := rt.readNativeThreadTarget(check, p, attempt.Interest, reader)
	switch {
	case errors.Is(err, errNativeThreadTargetIneligible):
		attempt.Interest = assignment.Subject{}
	case err != nil:
		return err // Interest is already durable for a later complete read.
	default:
		attempt.Coverage = coverage
	}
	terminal.Native = &attempt
	if err := rt.writeNativeThreadRead(check, versions, terminal, token); !errors.Is(err, reconstore.ErrConflict) {
		return err
	}
	return nil // A newer detail read or wait update already owns the decision.
}

func (rt *selectedRuntime) writeNativeThreadRead(ctx context.Context, versions reconstore.VersionSet, effect reconstore.ThreadEffect, token reconstore.ReadToken) error {
	key := effect.Key()
	delta := reconstore.Delta{Reads: []reconstore.ReadToken{token},
		Records: []reconstore.Row{{Value: effect, Version: versions.Records[key] + 1}}}
	id := reconciliationDigest("native-thread-detail", fmt.Sprintf("%x", key.ID), string(effect.Effect.State),
		token.Scope.Identity, fmt.Sprint(token.Sequence))
	return rt.owner.write(ctx, id, reconstore.Expect{VersionSet: versions}, delta)
}
