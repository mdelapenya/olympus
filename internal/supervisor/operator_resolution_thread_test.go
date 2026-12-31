package supervisor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func seedOperatorThread(t *testing.T, writer reconstore.Writer, member assignment.MemberKey, pin runtimeMemberPin,
	until assignment.EffectState) (reconstore.ThreadEffect, reconstore.Recipient) {
	t.Helper()
	ctx := t.Context()
	thread := assignment.ThreadKey{Member: member, Workspace: pin.Workspace, Channel: pin.Channel, Root: "100.1"}
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: member, Source: assignment.SourceKey{
		Slack: assignment.SlackKey{Workspace: thread.Workspace, Channel: thread.Channel, RootTS: thread.Root, MessageTS: "102.1"},
	}}, Revision: assignment.Digest{3}}
	rec := assignmentRecipient(ref)
	rec.State = assignment.EventQueued
	state, _, err := writer.Snapshot(ctx, reconstore.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	delivery := reconstore.Delivery{Delivery: rec.Delivery, Recipients: []assignment.MemberKey{member}, Proof: ref.Revision}
	if _, err := writer.ObserveAndFanout(ctx, reconstore.ChangeID{5}, state.Metadata.Epoch, reconstore.Fanout{Delivery: delivery, Recipients: []reconstore.Recipient{rec}}); err != nil {
		t.Fatal(err)
	}
	effectKey := assignment.EffectKey{Thread: thread, Events: []assignment.EventRef{ref}, Action: reconstore.NativeThreadAction,
		Destination: assignment.Destination{Provider: "slack", Target: thread.Root, Member: member}}
	effect := reconstore.ThreadEffect{
		Effect: assignment.Effect{State: assignment.EffectPending, Authority: ref, EffectIntent: assignment.EffectIntent{Key: effectKey, Payload: assignment.Digest{2}}},
		Native: &reconstore.NativeThreadAttempt{Sandbox: pin.Sandbox, Boot: nativeID, Runtime: pin.Runtime, Lineage: assignment.Digest{7}, Nonce: assignment.Digest{8}},
	}
	for i, phase := range []assignment.EffectState{assignment.EffectPending, assignment.EffectDispatched, assignment.EffectConfirmed} {
		_, versions, err := writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}, Records: []reconstore.RecordKey{effect.Key()}})
		if err != nil {
			t.Fatal(err)
		}
		effect.Effect.State = phase
		if phase != assignment.EffectPending {
			effect.Effect.Proof = assignment.Digest{byte(i + 10)}
		}
		var records []reconstore.Row
		if phase == assignment.EffectConfirmed {
			native := *effect.Native
			native.Session = nativeID
			effect.Native = &native
			rec.State, rec.Proof = assignment.EventDelivered, effect.Effect.Proof
			records = append(records, reconstore.Row{Value: rec, Version: versions.Records[rec.Key()] + 1})
		}
		records = append(records, reconstore.Row{Value: effect, Version: versions.Records[effect.Key()] + 1})
		if _, err := writer.Apply(ctx, reconstore.ChangeID{byte(i + 15)}, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Records: records}); err != nil {
			t.Fatal(err)
		}
		if phase == until {
			return effect, rec
		}
	}
	t.Fatal("unsupported fixture phase")
	return effect, rec
}

func threadOperatorRequest(state reconstore.State, effect reconstore.ThreadEffect, action assignment.LaunchRecoveryAction, proof assignment.Digest) launchResolutionRequest {
	thread := effect.Effect.Key.Thread
	return launchResolutionRequest{ID: fmt.Sprintf("%x", reconciliationDigest("fixture-thread-request")), Launch: fmt.Sprintf("%x", threadLaunchID(effect)),
		Binding: fmt.Sprintf("%x", threadExecutionBinding(effect)), Evidence: fmt.Sprintf("%x", proof), Epoch: state.Metadata.Epoch,
		Thread: &thread, Version: state.Records[effect.Key()].Version, Boot: effect.Native.Boot, Action: action, Reason: "fixture-thread-interruption"}
}

