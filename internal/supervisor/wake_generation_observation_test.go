package supervisor

import (
	"errors"
	"fmt"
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

func TestWakeLifecycleForgeWithdrawalObservation(t *testing.T) {
	for _, mode := range []string{"withdrawal-first", "settlement-first", "targeted", "retarget",
		"retarget-after-admission", "retarget-anchor-cas", "retarget-before-admission", "ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			retarget := strings.HasPrefix(mode, "retarget")
			anchorCAS := mode == "retarget-anchor-cas"
			unfenced := mode == "retarget-before-admission"
			settlementFirst := mode == "settlement-first" || mode == "retarget-after-admission" || anchorCAS
			starts := 2
			anchor := atomicWait(f, f.roots[0].Ts)
			if anchorCAS {
				withdrawRevisionReply(f, "104.1")
				f.start()
				starts++
			}
			relay := f.relay()
			lifecycleRead(f, false)
			binding := generationBinding(f, relay)
			wake := lifecycleEffect(f, binding.Effects[0])
			parent := lifecycleEffect(f, wake.Native.Previous)
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			var discussion32 atomic.Int32
			if retarget {
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING issue #32")
				transport := f.x.svc.client.Transport
				f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/repos/sample/service/issues/32/comments" {
						if comment := discussion32.Load(); comment != 0 {
							return response(fmt.Sprintf("[{\"id\":%d,\"body\":\"New discussion\",\"user\":{\"login\":\"writer\"}}]", comment)), nil
						}
					}
					return transport.RoundTrip(req)
				})
			}
			if mode == "ambiguous" {
				f.breakStream()
				if err := f.execute(); !errors.Is(err, interrupted) {
					t.Fatalf("want ambiguous forge start, got %v", err)
				}
				closed.Store(true)
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventPending)
				retained := lifecycleEffect(f, binding.Effects[0])
				if !lifecycleEffect(f, parent.Effect.Key.ID()).Native.Withdrawn ||
					retained.Effect.State != assignment.EffectDispatched || retained.Native.Nonce != wake.Native.Nonce {
					t.Fatal("withdrawal changed the ambiguous attempt or left its generation active")
				}
				closed.Store(false)
				f.restart()
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventPending)
				if err := f.execute(); !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("want hold after reopening, got %v", err)
				}
				followupStarts(t, f.x, 2)
				return
			}

			prepared, proceed := make(chan struct{}), make(chan struct{})
			var releaseRead sync.Once
			unblockRead := func() { releaseRead.Do(func() { close(proceed) }) }
			t.Cleanup(unblockRead)
			settlementPrepared, settleProceed := make(chan struct{}), make(chan struct{})
			var releaseSettlement sync.Once
			resumeSettlement := func() { releaseSettlement.Do(func() { close(settleProceed) }) }
			t.Cleanup(resumeSettlement)
			var settlementWrites atomic.Int32
			if settlementFirst {
				var gated atomic.Bool
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						effect, ok := row.Value.(reconstore.ThreadEffect)
						if anchorCAS && ok && effect.Key() == wake.Key() && effect.Effect.State == assignment.EffectConfirmed &&
							settlementWrites.Add(1) == 1 {
							close(settlementPrepared)
							<-settleProceed
						}
						if ok && effect.Key() == anchor.Key() && effect.Native.Withdrawn && gated.CompareAndSwap(false, true) {
							close(prepared)
							<-proceed
							break
						}
					}
					return nil
				}}
			}

			releaseStream, forgeDone := holdWithdrawRaceStream(f)
			dispatched := lifecycleEffect(f, binding.Effects[0])
			if dispatched.Effect.State != assignment.EffectDispatched || dispatched.Native.Nonce != wake.Native.Nonce {
				t.Fatal("fixture did not start the exact forge wake")
			}
			if anchorCAS {
				if anchor.Key() == parent.Key() {
					t.Fatal("fixture did not create an intermediate predecessor")
				}
				releaseStream()
				awaitAtomicBarrier(t, settlementPrepared, forgeDone)
			}
			if !unfenced {
				closed.Store(true)
			}
			if settlementFirst {
				readDone := make(chan error, 1)
				go func() { readDone <- f.scan() }()
				select {
				case <-prepared:
				case err := <-readDone:
					t.Fatalf("withdrawal missed the commit barrier: %v", err)
				case <-time.After(8 * time.Second):
					t.Fatal("withdrawal missed the commit barrier")
				}
				admitted := lifecycleEffect(f, anchor.Effect.Key.ID())
				if admitted.Native.Withdrawal == (reconstore.NativeWaitWithdrawal{}) || admitted.Native.Withdrawn {
					t.Fatal("fixture did not hold withdrawal after admission and before application")
				}
				releaseStream()
				resumeSettlement()
				awaitWithdrawRace(t, forgeDone)
				effect := lifecycleEffect(f, binding.Effects[0])
				if effect.Effect.State != assignment.EffectConfirmed {
					t.Fatal("forge result did not settle before the prepared withdrawal")
				}
				if retarget {
					if !effect.Native.Withdrawn || effect.Native.Coverage != (reconstore.NativeThreadTarget{}) {
						t.Fatal("retarget escaped the admitted withdrawal before it was applied")
					}
					if anchorCAS && settlementWrites.Load() != 2 {
						t.Fatal("admission on the earlier anchor did not force a fresh settlement")
					}
				} else if effect.Native.Coverage != binding.Target || effect.Native.Withdrawn {
					t.Fatal("same-generation result lost coverage before effective withdrawal")
				}
				closed.Store(false)
				unblockRead()
				awaitWithdrawRace(t, readDone)
			} else if unfenced {
				releaseStream()
				awaitWithdrawRace(t, forgeDone)
				closed.Store(true)
				lifecycleRead(f, false)
				closed.Store(false)
			} else {
				lifecycleRead(f, mode == "targeted")
				f.assertRelay(relay, assignment.EventPending)
				if !lifecycleEffect(f, parent.Effect.Key.ID()).Native.Withdrawn ||
					!reflect.DeepEqual(lifecycleEffect(f, binding.Effects[0]), dispatched) {
					t.Fatal("closure changed the running effect or missed its subscription")
				}
				closed.Store(false)
				releaseStream()
				awaitWithdrawRace(t, forgeDone)
			}

			settled := lifecycleEffect(f, binding.Effects[0])
			if settled.Effect.State != assignment.EffectConfirmed || settled.Native.Withdrawn == unfenced ||
				settled.Native.Nonce != wake.Native.Nonce || settled.Native.Trigger != binding.Target ||
				settled.Native.Session != parent.Native.Session ||
				settled.Effect.Proof != reconstore.NativeThreadTerminalProof(settled.Native, "waiting", settled.Native.Interest) {
				t.Fatal("forge terminal evidence did not keep its withdrawn generation and exact proof")
			}
			f.restart()
			lifecycleRead(f, false)
			f.assertRelay(relay, assignment.EventDelivered)
			if retarget {
				if settled.Native.Interest.Number != 32 || unfenced != (settled.Native.Coverage.Subject.Number == 32) {
					t.Fatal("forge result acquired the wrong coverage for its retargeted issue")
				}
				discussion32.Store(701)
				f.x.batch.Items[0].Number = 32
				hint := f.relay()
				lifecycleRead(f, false)
				f.start()
				lifecycleRead(f, false)
				if unfenced {
					f.assertRelay(hint, assignment.EventDelivered)
					followupStarts(t, f.x, starts+1)
					return
				}
				if len(f.wakeEffects(assignment.EffectPending)) != 0 || !reflect.DeepEqual(lifecycleEffect(f, binding.Effects[0]), settled) {
					t.Fatal("retargeted discussion reactivated the withdrawn forge result")
				}
				followupStarts(t, f.x, starts)
				if mode == "retarget-after-admission" {
					reply := withdrawRevisionReply(f, "106.1")
					f.start()
					fresh := atomicWait(f, f.roots[0].Ts)
					if !fresh.Native.RestartsWait || fresh.Native.Withdrawn || fresh.Native.Coverage.Subject.Number != 32 ||
						f.recipient(reply).State != assignment.EventDelivered {
						t.Fatal("fresh Slack request did not establish the retargeted baseline")
					}
					lifecycleRead(f, false)
					f.assertRelay(hint, assignment.EventDelivered)
					discussion32.Store(702)
					next := f.relay()
					lifecycleRead(f, false)
					f.start()
					lifecycleRead(f, false)
					f.assertRelay(next, assignment.EventDelivered)
					followupStarts(t, f.x, starts+2)
				}
				return
			}
			readerRestoreReplay(f, relay, binding, settled)
			f.setDiscussion("Already present when the issue reopens")
			reopened := f.relay()
			lifecycleRead(f, false)
			f.start()
			if len(f.wakeEffects(assignment.EffectPending)) != 0 {
				t.Fatal("reopening alone created work from the withdrawn generation")
			}
			followupStarts(t, f.x, 2)
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			fresh := newestNativeThreads(f.state(), relay.Member)[wake.Effect.Key.Thread]
			if fresh.Native == nil || !fresh.Native.RestartsWait || fresh.Native.Withdrawn ||
				fresh.Native.Coverage == (reconstore.NativeThreadTarget{}) || f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("fresh Slack request did not establish a new generation")
			}
			lifecycleRead(f, false)
			f.assertRelay(reopened, assignment.EventDelivered)
			f.setDiscussion("One eligible change after fresh coverage")
			next := f.relay()
			lifecycleRead(f, false)
			effect := lifecycleEffect(f, generationBinding(f, next).Effects[0])
			if effect.Native.Previous != fresh.Effect.Key.ID() {
				t.Fatal("new discussion did not belong to the fresh subscription")
			}
			f.start()
			lifecycleRead(f, false)
			f.assertRelay(next, assignment.EventDelivered)
			followupStarts(t, f.x, 4)
		})
	}
}

