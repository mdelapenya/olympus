package supervisor

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func atomicWait(f *wakeRevisionFixture, root string) reconstore.ThreadEffect {
	f.Helper()
	for thread, wait := range newestNativeThreads(f.state(), f.rt.owner.member(f.x.Policy.Handle)) {
		if thread.Root == root {
			return wait
		}
	}
	f.Fatal("missing native subscription")
	return reconstore.ThreadEffect{}
}

func atomicDetailScope(f *wakeRevisionFixture, wait reconstore.ThreadEffect) reconstore.ScanScope {
	return reconciliationScope(detailScope(wait.Effect.Key.Thread.Member,
		reconciliationRepo{key: wait.Native.Interest.Repo, reader: wait.Native.Coverage.Reader}, wait.Native.Interest))
}

func blockAtomicIssue(f *wakeRevisionFixture, body string) (<-chan struct{}, func()) {
	f.Helper()
	entered, proceed := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	f.Cleanup(unblock)
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/repos/sample/service/issues/31" || !blocked.CompareAndSwap(false, true) {
			return transport.RoundTrip(req)
		}
		close(entered)
		select {
		case <-proceed:
			return response(body), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	return entered, unblock
}

func awaitAtomicBarrier(t *testing.T, entered <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("operation missed the barrier: %v", err)
	case <-time.After(8 * time.Second):
		t.Fatal("operation missed the barrier")
	}
}

const atomicClosedIssue = `{"number":31,"state":"closed","user":{"login":"writer"},"labels":[]}`

func TestWakeAtomicLateWithdrawalAcrossBaseline(t *testing.T) {
	for _, mode := range []string{"scheduled", "targeted", "late-open", "incomplete"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			original := atomicWait(f, f.roots[0].Ts)
			scope := atomicDetailScope(f, original)
			relay := f.relay()
			body := atomicClosedIssue
			if mode == "late-open" {
				body = `{"number":31,"state":"open","user":{"login":"writer"},"labels":[{"name":"owner:reader"}]}`
			} else if mode == "incomplete" {
				body = `{"number":31,"state":"closed","labels":[]}`
			}
			readEntered, release := blockAtomicIssue(f, body)
			readDone := make(chan error, 1)
			go func() {
				if mode == "targeted" {
					readDone <- f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f)
					return
				}
				readDone <- f.scan()
			}()
			awaitAtomicBarrier(t, readEntered, readDone)
			oldRead := nativeObservationCursor(f, scope).Allocated
			newRoot := message{Ts: "105.1", User: "U1", Text: "<@U2> Please handle this independently.", ReplyCountKnown: true}
			f.roots = append(f.roots, newRoot)
			f.capture()
			f.start()
			fresh := atomicWait(f, newRoot.Ts)
			newRead := nativeObservationCursor(f, scope).Allocated
			if fresh.Native.Coverage.Reader != original.Native.Coverage.Reader || newRead <= oldRead ||
				f.recipient(newRoot).State != assignment.EventDelivered {
				t.Fatal("fixture did not establish the independent baseline in the same detail scope")
			}
			release()
			select {
			case err := <-readDone:
				if err != nil && !errors.Is(err, reconstore.ErrConflict) && !errors.Is(err, unavailable) {
					t.Fatal(err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("deferred read did not return")
			}
			negative := mode == "scheduled" || mode == "targeted"
			after := lifecycleEffect(f, original.Effect.Key.ID())
			if after.Native.Withdrawn != negative || !reflect.DeepEqual(lifecycleEffect(f, fresh.Effect.Key.ID()), fresh) {
				t.Fatal("delayed evidence changed the wrong subscription or lost an observed closure")
			}
			if negative {
				proof := after.Native.Withdrawal
				if proof.Read.Scope != scope || proof.Read.Epoch != f.metadata.Epoch || proof.Read.Sequence != oldRead {
					t.Fatal("withdrawal lost its obsolete but verified scoped read")
				}
			} else if after.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{}) {
				t.Fatal("open or incomplete detail admitted a withdrawal")
			}
			if row := f.state().Records[relay.Key()].Value.(reconstore.Recipient); terminalRelayRecipient(row) {
				t.Fatal("superseded detail settled the captured relay receipt")
			}
			f.restart()
			f.setDiscussion("One eligible update after the independent baseline")
			next := f.relay()
			lifecycleRead(f, false)
			if negative {
				binding := generationBinding(f, next)
				if effect := lifecycleEffect(f, binding.Effects[0]); effect.Native.Previous != fresh.Effect.Key.ID() {
					t.Fatal("late closure allowed work on the withdrawn original subscription")
				}
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(next, assignment.EventDelivered)
				followupStarts(t, f.x, 3)
			}
		})
	}
}

