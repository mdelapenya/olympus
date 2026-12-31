package supervisor

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func generationReceipt(f *wakeRevisionFixture, recipient reconstore.Recipient, want assignment.EventState) reconstore.Recipient {
	f.Helper()
	current, ok := f.state().Records[recipient.Key()].Value.(reconstore.Recipient)
	if !ok || current.State != want {
		f.Fatalf("generation %d disposition (%s, %q), want %s", recipient.Delivery.Relay.Generation, current.State, current.Reason, want)
	}
	return current
}

func generationBinding(f *wakeRevisionFixture, receipt reconstore.Recipient) reconstore.NativeWake {
	f.Helper()
	key := (reconstore.NativeWake{Delivery: receipt.Delivery, Member: receipt.Member}).Key()
	binding, ok := f.state().Records[key].Value.(reconstore.NativeWake)
	if !ok || binding.Delivery != receipt.Delivery || binding.Member != receipt.Member || len(binding.Effects) != 1 {
		f.Fatalf("missing exact native binding for generation %d", receipt.Delivery.Relay.Generation)
	}
	return binding
}

func TestWakeGenerationRecurrentSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		targeted, settleOld, completes bool
	}{
		{name: "scheduled-refused-and-delivered"},
		{name: "scheduled-immutable-rejection", settleOld: true, completes: true},
		{name: "targeted-independent-older-pending", targeted: true, completes: true},
		{name: "targeted-immutable-rejection", targeted: true, settleOld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefusalReplayFixture(t, false)
			old := generationBinding(f.wakeRevisionFixture, f.relayReceipt)
			f.completeSlack()
			var terminal reconstore.Recipient
			if tc.settleOld {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				terminal = generationReceipt(f.wakeRevisionFixture, f.relayReceipt, assignment.EventRejected)
			}
			// A temporary comment changes the next wait's baseline. Removing
			// only that comment restores the first wake's exact snapshot.
			temporary := f.comments[0]
			temporary.ID++
			temporary.Body = "Temporary detail"
			f.comments = append(f.comments, temporary)
			setWithdrawRevisionMarker(f.wakeRevisionFixture, "OLYMPUS COMPLETE", "OLYMPUS WAITING issue #31")
			withdrawRevisionReply(f.wakeRevisionFixture, "106.1")
			f.start()
			f.comments = f.comments[:1]
			later := f.relay()
			f.restart()
			targeted := func() error { return f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f) }
			observe := f.scan
			if tc.targeted && !tc.settleOld {
				observe = targeted
			}
			if err := observe(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventQueued)
			successor := generationBinding(f.wakeRevisionFixture, later)
			if old.Target != successor.Target || old.Effects[0] == successor.Effects[0] || old.Read.Sequence >= successor.Read.Sequence {
				t.Fatal("recurring snapshot did not produce two independently bound effects")
			}
			if tc.targeted && !tc.settleOld {
				generationReceipt(f.wakeRevisionFixture, f.relayReceipt, assignment.EventQueued)
			} else {
				generationReceipt(f.wakeRevisionFixture, f.relayReceipt, assignment.EventRejected)
			}
			f.restart()
			if tc.completes {
				setWithdrawRevisionMarker(f.wakeRevisionFixture, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
			}
			f.start()
			settle := f.scan
			if tc.targeted && tc.settleOld {
				// This is the first optional detail read. If intake already
				// used it, the compatibility inbox delegates to scheduling.
				settle = targeted
			}
			if err := settle(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventDelivered)
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			rejected := generationReceipt(f.wakeRevisionFixture, f.relayReceipt, assignment.EventRejected)
			if tc.settleOld && rejected != terminal {
				t.Fatal("new wake rewrote older terminal receipt")
			}
			f.restart()
			if err := f.x.f.github.acceptContext(t.Context(), f.x.batch); err != nil {
				t.Fatal(err)
			}
			f.start()
			if calls := followupStarts(t, f.x, 4); strings.Count(calls, "updated GitHub discussion for issue #31") != 1 {
				t.Fatal("only the recurring authorized wake should start")
			}
			if generationBinding(f.wakeRevisionFixture, later).Effects[0] != successor.Effects[0] {
				t.Fatal("replay rewrote exact association")
			}
			newHint := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(newHint, assignment.EventPending)
		})
	}
}