func TestWakeLifecycleObservationBeforeSubscription(t *testing.T) {
	for _, mode := range []string{"scheduled-closed", "targeted-closed", "scheduled-open", "initial-provisional", "compatible-open"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			member := f.rt.owner.member(f.x.Policy.Handle)
			subject := assignment.Subject{Repo: f.rt.config.Repositories[f.x.Policy.Repo], Kind: assignment.Issue, Number: 31}
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			compatible := mode == "compatible-open"
			if !compatible {
				closed.Store(true)
				lifecycleRead(f, false)
			}
			if mode == "initial-provisional" {
				f.roots = append(f.roots, message{Ts: "105.1", User: "U1", Text: "<@U2> Please help with this independent thread.", ReplyCountKnown: true})
			}
			oldRelay := f.relay()
			entered, proceed := make(chan struct{}), make(chan struct{})
			var release sync.Once
			releaseRead := func() { release.Do(func() { close(proceed) }) }
			t.Cleanup(releaseRead)
			var blocked, baselineUnavailable atomic.Bool
			transport := f.x.svc.client.Transport
			f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/sample/service":
					if baselineUnavailable.Load() {
						return nil, unavailable
					}
				case "/repos/sample/service/issues/31":
					if blocked.CompareAndSwap(false, true) {
						body := `{"number":31,"state":"closed","user":{"login":"writer"},"labels":[]}`
						if mode == "scheduled-open" || mode == "initial-provisional" || compatible {
							body = `{"number":31,"state":"open","user":{"login":"writer"},"labels":[{"name":"owner:reader"}]}`
						}
						close(entered)
						select {
						case <-proceed:
							return response(body), nil
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
				}
				return transport.RoundTrip(req)
			})
			readDone := make(chan error, 1)
			go func() {
				if mode == "targeted-closed" {
					readDone <- f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f)
					return
				}
				readDone <- f.scan()
			}()
			select {
			case <-entered:
			case err := <-readDone:
				t.Fatalf("older detail did not reach provider barrier: %v", err)
			case <-time.After(8 * time.Second):
				t.Fatal("older detail did not reach provider barrier")
			}
			reader := f.rt.owner.repositoryReader(f.x.svc)
			scope := reconciliationScope(detailScope(member, reconciliationRepo{key: subject.Repo, reader: reader}, subject))
			before := nativeObservationCursor(f, scope)
			closed.Store(false)

			var freshReply message
			provisional := mode == "initial-provisional"
			if provisional {
				f.capture()
				freshReply = f.roots[1]
				baselineUnavailable.Store(true)
			} else {
				freshReply = withdrawRevisionReply(f, "104.1")
			}
			err := f.execute()
			baselineUnavailable.Store(false)
			if provisional && !errors.Is(err, unavailable) || !provisional && err != nil {
				t.Fatalf("fresh Slack fixture returned %v", err)
			}
			var fresh reconstore.ThreadEffect
			for thread, wait := range newestNativeThreads(f.state(), member) {
				if thread.Root == f.roots[len(f.roots)-1].Ts {
					fresh = wait
				}
			}
			if fresh.Native == nil || fresh.Native.Withdrawn || f.recipient(freshReply).State != assignment.EventDelivered ||
				provisional != (fresh.Native.Coverage == (reconstore.NativeThreadTarget{})) {
				t.Fatal("fixture did not commit the independently authorized wait")
			}
			after := nativeObservationCursor(f, scope)
			if (provisional || compatible) && after.Allocated != before.Allocated {
				t.Fatal("fixture unexpectedly allocated another read")
			}
			if !provisional && !compatible {
				f.setDiscussion("One eligible discussion after the fresh wait")
			}
			releaseRead()
			select {
			case err := <-readDone:
				if err != nil && !errors.Is(err, reconstore.ErrConflict) {
					t.Fatal(err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("older detail did not settle")
			}
			if compatible {
				accepted := generationBinding(f, oldRelay)
				if effect := lifecycleEffect(f, accepted.Effects[0]); effect.Native.Previous != fresh.Effect.Key.ID() || accepted.Read.Sequence != before.Allocated {
					t.Fatal("captured read failed to follow a compatible successor")
				}
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(oldRelay, assignment.EventDelivered)
				followupStarts(t, f.x, 3)
				return
			}
			if !reflect.DeepEqual(lifecycleEffect(f, fresh.Effect.Key.ID()), fresh) || len(f.wakeEffects(assignment.EffectPending)) != 0 {
				t.Fatal("pre-generation detail withdrew, seeded or compared coverage on the new wait")
			}
			if !provisional && after.Allocated <= before.Allocated {
				t.Fatal("exact Slack coverage did not join the authenticated detail ordering")
			}
			if rec := f.state().Records[oldRelay.Key()].Value.(reconstore.Recipient); terminalRelayRecipient(rec) {
				t.Fatal("pre-generation detail settled an uncaptured native obligation")
			}
			if provisional {
				lifecycleRead(f, false)
				fresh = lifecycleEffect(f, fresh.Effect.Key.ID())
				if fresh.Native.Coverage.Reader != reader {
					t.Fatal("new read did not establish the provisional baseline")
				}
				f.setDiscussion("One eligible discussion after the fresh wait")
			}
			f.restart()
			next := f.relay()
			lifecycleRead(f, false)
			binding := generationBinding(f, next)
			if wake := lifecycleEffect(f, binding.Effects[0]); wake.Native.Previous != fresh.Effect.Key.ID() {
				t.Fatal("legitimate change did not use the fresh subscription")
			}
			f.start()
			lifecycleRead(f, false)
			f.assertRelay(next, assignment.EventDelivered)
			followupStarts(t, f.x, 3)
		})
	}
}