func TestWakeAtomicWithdrawalSweepsNewPending(t *testing.T) {
	for _, retry := range []bool{false, true} {
		name := "obsolete-negative"
		if retry {
			name = "fresh-scheduled-retry"
		}
		t.Run(name, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			root := atomicWait(f, f.roots[0].Ts)
			scope := atomicDetailScope(f, root)
			relay := f.relay()
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			entered, release := blockAtomicIssue(f, atomicClosedIssue)
			var originalRead atomic.Uint64
			if retry {
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						if wait, ok := row.Value.(reconstore.ThreadEffect); ok && wait.Native != nil && wait.Native.Withdrawal.Read.Sequence == originalRead.Load() &&
							wait.Native.Withdrawal.Read != (reconstore.ReadToken{}) {
							return reconstore.ErrConflict
						}
					}
					return nil
				}}
			}
			done := make(chan error, 1)
			go func() { done <- f.scan() }()
			awaitAtomicBarrier(t, entered, done)
			n1 := nativeObservationCursor(f, scope).Allocated
			originalRead.Store(n1)
			lifecycleRead(f, true)
			binding := generationBinding(f, relay)
			pending := lifecycleEffect(f, binding.Effects[0])
			n2 := binding.Read.Sequence
			if n2 <= n1 || pending.Native.Observation != binding.Read || pending.Effect.State != assignment.EffectPending {
				t.Fatal("targeted read did not create an exact wake after the scheduled capture")
			}
			closed.Store(true)
			release()
			awaitWithdrawRace(t, done)
			anchor := lifecycleEffect(f, root.Effect.Key.ID())
			retired := lifecycleEffect(f, binding.Effects[0])
			if !anchor.Native.Withdrawn || retired.Effect.State != assignment.EffectCancelled || retired.Native.Nonce != pending.Native.Nonce {
				t.Fatal("withdrawal failed to sweep the newly pending exact wake")
			}
			if retry {
				proof := lifecycleCancelled(f, binding.Effects[0])
				if proof.Read.Sequence <= n2 || proof.Read != anchor.Native.Withdrawal.Read {
					t.Fatal("replacement observation did not cancel the exact wake in its newer read")
				}
			} else if anchor.Native.Withdrawal.Read.Sequence != n1 || retired.Effect.Proof != nativeWakeWithdrawalProof(anchor, retired) {
				t.Fatal("obsolete negative lacked a durable generation-bound no-start proof")
			}
			f.assertRelay(relay, assignment.EventRejected)
			closed.Store(false)
			f.restart()
			lifecycleRead(f, false)
			f.assertRelay(relay, assignment.EventRejected)
			if !reflect.DeepEqual(lifecycleEffect(f, binding.Effects[0]), retired) {
				t.Fatal("reopening or replay changed the exact no-start result")
			}
			f.start()
			followupStarts(t, f.x, 1)
		})
	}
}