func TestOperatorResolutionNativeThread(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prior     assignment.EffectState
		action    assignment.LaunchRecoveryAction
		want      assignment.EffectState
		recipient assignment.EventState
	}{
		{"prove-pre-dispatch", assignment.EffectPending, assignment.ConfirmLaunchNotStarted, assignment.EffectCancelled, assignment.EventRejected},
		{"audit-known-terminal", assignment.EffectConfirmed, assignment.RecordLaunchFinished, assignment.EffectConfirmed, assignment.EventDelivered},
		{"audit-known-start", assignment.EffectConfirmed, assignment.RecordLaunchStarted, assignment.EffectConfirmed, assignment.EventDelivered},
		{"fence-uncertain", assignment.EffectDispatched, assignment.RetireLaunchUncertain, assignment.EffectAmbiguous, assignment.EventQueued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := newReconciliationFixtureWriter()
			dir := t.TempDir()
			member := assignment.MemberKey{Installation: "fixture", Member: "worker"}
			pin := runtimeMemberPin{Workspace: "T1", Channel: "C1", Sandbox: "sandbox", Runtime: "codex"}
			r := reconciliationOwner{writer: writer, epoch: 1, memberDirectory: func(key assignment.MemberKey) string {
				if key == member {
					return dir
				}
				return ""
			}}
			effect, rec := seedOperatorThread(t, writer, member, pin, tc.prior)
			proof := effect.Effect.Proof
			if tc.prior == assignment.EffectPending {
				proof = pendingThreadLaunchProof(effect)
			}
			q := threadOperatorRequest(writer.state, effect, tc.action, proof)
			for _, action := range []assignment.LaunchRecoveryAction{assignment.RecordLaunchFinished, assignment.ConfirmLaunchNotStarted} {
				if tc.prior != assignment.EffectDispatched {
					break
				}
				q.Action = action
				if err := r.resolveThreadLaunch(t.Context(), dir, pin, q, digestOperatorRequest(t, q)); !errors.Is(err, errLaunchEvidence) {
					t.Fatal("dispatch treated as guest outcome", err)
				}
			}
			q.Action = tc.action
			q.Boot = "wrong-boot"
			if err := r.resolveThreadLaunch(t.Context(), dir, pin, q, digestOperatorRequest(t, q)); !errors.Is(err, assignment.ErrStale) {
				t.Fatal("foreign boot was accepted", err)
			}
			q.Boot = effect.Native.Boot
			body := digestOperatorRequest(t, q)
			for range 2 {
				if err := r.resolveThreadLaunch(t.Context(), dir, pin, q, body); err != nil {
					t.Fatal(err)
				}
			}
			updated := writer.state.Records[effect.Key()].Value.(reconstore.ThreadEffect)
			next := writer.state.Records[rec.Key()].Value.(reconstore.Recipient)
			audit := writer.state.Records[(reconstore.Audit{Member: member, ID: parseLaunchResolutionDigest(q.ID)}).Key()].Value.(reconstore.Audit)
			if updated.Effect.State != tc.want || next.State != tc.recipient || *updated.Native != *effect.Native ||
				audit.LaunchResolution.Thread != effect.Effect.Key.Thread || audit.Launch != threadLaunchID(effect) ||
				(tc.want == assignment.EffectAmbiguous) != unresolvedThreadEffect(updated) {
				t.Fatal("incorrect exact thread disposition or audit", updated.Effect.State, next.State)
			}
		})
	}
}

func TestOperatorResolutionThreadDoltCLI(t *testing.T) {
	x := newReconcileE2E(t, "delivery-only", "http://127.0.0.1:1")
	member := assignment.MemberKey{Installation: x.selector.Metadata.Installation, Member: x.policy.Handle}
	effect, rec := seedOperatorThread(t, x.store, member, x.config.Members[x.policy.Handle], assignment.EffectDispatched)
	q := threadOperatorRequest(x.state(), effect, assignment.RetireLaunchUncertain, effect.Effect.Proof)
	x.write(x.policy.Handle+"/drain", true)
	x.write(launchResolutionFile, q)
	for range 2 {
		var diag bytes.Buffer
		if Run(t.Context(), []string{"reconcile-resolve-launch", x.root}, io.Discard, &diag) != 0 {
			t.Fatal(diag.String())
		}
	}
	state := x.state()
	row := state.Records[effect.Key()]
	if row.Version != q.Version+1 || !unresolvedThreadEffect(row.Value.(reconstore.ThreadEffect)) ||
		state.Records[rec.Key()].Value != rec {
		t.Fatal("CLI released the thread or consumed its unresolved recipient", filepath.Base(x.root), row.Version)
	}
}
