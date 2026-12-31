package supervisor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func threadLaunchID(effect reconstore.ThreadEffect) assignment.LaunchID {
	return assignment.LaunchID(reconciliationDigest("native-thread-launch", fmt.Sprintf("%x", effect.Key().ID), fmt.Sprintf("%x", effect.Native.Nonce)))
}

func threadExecutionBinding(effect reconstore.ThreadEffect) assignment.Digest {
	native := effect.Native
	return reconciliationDigest("native-thread-launch-binding", fmt.Sprintf("%x", threadLaunchID(effect)), native.Sandbox,
		native.Boot, native.Runtime, fmt.Sprintf("%x", native.Lineage), fmt.Sprintf("%x", effect.Effect.Payload))
}

func pendingThreadLaunchProof(effect reconstore.ThreadEffect) assignment.Digest {
	return reconciliationDigest("operator-thread-pre-dispatch", fmt.Sprintf("%x", threadExecutionBinding(effect)))
}

func (r *reconciliationOwner) resolveThreadLaunch(ctx context.Context, dir string, pin runtimeMemberPin, q launchResolutionRequest, body assignment.Digest) error {
	if !q.valid() || q.Thread == nil || body == (assignment.Digest{}) || dir == "" || q.Epoch != r.epoch ||
		r.memberDirectory == nil || r.memberDirectory(q.member()) != dir || q.Thread.Workspace != pin.Workspace || q.Thread.Channel != pin.Channel {
		return assignment.ErrStale
	}
	lock, err := sessionLock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	gate, err := authorizationGate(ctx, dir)
	if err != nil {
		return err
	}
	defer gate.Close()
	ctx, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	id := assignment.LaunchID(parseLaunchResolutionDigest(q.Launch))
	audit := reconstore.Audit{Member: q.member(), ID: parseLaunchResolutionDigest(q.ID), Action: string(q.Action), Launch: id,
		Evidence: parseLaunchResolutionDigest(q.Evidence), LaunchResolution: reconstore.OperatorLaunchAudit{
			Thread: *q.Thread, Epoch: q.Epoch, UID: launchOperatorUID(), Version: q.Version,
			Request: body, Binding: parseLaunchResolutionDigest(q.Binding),
		}}
	change := reconstore.ChangeID(reconciliationDigest("operator-launch-resolution", fmt.Sprint(q.Epoch), q.ID))
	if done, err := r.launchResolutionReceipt(ctx, change, audit); done || err != nil {
		return err
	}
	scope := reconstore.Scope{Members: []assignment.MemberKey{q.member()}, Records: []reconstore.RecordKey{audit.Key()}}
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	if versions.Epoch != q.Epoch {
		return assignment.ErrStale
	}
	var records []reconstore.Row
	found := false
	for _, row := range state.Records {
		effect, ok := row.Value.(reconstore.ThreadEffect)
		if !ok || effect.Native == nil || effect.Effect.Key.Thread != *q.Thread || threadLaunchID(effect) != id {
			continue
		}
		if found || effect.Native.Sandbox != pin.Sandbox || effect.Native.Runtime != pin.Runtime || effect.Native.Boot != q.Boot ||
			threadExecutionBinding(effect) != audit.LaunchResolution.Binding || row.Version != q.Version {
			return assignment.ErrStale
		}
		found = true
		records, err = resolveThreadLaunchEvidence(state, effect, row.Version, q.Action, audit.Evidence)
		if err != nil {
			return err
		}
	}
	if !found {
		return assignment.ErrStale
	}
	versions.Records[audit.Key()] = 0
	records = append(records, reconstore.Row{Value: audit, Version: 1})
	_, err = r.writer.Apply(ctx, change, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Records: records})
	if !errors.Is(err, reconstore.ErrUnknownCommit) {
		return err
	}
	check, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	done, readErr := r.launchResolutionReceipt(check, change, audit)
	if done && readErr == nil {
		return nil
	}
	return errors.Join(err, readErr)
}

// Native thread execution stores dispatch before Start and a trusted terminal
// stream once it is available. Dispatch has no positive guest outcome.
func resolveThreadLaunchEvidence(state reconstore.State, effect reconstore.ThreadEffect, version assignment.Version,
	action assignment.LaunchRecoveryAction, proof assignment.Digest) ([]reconstore.Row, error) {
	switch action {
	case assignment.RecordLaunchStarted, assignment.RecordLaunchFinished:
		if effect.Effect.State == assignment.EffectConfirmed && effect.Effect.Proof == proof && sessionUUID.MatchString(effect.Native.Session) {
			return nil, nil
		}
	case assignment.RetireLaunchUncertain:
		if effect.Effect.Proof != proof {
			break
		}
		switch effect.Effect.State {
		case assignment.EffectDispatched:
			effect.Effect.State = assignment.EffectAmbiguous
			return []reconstore.Row{{Value: effect, Version: version + 1}}, nil
		case assignment.EffectAmbiguous:
			return nil, nil
		}
	case assignment.ConfirmLaunchNotStarted:
		if effect.Effect.State == assignment.EffectCancelled && effect.Effect.Proof == proof {
			return nil, nil
		}
		if effect.Effect.State != assignment.EffectPending || proof != pendingThreadLaunchProof(effect) {
			break
		}
		row := state.Records[assignmentRecipient(effect.Effect.Authority).Key()]
		rec, ok := row.Value.(reconstore.Recipient)
		if !ok || rec.State != assignment.EventQueued && rec.State != assignment.EventPending {
			return nil, assignment.ErrStale
		}
		effect.Effect.State, effect.Effect.Proof = assignment.EffectCancelled, proof
		rec.State, rec.Reason, rec.Proof = assignment.EventRejected, "operator-confirmed-no-start", proof
		return []reconstore.Row{{Value: effect, Version: version + 1}, {Value: rec, Version: row.Version + 1}}, nil
	}
	return nil, errLaunchEvidence
}