func TestWakeAtomicAuthorizedStartAndExpiry(t *testing.T) {
	for _, mode := range []string{"withdrawal-first", "dispatch-first", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			root := atomicWait(f, f.roots[0].Ts)
			scope := atomicDetailScope(f, root)
			relay := f.relay()
			lifecycleRead(f, false)
			binding := generationBinding(f, relay)
			wake := lifecycleEffect(f, binding.Effects[0])
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			startEntered, releaseStart := make(chan struct{}), make(chan struct{})
			var release sync.Once
			proceed := func() { release.Do(func() { close(releaseStart) }) }
			t.Cleanup(proceed)
			if mode == "withdrawal-first" {
				var held atomic.Bool
				transport := f.x.svc.client.Transport
				f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/repos/sample/service/issues/31/comments" && held.CompareAndSwap(false, true) {
						close(startEntered)
						select {
						case <-releaseStart:
						case <-req.Context().Done():
							return nil, req.Context().Err()
						}
					}
					return transport.RoundTrip(req)
				})
			} else {
				f.rt.owner.writer = expiryDispatchWriter{Writer: f.store, after: func(ctx context.Context, _ reconstore.ThreadEffect) error {
					close(startEntered)
					if mode == "expiry" {
						<-ctx.Done()
						return nil
					}
					select {
					case <-releaseStart:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}}
			}
			startDone := make(chan error, 1)
			go func() { startDone <- f.execute() }()
			awaitAtomicBarrier(t, startEntered, startDone)
			released := nativeObservationCursor(f, scope).Allocated
			closed.Store(true)
			negativeDone := make(chan error, 1)
			go func() { negativeDone <- f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f) }()
			if mode == "withdrawal-first" {
				awaitWithdrawRace(t, negativeDone)
			} else {
				deadline := time.After(4 * time.Second)
				for {
					current := lifecycleEffect(f, root.Effect.Key.ID())
					if current.Native.Withdrawal != (reconstore.NativeWaitWithdrawal{}) {
						if current.Native.Withdrawn || current.Native.Withdrawal.Read.Sequence <= released || released <= binding.Read.Sequence ||
							lifecycleEffect(f, binding.Effects[0]).Effect.State != assignment.EffectDispatched {
							t.Fatal("withdrawal became effective while the dispatch gate was owned")
						}
						break
					}
					select {
					case err := <-negativeDone:
						t.Fatalf("withdrawal missed the durable admission barrier: %v", err)
					case <-deadline:
						t.Fatal("withdrawal admission did not reach the durable generation")
					case <-time.After(15 * time.Millisecond):
					}
				}
			}
			proceed()
			select {
			case err := <-startDone:
				if mode == "expiry" && !errors.Is(err, assignment.ErrStale) ||
					mode == "dispatch-first" && err != nil ||
					mode == "withdrawal-first" && err != nil && !errors.Is(err, reconstore.ErrConflict) && !errors.Is(err, assignment.ErrStale) {
					t.Fatalf("unexpected release result: %v", err)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("release did not finish")
			}
			if mode != "withdrawal-first" {
				awaitWithdrawRace(t, negativeDone)
			}
			closed.Store(false)
			f.restart()
			lifecycleRead(f, false)
			settled := lifecycleEffect(f, binding.Effects[0])
			if settled.Native.Nonce != wake.Native.Nonce || !nativeWaitWithdrawn(f.state(), settled) && mode == "dispatch-first" {
				t.Fatal("withdrawal changed the nonce or reactivated an authorized result")
			}
			if mode == "dispatch-first" {
				f.assertRelay(relay, assignment.EventDelivered)
				followupStarts(t, f.x, 2)
			} else {
				f.assertRelay(relay, assignment.EventRejected)
				if settled.Effect.State != assignment.EffectCancelled || mode == "expiry" && settled.Effect.Proof != nativeThreadLocalRefusalProof(settled) {
					t.Fatal("proof of no local start failed to settle the exact revoked wake")
				}
				f.start()
				followupStarts(t, f.x, 1)
			}
		})
	}
}

func TestWakeAtomicAdmittedWithdrawalSurvivesRestart(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	root := atomicWait(f, f.roots[0].Ts)
	relay := f.relay()
	lifecycleRead(f, false)
	binding := generationBinding(f, relay)
	var closed atomic.Bool
	lifecycleIssue(f, &closed)
	interruptedCommit := errors.New("stop after admitting withdrawal")
	f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
		for _, row := range delta.Records {
			if wait, ok := row.Value.(reconstore.ThreadEffect); ok && wait.Key() == root.Key() && wait.Native.Withdrawn {
				return interruptedCommit
			}
		}
		return nil
	}}
	closed.Store(true)
	if err := f.scan(); !errors.Is(err, interruptedCommit) {
		t.Fatalf("want interrupted application after durable admission, got %v", err)
	}
	admitted := lifecycleEffect(f, root.Effect.Key.ID())
	if admitted.Native.Withdrawn || admitted.Native.Withdrawal == (reconstore.NativeWaitWithdrawal{}) {
		t.Fatal("fixture did not leave a durable pending withdrawal")
	}
	raw, err := f.store.Export(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	archive, err := reconstore.Initialize(t.Context(), e2eDatabase(t), f.metadata)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if err := archive.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	state, _, err := archive.Snapshot(t.Context(), reconstore.Scope{Members: []assignment.MemberKey{relay.Member}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(state.Records[root.Key()].Value, admitted) {
		t.Fatal("archive lost the admitted read")
	}
	f.restart()
	closed.Store(false)
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventRejected)
	if proof := lifecycleCancelled(f, binding.Effects[0]); proof.Read != admitted.Native.Withdrawal.Read {
		t.Fatal("restart did not use the already admitted withdrawal")
	}
	followupStarts(t, f.x, 1)
}