func nativeObservationCursor(f *wakeRevisionFixture, scope reconstore.ScanScope) reconstore.ScanCursor {
	f.Helper()
	state, _, err := f.store.Snapshot(f.Context(), reconstore.Scope{Records: []reconstore.RecordKey{scope.Key()}})
	if err != nil {
		f.Fatal(err)
	}
	cursor, ok := state.Records[scope.Key()].Value.(reconstore.ScanCursor)
	if !ok || cursor.Scope != scope {
		f.Fatal("missing exact detail cursor")
	}
	return cursor
}

func TestWakeLifecyclePreparedObservationBeforeReplacement(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	relay := f.relay()
	var closed atomic.Bool
	lifecycleIssue(f, &closed)
	prepared, proceed := make(chan struct{}), make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	t.Cleanup(unblock)
	var gated atomic.Bool
	f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
		for _, row := range delta.Records {
			wake, ok := row.Value.(reconstore.ThreadEffect)
			if ok && wake.Native != nil && wake.Effect.State == assignment.EffectPending &&
				wake.Native.Trigger.Subject.Number == 31 && gated.CompareAndSwap(false, true) {
				close(prepared)
				<-proceed
				break
			}
		}
		return nil
	}}
	readDone := make(chan error, 1)
	go func() { readDone <- f.scan() }()
	select {
	case <-prepared:
	case err := <-readDone:
		t.Fatalf("positive observation missed its write barrier: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("positive observation missed its write barrier")
	}
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING issue #32")
	reply := withdrawRevisionReply(f, "104.1")
	f.start()
	var fresh reconstore.ThreadEffect
	for _, head := range newestNativeThreads(f.state(), relay.Member) {
		fresh = head
	}
	if fresh.Native == nil || fresh.Native.Coverage.Subject.Number != 32 || f.recipient(reply).State != assignment.EventDelivered {
		t.Fatal("fixture did not establish the distinct replacement")
	}
	unblock()
	select {
	case err := <-readDone:
		if !errors.Is(err, reconstore.ErrConflict) {
			t.Fatalf("want conflict for the replaced head, got %v", err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("prepared observation did not finish")
	}
	if len(f.wakeEffects(assignment.EffectPending)) != 0 || !reflect.DeepEqual(lifecycleEffect(f, fresh.Effect.Key.ID()), fresh) {
		t.Fatal("prepared observation wrote work after the subscription was replaced")
	}
	f.start()
	followupStarts(t, f.x, 2)
}
