package supervisor

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestWakeLifecycleReaderRestoration(t *testing.T) {
	for _, mode := range []string{"comments", "repo-id", "repo-name", "eligible", "ineligible", "same-reader-ineligible", "ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			f, owner := expiryIssueFixture(t, mode == "ambiguous")
			relay := f.relay()
			lifecycleRead(f, false)
			key := (reconstore.NativeWake{Delivery: relay.Delivery, Member: relay.Member}).Key()
			binding := f.state().Records[key].Value.(reconstore.NativeWake)
			var pending, sibling reconstore.ThreadEffect
			for _, id := range binding.Effects {
				effect := lifecycleEffect(f, id)
				if effect.Effect.Key.Thread.Root == f.roots[0].Ts {
					pending = effect
				} else {
					sibling = effect
				}
			}
			if pending.Native == nil || mode == "ambiguous" && sibling.Native == nil {
				t.Fatal("expected an exact wake for each waiting thread")
			}
			parent := lifecycleEffect(f, pending.Native.Previous)
			starts := len(f.roots)

			readers := f.rt.config.Members[f.x.Policy.Handle].Readers
			original := readers[f.x.Policy.Repo]
			rotated := original
			rotated.App++
			readers[f.x.Policy.Repo] = rotated
			f.restart()
			if current := f.rt.owner.repositoryReader(f.x.svc); current == pending.Native.Trigger.Reader || current == "" {
				t.Fatal("fixture did not change the resolved reader scope")
			}
			repoMismatch := mode == "repo-id" || mode == "repo-name"
			transport := f.x.svc.client.Transport
			f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/sample/service" && repoMismatch {
					if mode == "repo-id" {
						return response(`{"id":11,"full_name":"sample/service"}`), nil
					}
					return response(`{"id":10,"full_name":"sample/other"}`), nil
				}
				return transport.RoundTrip(req)
			})
			if mode == "comments" {
				f.beforeComments = func(context.Context) error { return unavailable }
			}
			if mode == "ineligible" {
				*owner = "removed"
			}
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			starts++
			state := f.state()
			successor := newestNativeThreads(state, relay.Member)[pending.Effect.Key.Thread]
			if successor.Native == nil || successor.Native.Previous != parent.Effect.Key.ID() ||
				successor.Native.Session != parent.Native.Session || successor.Native.Boot != parent.Native.Boot ||
				successor.Native.Lineage != parent.Native.Lineage || successor.Native.Coverage != parent.Native.Coverage ||
				successor.Native.Interest != pending.Native.Trigger.Subject || successor.Native.Withdrawn ||
				f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("compatible Slack turn lost its verified reader baseline")
			}
			if log := followupStarts(t, f.x, starts); !strings.Contains(log, "exec resume --json "+nativeID) {
				t.Fatal("Slack turn did not resume the verified session")
			}

			if mode == "ineligible" {
				if stop, err := readerRestoreRelease(f, pending); stop || !errors.Is(err, changed) {
					t.Fatalf("alternate scope disqualification reached direct release: %t, %v", stop, err)
				}
				if !reflect.DeepEqual(lifecycleEffect(f, pending.Effect.Key.ID()), pending) ||
					!reflect.DeepEqual(lifecycleEffect(f, successor.Effect.Key.ID()), successor) {
					t.Fatal("alternate direct read recorded withdrawal")
				}
			}
			if mode == "eligible" {
				var commentsRead bool
				f.beforeComments = func(context.Context) error {
					commentsRead = true
					return nil
				}
				lifecycleRead(f, true)
				if !commentsRead {
					t.Fatal("fixture did not complete the alternate reader's discussion read")
				}
			} else {
				wantReadErr := map[string]error{"comments": unavailable, "repo-id": changed, "repo-name": changed}[mode]
				if err := f.scan(); !errors.Is(err, wantReadErr) {
					t.Fatalf("alternate scope read returned %v, want %v", err, wantReadErr)
				}
			}
			if err := f.execute(); err != nil && !errors.Is(err, changed) {
				t.Fatalf("alternate scope release returned %v", err)
			}
			if latest := lifecycleEffect(f, successor.Effect.Key.ID()); !reflect.DeepEqual(latest, successor) {
				t.Fatal("alternate scope changed the resumed wait")
			}
			if effect := lifecycleEffect(f, pending.Effect.Key.ID()); !reflect.DeepEqual(effect, pending) {
				t.Fatal("alternate scope changed the pending effect")
			}
			if current := f.state().Records[relay.Key()].Value.(reconstore.Recipient); terminalRelayRecipient(current) {
				t.Fatalf("alternate scope settled the exact recipient as %s", current.State)
			}
			followupStarts(t, f.x, starts)

			repoMismatch = false
			*owner = "owned"
			readers[f.x.Policy.Repo] = original
			f.restart()
			if current := f.rt.owner.repositoryReader(f.x.svc); current != pending.Native.Trigger.Reader {
				t.Fatal("fixture did not restore the wake's exact reader")
			}
			f.beforeComments = func(context.Context) error { return unavailable }
			if err := f.scan(); !errors.Is(err, unavailable) {
				t.Fatalf("incomplete restoration returned %v", err)
			}
			if effect := lifecycleEffect(f, pending.Effect.Key.ID()); !reflect.DeepEqual(effect, pending) {
				t.Fatal("incomplete restoration changed the exact effect")
			}
			f.beforeComments = nil

			if mode == "same-reader-ineligible" {
				*owner = "removed"
				lifecycleRead(f, true)
				f.assertRelay(relay, assignment.EventRejected)
				proof := lifecycleCancelled(f, pending.Effect.Key.ID())
				if proof.Read.Scope != binding.Read.Scope || proof.Read.Sequence <= binding.Read.Sequence ||
					proof.Observed != (reconstore.NativeThreadTarget{}) || proof.Successor != (assignment.EffectID{}) ||
					!lifecycleEffect(f, successor.Effect.Key.ID()).Native.Withdrawn {
					t.Fatal("same-reader disqualification lost the exact cancellation proof")
				}
				f.start()
				followupStarts(t, f.x, starts)
				return
			}

			lifecycleRead(f, false)
			f.assertRelay(relay, assignment.EventQueued)
			if stop, err := readerRestoreRelease(f, pending); !stop || err != nil {
				t.Fatalf("release of the restored effect returned %t, %v", stop, err)
			}
			starts++
			confirmed := lifecycleEffect(f, pending.Effect.Key.ID())
			if confirmed.Effect.State != assignment.EffectConfirmed || confirmed.Native.Nonce != pending.Native.Nonce ||
				confirmed.Native.Trigger != pending.Native.Trigger || confirmed.Native.Observation != pending.Native.Observation ||
				confirmed.Native.Session != successor.Native.Session || confirmed.Native.Previous != successor.Effect.Key.ID() {
				t.Fatal("restored reader failed to resume the exact pending effect")
			}
			if mode == "ambiguous" {
				f.breakStream()
				if stop, err := readerRestoreRelease(f, sibling); !stop || !errors.Is(err, interrupted) {
					t.Fatalf("want ambiguous sibling, got %t, %v", stop, err)
				}
				f.restart()
				lifecycleRead(f, true)
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventPending)
				sibling = lifecycleEffect(f, sibling.Effect.Key.ID())
				if sibling.Effect.State != assignment.EffectDispatched || sibling.Native.Nonce == (assignment.Digest{}) ||
					!reflect.DeepEqual(lifecycleEffect(f, pending.Effect.Key.ID()), confirmed) {
					t.Fatal("verified return changed an ambiguous sibling or confirmed effect")
				}
				if err := f.execute(); !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("ambiguous sibling should hold the member, got %v", err)
				}
				followupStarts(t, f.x, starts+1)
				return
			}
			lifecycleRead(f, mode != "eligible")
			f.assertRelay(relay, assignment.EventDelivered)
			readerRestoreReplay(f, relay, binding, confirmed)
			followupStarts(t, f.x, starts)
			if mode == "comments" {
				readerRestoreArchive(f, relay, binding, confirmed, successor)
				f.setDiscussion("Changed discussion after the original wake was delivered")
				newer := f.relay()
				lifecycleRead(f, false)
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(newer, assignment.EventDelivered)
				followupStarts(t, f.x, starts+1)
			}
		})
	}
}