func TestWakeGenerationAtomicObservation(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	first, second := f.relay(), f.relay()
	var late reconstore.Recipient
	f.beforeComments = func(context.Context) error {
		late = f.relay()
		f.beforeComments = nil
		return nil
	}
	failedProjection := errors.New("stop after native observation commit")
	f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
		for _, row := range delta.Records {
			if _, ok := row.Value.(reconstore.Recipient); ok {
				return failedProjection
			}
		}
		return nil
	}}
	if err := f.scan(); !errors.Is(err, failedProjection) {
		t.Fatalf("want failure at projection, got %v", err)
	}
	f.restart()
	a := generationBinding(f, first)
	b := generationBinding(f, second)
	if a.Read != b.Read || !slices.Equal(a.Effects, b.Effects) || len(f.wakeEffects(assignment.EffectPending)) != 1 {
		t.Fatal("covered hints did not atomically associate with the same pending wake")
	}
	generationReceipt(f, first, assignment.EventPending)
	generationReceipt(f, second, assignment.EventPending)
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
	f.start()
	f.beforeComments = func(context.Context) error { return unavailable }
	if err := f.scan(); !errors.Is(err, unavailable) {
		t.Fatalf("want incomplete provider evidence, got %v", err)
	}
	generationReceipt(f, first, assignment.EventPending)
	generationReceipt(f, second, assignment.EventPending)
	f.beforeComments = nil
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	generationReceipt(f, first, assignment.EventDelivered)
	generationReceipt(f, second, assignment.EventDelivered)
	f.assertRelay(late, assignment.EventPending)
	if key := (reconstore.NativeWake{Delivery: late.Delivery, Member: late.Member}).Key(); f.state().Records[key].Value != nil {
		t.Fatal("late receipt claimed work outside the original read targets")
	}
	followupStarts(t, f.x, 2)

	archive, err := f.store.Export(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	restored, err := reconstore.Initialize(t.Context(), e2eDatabase(t), f.metadata)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := restored.Import(t.Context(), archive); err != nil {
		t.Fatal(err)
	}
	restoredState, _, err := restored.Snapshot(t.Context(), reconstore.Scope{Members: []assignment.MemberKey{first.Member}})
	if err != nil {
		t.Fatal(err)
	}
	recovered, ok := restoredState.Records[a.Key()].Value.(reconstore.NativeWake)
	if !ok || recovered.Read != a.Read || !slices.Equal(recovered.Effects, a.Effects) {
		t.Fatal("archive lost exact wake association")
	}
}

func TestWakeGenerationLegacyUnassociated(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	legacy := f.relay()
	if err := f.rt.owner.slackDisposition(t.Context(), legacy, assignment.EventQueued, legacyNativeWakeReason); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	r := generationReceipt(f, legacy, assignment.EventPending)
	if r.Reason != legacyNativeWakeReason {
		t.Fatal("legacy recovery hold lost its original cause")
	}
	associated := f.relay()
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	f.assertRelay(associated, assignment.EventQueued)
	f.start()
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	generationReceipt(f, legacy, assignment.EventPending)
	f.assertRelay(associated, assignment.EventDelivered)
	if key := (reconstore.NativeWake{Delivery: legacy.Delivery, Member: legacy.Member}).Key(); f.state().Records[key].Value != nil {
		t.Fatal("legacy application invented which effect it was waiting on")
	}
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/issues/31" {
			return response(`{"number":31,"state":"closed","user":{"login":"writer"},"labels":[]}`), nil
		}
		return transport.RoundTrip(req)
	})
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	r = generationReceipt(f, legacy, assignment.EventRejected)
	if r.Reason != "issue-closed" {
		t.Fatal("legacy receipt should settle from independent terminal evidence")
	}
	followupStarts(t, f.x, 2)
}

func TestWakeGenerationUncertainSiblingDefersAssociation(t *testing.T) {
	f, _ := expiryIssueFixture(t, true)
	before := f.relay()
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	pending := f.wakeEffects(assignment.EffectPending)
	if len(pending) != 2 {
		t.Fatal("expected current obligations for both waiting threads")
	}
	f.breakStream()
	one := pending[0]
	if stop, err := f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil, one.Effect.Authority, one.Effect.Key.Thread, one); !stop || !errors.Is(err, interrupted) {
		t.Fatalf("fixture did not retain an uncertain first attempt: %v, %v", stop, err)
	}
	f.restart()
	f.setDiscussion("Distinct discussion observed while a sibling is uncertain")
	after := f.relay()
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	generationReceipt(f, before, assignment.EventPending)
	f.assertRelay(after, assignment.EventPending)
	if key := (reconstore.NativeWake{Delivery: after.Delivery, Member: after.Member}).Key(); f.state().Records[key].Value != nil {
		t.Fatal("new generation received a partial association")
	}
	if len(f.wakeEffects(assignment.EffectPending)) != 0 || len(f.wakeEffects(assignment.EffectCancelled)) != 1 ||
		len(f.wakeEffects(assignment.EffectDispatched)) != 1 {
		t.Fatal("expected scoped supersession while the uncertain sibling holds new work")
	}
	followupStarts(t, f.x, 3)
}
