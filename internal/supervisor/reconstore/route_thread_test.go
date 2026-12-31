package reconstore

import (
	"reflect"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func TestRouteNativeThreadCoverageRoundTrip(t *testing.T) {
	meta, key := storeFixture()
	thread := assignment.ThreadKey{Member: key.Member, Workspace: "T1", Channel: "C1", Root: "100.1"}
	origin := assignment.EventRef{Recipient: assignment.RecipientKey{Member: key.Member, Source: assignment.SourceKey{Slack: assignment.SlackKey{
		Workspace: thread.Workspace, Channel: thread.Channel, RootTS: thread.Root, MessageTS: thread.Root,
	}}}, Revision: assignment.Digest{1}}
	k := assignment.EffectKey{Thread: thread, Action: NativeThreadAction,
		Destination: assignment.Destination{Member: key.Member, Provider: "slack", Target: thread.Root}, Events: []assignment.EventRef{origin}}
	const session = "11111111-2222-4333-8444-555555555555"
	start := NativeThreadAttempt{Sandbox: "fixture", Boot: session, Runtime: "codex", Lineage: assignment.Digest{2},
		Nonce: assignment.Digest{3}, Order: 1}
	pending := ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: origin,
		EffectIntent: assignment.EffectIntent{Key: k, Payload: assignment.Digest{4}}}, Native: &start}
	dispatched := pending
	dispatched.Effect.State, dispatched.Effect.Proof = assignment.EffectDispatched, assignment.Digest{5}
	finished := dispatched
	marker := start
	marker.Session, marker.Waiting, marker.Interest = session, true, key.Target
	finished.Native = &marker
	finished.Effect.State, finished.Effect.Proof = assignment.EffectConfirmed, assignment.Digest{6}
	baseline := finished
	covered := marker
	covered.Coverage = NativeThreadTarget{Subject: key.Target, Reader: "fixture/1/1", Revision: "fixture-head", Discussion: assignment.Digest{7}}
	baseline.Native = &covered
	withdrawn := baseline
	closed := covered
	closed.Withdrawn = true
	withdrawn.Native = &closed

	for i, effect := range []ThreadEffect{pending, dispatched, finished, baseline, withdrawn} {
		row, err := packRecord(Row{Value: effect, Version: assignment.Version(i + 1)}, meta.Installation)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := row.decode(meta.Installation)
		if err != nil || !reflect.DeepEqual(decoded.(Row).Value, effect) {
			t.Fatalf("thread binding round trip at version %d: %v", i+1, err)
		}
	}
	if !recordsAdvance(pending, dispatched, nil) || !recordsAdvance(dispatched, finished, nil) ||
		!recordsAdvance(finished, baseline, nil) || !recordsAdvance(baseline, withdrawn, nil) {
		t.Fatal("verified thread transitions were rejected")
	}
	corrupt := baseline
	different := covered
	different.Coverage.Discussion = assignment.Digest{8}
	corrupt.Native = &different
	if recordsAdvance(baseline, corrupt, nil) || recordsAdvance(withdrawn, baseline, nil) || recordsAdvance(baseline, finished, nil) {
		t.Fatal("immutable coverage or withdrawal could be reset")
	}
	different.Coverage.Subject.Number++
	if corrupt.valid(meta.Installation) {
		t.Fatal("mismatched subscription coverage was accepted")
	}
}