func readerRestoreRelease(f *wakeRevisionFixture, effect reconstore.ThreadEffect) (bool, error) {
	f.Helper()
	return f.rt.executeNativeThreadTurn(f.Context(), f.x.f, nil, effect.Effect.Authority, effect.Effect.Key.Thread, effect)
}

func readerRestoreReplay(f *wakeRevisionFixture, recipient reconstore.Recipient, binding reconstore.NativeWake, effect reconstore.ThreadEffect) {
	f.Helper()
	terminal := generationReceipt(f, recipient, assignment.EventDelivered)
	f.restart()
	hub := f.x.f.github
	var saved githubState
	if err := readPrivate(hub.path, &saved); err != nil {
		f.Fatal(err)
	}
	hub.state = saved
	if err := hub.acceptContext(f.Context(), f.x.batch); err != nil {
		f.Fatal(err)
	}
	lifecycleRead(f, false)
	f.start()
	f.assertRelay(recipient, assignment.EventDelivered)
	if generationReceipt(f, recipient, assignment.EventDelivered) != terminal ||
		!reflect.DeepEqual(lifecycleEffect(f, effect.Effect.Key.ID()), effect) ||
		!reflect.DeepEqual(generationBinding(f, recipient), binding) {
		f.Fatal("restart or duplicate changed the exact delivered outcome")
	}
}

func readerRestoreArchive(f *wakeRevisionFixture, recipient reconstore.Recipient, binding reconstore.NativeWake, effect, successor reconstore.ThreadEffect) {
	f.Helper()
	raw, err := f.store.Export(f.Context())
	if err != nil {
		f.Fatal(err)
	}
	restored, err := reconstore.Initialize(f.Context(), e2eDatabase(f.T), f.metadata)
	if err != nil {
		f.Fatal(err)
	}
	defer restored.Close()
	if err := restored.Import(f.Context(), raw); err != nil {
		f.Fatal(err)
	}
	state, _, err := restored.Snapshot(f.Context(), reconstore.Scope{Members: []assignment.MemberKey{recipient.Member}})
	if err != nil {
		f.Fatal(err)
	}
	if state.Records[recipient.Key()].Value != generationReceipt(f, recipient, assignment.EventDelivered) ||
		!reflect.DeepEqual(state.Records[binding.Key()].Value, binding) ||
		!reflect.DeepEqual(state.Records[effect.Key()].Value, effect) ||
		!reflect.DeepEqual(state.Records[successor.Key()].Value, successor) {
		f.Fatal("archive lost exact wake, scope or recipient evidence")
	}
}

func TestWakeLifecycleStoredReaderCoverage(t *testing.T) {
	for _, mode := range []string{"provisional", "alternate", "cleared-interest"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			relay := f.relay()
			lifecycleRead(f, false)
			binding := generationBinding(f, relay)
			pending := lifecycleEffect(f, binding.Effects[0])
			parent := lifecycleEffect(f, pending.Native.Previous)

			readers := f.rt.config.Members[f.x.Policy.Handle].Readers
			original := readers[f.x.Policy.Repo]
			rotated := original
			rotated.App++
			readers[f.x.Policy.Repo] = rotated
			f.restart()
			wrongReader := f.rt.owner.repositoryReader(f.x.svc)
			if wrongReader == "" || wrongReader == pending.Native.Trigger.Reader {
				t.Fatal("fixture did not resolve an alternate reader")
			}

			// Materialize the row shapes produced by older writers after
			// settlement and the optional coverage read.
			f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
				for i, row := range delta.Records {
					effect, ok := row.Value.(reconstore.ThreadEffect)
					if !ok || effect.Effect.State != assignment.EffectConfirmed || effect.Native.Previous != parent.Effect.Key.ID() {
						continue
					}
					attempt := *effect.Native
					attempt.Coverage = reconstore.NativeThreadTarget{}
					switch mode {
					case "alternate":
						attempt.Coverage = binding.Target
						attempt.Coverage.Reader = wrongReader
					case "cleared-interest":
						attempt.Interest = assignment.Subject{}
					}
					effect.Native = &attempt
					delta.Records[i].Value = effect
				}
				return nil
			}}
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			successor := newestNativeThreads(f.state(), relay.Member)[pending.Effect.Key.Thread]
			if successor.Native == nil || successor.Native.Previous != parent.Effect.Key.ID() ||
				successor.Native.Coverage == parent.Native.Coverage || f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("fixture did not persist the older reader state")
			}
			readers[f.x.Policy.Repo] = original
			f.restart()
			lifecycleRead(f, false)
			f.assertRelay(relay, assignment.EventQueued)
			if !reflect.DeepEqual(lifecycleEffect(f, pending.Effect.Key.ID()), pending) ||
				!reflect.DeepEqual(lifecycleEffect(f, successor.Effect.Key.ID()), successor) {
				t.Fatal("unchanged discussion rewrote the older reader state or the exact wake")
			}
			f.start()
			if mode == "cleared-interest" {
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventQueued)
				followupStarts(t, f.x, 2)
				return
			}
			lifecycleRead(f, false)
			f.assertRelay(relay, assignment.EventDelivered)
			confirmed := lifecycleEffect(f, pending.Effect.Key.ID())
			if confirmed.Effect.State != assignment.EffectConfirmed || confirmed.Native.Nonce != pending.Native.Nonce ||
				confirmed.Native.Previous != successor.Effect.Key.ID() || confirmed.Native.Coverage != binding.Target {
				t.Fatal("stored weak coverage blocked the original wake")
			}
			followupStarts(t, f.x, 3)
		})
	}
}

func TestWakeLifecycleReaderCoverageOverlap(t *testing.T) {
	f := newWakeRevisionFixture(t)
	f.capture()
	relay := f.relay()
	entered, proceed := make(chan struct{}), make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	t.Cleanup(unblock)
	var comments atomic.Int32
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/repos/sample/service/issues/31/comments" || comments.Add(1) != 1 {
			return transport.RoundTrip(req)
		}
		close(entered)
		select {
		case <-proceed:
			return response(`[{"id":550,"body":"Stale optional coverage","user":{"login":"writer"}}]`), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	done := make(chan error, 1)
	go func() { done <- f.execute() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("optional read did not block: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("optional read did not block")
	}
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventDelivered)
	terminal := generationReceipt(f, relay, assignment.EventDelivered)
	var covered reconstore.ThreadEffect
	for _, effect := range newestNativeThreads(f.state(), relay.Member) {
		covered = effect
	}
	if covered.Native == nil || covered.Native.Coverage.Reader != f.rt.owner.repositoryReader(f.x.svc) {
		t.Fatal("concurrent read did not establish the verified baseline")
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lifecycleEffect(f, covered.Effect.Key.ID()), covered) ||
		generationReceipt(f, relay, assignment.EventDelivered) != terminal {
		t.Fatal("late optional read replaced the verified baseline or recipient")
	}
	f.setDiscussion("Stale optional coverage")
	newer := f.relay()
	lifecycleRead(f, false)
	f.assertRelay(newer, assignment.EventQueued)
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(newer, assignment.EventDelivered)
	followupStarts(t, f.x, 2)
}
