package supervisor

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func lifecycleIssue(f *wakeRevisionFixture, closed *atomic.Bool) {
	transport := f.x.svc.client.Transport
	var provider sync.Mutex
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		provider.Lock()
		defer provider.Unlock()
		switch {
		case req.URL.Path == "/repos/sample/service/issues/31" && closed.Load():
			return response(`{"number":31,"state":"closed","user":{"login":"writer"},"labels":[]}`), nil
		case req.URL.Path == "/repos/sample/service/issues/32":
			return response(`{"number":32,"state":"open","user":{"login":"writer"},"labels":[{"name":"owner:reader"}]}`), nil
		case req.URL.Path == "/repos/sample/service/issues/32/comments":
			return response("[]"), nil
		default:
			return transport.RoundTrip(req)
		}
	})
}

func lifecycleRead(f *wakeRevisionFixture, targeted bool) {
	f.Helper()
	if targeted {
		if err := f.rt.slackEngine(f.x.f).consumeGithub(f.Context(), f.x.svc, f.x.f); err != nil {
			f.Fatal(err)
		}
	} else if err := f.scan(); err != nil {
		f.Fatal(err)
	}
}

func lifecycleEffect(f *wakeRevisionFixture, id assignment.EffectID) reconstore.ThreadEffect {
	f.Helper()
	effect, ok := f.state().Records[reconstore.ThreadEffectKey(id)].Value.(reconstore.ThreadEffect)
	if !ok {
		f.Fatal("missing bound effect")
	}
	return effect
}

func lifecycleCancelled(f *wakeRevisionFixture, id assignment.EffectID) reconstore.NativeWakeCancellation {
	f.Helper()
	effect := lifecycleEffect(f, id)
	if effect.Effect.State != assignment.EffectCancelled || effect.Native.Cancellation == (reconstore.NativeWakeCancellation{}) ||
		effect.Effect.Proof != reconstore.NativeWakeCancellationProof(effect) {
		f.Fatal("expected exact read-bound pre-start cancellation")
	}
	return effect.Native.Cancellation
}

func TestWakeLifecycleClosure(t *testing.T) {
	for _, mode := range []string{"confirmed-scheduled", "confirmed-targeted", "projected", "refused", "unstarted", "mixed-pending", "mixed-ambiguous", "write-failure", "wrong-reader"} {
		t.Run(mode, func(t *testing.T) {
			var f *wakeRevisionFixture
			var relay reconstore.Recipient
			mixed := strings.HasPrefix(mode, "mixed-")
			var starts int
			if mode == "refused" {
				setup := newRefusalReplayFixture(t, false)
				f, relay, starts = setup.wakeRevisionFixture, setup.relayReceipt, 1
			} else {
				f, _ = expiryIssueFixture(t, mixed)
				relay, starts = f.relay(), len(f.roots)
				lifecycleRead(f, false)
			}
			link := reconstore.NativeWake{Delivery: relay.Delivery, Member: relay.Member}
			binding := f.state().Records[link.Key()].Value.(reconstore.NativeWake)
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			want := assignment.EventRejected
			switch mode {
			case "confirmed-scheduled", "confirmed-targeted", "projected", "wrong-reader", "mixed-pending", "mixed-ambiguous":
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
				f.start()
				starts++
				if !mixed {
					want = assignment.EventDelivered
				}
			}
			var already, legacy, unbound reconstore.Recipient
			if mode == "projected" {
				lifecycleRead(f, false)
				already = generationReceipt(f, relay, assignment.EventDelivered)
				legacy = f.relay()
				if err := f.rt.owner.slackDisposition(t.Context(), legacy, assignment.EventQueued, legacyNativeWakeReason); err != nil {
					t.Fatal(err)
				}
				unbound = f.relay()
			}
			if mode == "mixed-ambiguous" {
				f.breakStream()
				if err := f.execute(); !errors.Is(err, interrupted) {
					t.Fatalf("want ambiguous second effect, got %v", err)
				}
				starts++
				want = assignment.EventPending
			}
			closed.Store(true)
			f.restart()
			if mode == "write-failure" {
				fault := errors.New("stop before cancellation commit")
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						if e, ok := row.Value.(reconstore.ThreadEffect); ok && e.Native.Cancellation != (reconstore.NativeWakeCancellation{}) {
							return fault
						}
					}
					return nil
				}}
				if err := f.scan(); !errors.Is(err, fault) {
					t.Fatalf("expected cancellation failure, got %v", err)
				}
				generationReceipt(f, relay, assignment.EventQueued)
				f.restart()
			}
			if mode == "wrong-reader" {
				pins := f.rt.config.Members[f.x.Policy.Handle].Readers
				base := pins[f.x.Policy.Repo]
				changed := base
				changed.App++
				pins[f.x.Policy.Repo] = changed
				f.restart()
				lifecycleRead(f, false)
				generationReceipt(f, relay, assignment.EventPending)
				pins[f.x.Policy.Repo] = base
				f.restart()
			}
			lifecycleRead(f, mode == "confirmed-targeted")
			f.assertRelay(relay, want)
			if mode == "projected" {
				for _, recipient := range []reconstore.Recipient{legacy, unbound} {
					if generationReceipt(f, recipient, assignment.EventRejected).Reason != "issue-closed" {
						t.Fatal("closure did not independently settle an unbound receipt")
					}
				}
			}
			got := generationReceipt(f, relay, want)
			if mode == "projected" && got != already {
				t.Fatal("closure rewrote already-projected delivery")
			}
			for _, id := range binding.Effects {
				effect := lifecycleEffect(f, id)
				if effect.Effect.State == assignment.EffectPending {
					t.Fatal("closed issue retained a proven unstarted effect")
				}
				if effect.Effect.State == assignment.EffectCancelled && mode != "refused" {
					c := lifecycleCancelled(f, id)
					if c.Observed != (reconstore.NativeThreadTarget{}) || c.Read.Sequence <= binding.Read.Sequence {
						t.Fatal("closure cancellation lacks exact newer detail evidence")
					}
				}
				if effect.Effect.State == assignment.EffectDispatched && mode != "mixed-ambiguous" {
					t.Fatal("unexpected uncertain attempt")
				}
			}
			f.restart()
			lifecycleRead(f, false)
			if got != generationReceipt(f, relay, want) {
				t.Fatal("replay rewrote exact receipt")
			}
			followupStarts(t, f.x, starts)
		})
	}
}

func TestWakeLifecycleClosureDuringStream(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	relay := f.relay()
	lifecycleRead(f, false)
	var closed atomic.Bool
	lifecycleIssue(f, &closed)
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
	path := filepath.Join(f.x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	gated := strings.Replace(string(script), " echo '{\"type\":\"item.completed\"", ` : > "$HOME/stream-ready"
 while [ ! -f "$HOME/stream-release" ]; do /bin/sleep 0.02; done
 echo '{"type":"item.completed"`, 1)
	if gated == string(script) || os.WriteFile(path, []byte(gated), 0700) != nil {
		t.Fatal("could not gate fixture stream")
	}
	release := func() { _ = os.WriteFile(filepath.Join(f.x.f.dir, "stream-release"), nil, 0600) }
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- f.execute() }()
	timeout := time.After(8 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.x.f.dir, "stream-ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("fixture exited before closure: %v", err)
		case <-timeout:
			t.Fatal("fixture stream did not reach barrier")
		case <-time.After(20 * time.Millisecond):
		}
	}
	closed.Store(true)
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventPending)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.restart()
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventDelivered)
	followupStarts(t, f.x, 2)
}

func TestWakeLifecycleSupersession(t *testing.T) {
	for _, mode := range []string{"waiting", "completes", "recurs-via-change", "recurs-via-baseline"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			first := f.relay()
			lifecycleRead(f, false)
			old := generationBinding(f, first)
			original := f.comments
			f.setDiscussion("Changed content before the first wake could start")
			if mode == "recurs-via-baseline" {
				f.comments = []feedback{}
			}
			f.start() // Release validation alone cannot prove ordered supersession.
			if lifecycleEffect(f, old.Effects[0]).Effect.State != assignment.EffectPending {
				t.Fatal("release mismatch consumed a wake without a covered detail observation")
			}
			f.beforeComments = func(context.Context) error { return unavailable }
			if err := f.scan(); !errors.Is(err, unavailable) {
				t.Fatalf("want incomplete provider evidence, got %v", err)
			}
			if lifecycleEffect(f, old.Effects[0]).Effect.State != assignment.EffectPending {
				t.Fatal("unavailable detail cancelled an obligation")
			}
			f.beforeComments = nil
			second := f.relay()
			lifecycleRead(f, false)
			generationReceipt(f, first, assignment.EventRejected)
			proof := lifecycleCancelled(f, old.Effects[0])
			if proof.Read.Sequence <= old.Read.Sequence || proof.Observed == old.Target {
				t.Fatal("missing newer snapshot in supersession proof")
			}
			f.restart()
			latest := second
			if strings.HasPrefix(mode, "recurs-") {
				if mode == "recurs-via-change" {
					generationReceipt(f, second, assignment.EventQueued)
				} else {
					generationReceipt(f, second, assignment.EventDelivered)
				}
				f.comments = original
				latest = f.relay()
				lifecycleRead(f, true)
				next := generationBinding(f, latest)
				if next.Target != old.Target || next.Effects[0] == old.Effects[0] ||
					lifecycleEffect(f, next.Effects[0]).Native.Previous != lifecycleEffect(f, old.Effects[0]).Native.Previous {
					t.Fatal("recurrence did not get a fresh intent under the same wait")
				}
			}
			if mode == "completes" {
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
			}
			f.start()
			f.restart()
			lifecycleRead(f, false)
			f.assertRelay(latest, assignment.EventDelivered)
			generationReceipt(f, first, assignment.EventRejected)
			if mode == "recurs-via-change" {
				generationReceipt(f, second, assignment.EventRejected)
			}
			if lifecycleCancelled(f, old.Effects[0]) != proof {
				t.Fatal("replay changed exact prior no-start evidence")
			}
			followupStarts(t, f.x, 2)
		})
	}
}

func TestWakeLifecycleConfirmedSuccessor(t *testing.T) {
	for _, mode := range []string{"completes", "retargets", "inherits", "plain-poll", "plain-targeted-legacy"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := expiryIssueFixture(t, false)
			first := f.relay()
			lifecycleRead(f, false)
			binding := generationBinding(f, first)
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			switch mode {
			case "completes":
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
			case "plain-poll":
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING")
			case "plain-targeted-legacy":
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING for another event")
			case "retargets":
				setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING issue #32")
			}
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			if f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("expected independently eligible Slack successor")
			}
			f.restart()
			if mode == "plain-poll" {
				f.beforeComments = func(context.Context) error { return unavailable }
				if err := f.scan(); !errors.Is(err, unavailable) {
					t.Fatalf("want incomplete provider evidence, got %v", err)
				}
				if lifecycleEffect(f, binding.Effects[0]).Effect.State != assignment.EffectPending {
					t.Fatal("incomplete detail cancelled a pending wake")
				}
				f.beforeComments = nil
			}
			lifecycleRead(f, mode == "plain-targeted-legacy")
			if mode == "inherits" {
				f.assertRelay(first, assignment.EventQueued)
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(first, assignment.EventDelivered)
				followupStarts(t, f.x, 3)
				return
			}
			f.assertRelay(first, assignment.EventRejected)
			c := lifecycleCancelled(f, binding.Effects[0])
			if c.Observed != binding.Target || c.Read.Sequence <= binding.Read.Sequence || c.Successor == (assignment.EffectID{}) {
				t.Fatal("unchanged discussion cancellation lacked the confirmed successor")
			}
			successor := lifecycleEffect(f, c.Successor)
			if successor.Effect.Authority.Recipient.Source.Slack.MessageTS != reply.Ts {
				t.Fatal("cancellation did not identify exact ending or retargeting successor")
			}
			if strings.HasPrefix(mode, "plain-") {
				if !successor.Native.Waiting || successor.Native.Interest != (assignment.Subject{}) ||
					successor.Native.Coverage != (reconstore.NativeThreadTarget{}) || successor.Native.Trigger != (reconstore.NativeThreadTarget{}) {
					t.Fatal("plain wait unexpectedly retained a forge target")
				}
				waitEndReplay(f, first, binding, c)
			}
			followupStarts(t, f.x, 2)
		})
	}
}

func TestWakeLifecycleInheritedForgeCoverage(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	applied := f.relay()
	lifecycleRead(f, false)
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(applied, assignment.EventDelivered)
	for _, timestamp := range []string{"", "104.1", "106.1"} {
		if timestamp != "" {
			reply := withdrawRevisionReply(f, timestamp)
			f.start()
			if f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("independent Slack reply did not complete")
			}
		}
		duplicate := f.relay()
		f.restart()
		lifecycleRead(f, false)
		f.assertRelay(duplicate, assignment.EventPending)
		key := (reconstore.NativeWake{Delivery: duplicate.Delivery, Member: duplicate.Member}).Key()
		if f.state().Records[key].Value != nil {
			t.Fatal("inherited forge coverage was credited to an unassociated hint")
		}
	}
	followupStarts(t, f.x, 4)
	f.setDiscussion("Later verified change")
	newer := f.relay()
	lifecycleRead(f, false)
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(newer, assignment.EventDelivered)
	followupStarts(t, f.x, 5)
}

func TestWakeLifecycleWithdrawal(t *testing.T) {
	f, owner := expiryIssueFixture(t, false)
	older := f.relay()
	lifecycleRead(f, false)
	original := generationBinding(f, older)
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
	withdrawRevisionReply(f, "104.1")
	f.start()
	*owner = "removed"
	f.restart()
	lifecycleRead(f, false)
	f.assertRelay(older, assignment.EventRejected)
	if c := lifecycleCancelled(f, original.Effects[0]); c.Observed != (reconstore.NativeThreadTarget{}) {
		t.Fatal("withdrawal should name a complete disqualification read")
	}
	followupStarts(t, f.x, 2)
}

func TestWakeLifecyclePullClosure(t *testing.T) {
	f := newWakeRevisionFixture(t)
	f.capture()
	f.start()
	f.setDiscussion("Discussion before the pull closes")
	relay := f.relay()
	lifecycleRead(f, false)
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING #31", "OLYMPUS COMPLETE")
	f.start()
	f.x.rows[0].State = "closed"
	f.restart()
	lifecycleRead(f, true)
	f.assertRelay(relay, assignment.EventDelivered)
	followupStarts(t, f.x, 2)
}

type lifecycleLostReceiptWriter struct{ wakeRevisionWriter }

func (w lifecycleLostReceiptWriter) Receipt(context.Context, reconstore.ChangeID) (reconstore.CommitReceipt, bool, error) {
	return reconstore.CommitReceipt{}, false, unavailable
}

func TestWakeLifecycleLostCommitAndArchive(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	before := f.relay()
	lifecycleRead(f, false)
	a := generationBinding(f, before)
	f.setDiscussion("New discussion under an accepted read")
	after := f.relay()
	f.rt.owner.writer = lifecycleLostReceiptWriter{wakeRevisionWriter{Writer: f.store, after: func(delta reconstore.Delta) error {
		for _, row := range delta.Records {
			if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Native.Cancellation != (reconstore.NativeWakeCancellation{}) {
				return reconstore.ErrUnknownCommit
			}
		}
		return nil
	}}}
	if err := f.scan(); !errors.Is(err, reconstore.ErrUnknownCommit) {
		t.Fatalf("want ambiguous write response, got %v", err)
	}
	generationReceipt(f, before, assignment.EventQueued)
	generationReceipt(f, after, assignment.EventPending)
	f.restart()
	proof := lifecycleCancelled(f, a.Effects[0])
	b := generationBinding(f, after)
	f.start()
	lifecycleRead(f, false)
	generationReceipt(f, before, assignment.EventRejected)
	f.assertRelay(after, assignment.EventDelivered)
	raw, err := f.store.Export(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	restored, err := reconstore.Initialize(t.Context(), e2eDatabase(t), f.metadata)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := restored.Import(t.Context(), raw); err != nil {
		t.Fatal(err)
	}
	state, _, err := restored.Snapshot(t.Context(), reconstore.Scope{Members: []assignment.MemberKey{before.Member}})
	if err != nil {
		t.Fatal(err)
	}
	cancelled := state.Records[reconstore.ThreadEffectKey(a.Effects[0])].Value.(reconstore.ThreadEffect)
	finished := state.Records[reconstore.ThreadEffectKey(b.Effects[0])].Value.(reconstore.ThreadEffect)
	if cancelled.Native.Cancellation != proof || cancelled.Effect.Proof != reconstore.NativeWakeCancellationProof(cancelled) ||
		finished.Effect.State != assignment.EffectConfirmed || finished.Native.Observation != b.Read {
		t.Fatal("archive did not preserve cancellation proof or accepting observation")
	}
	followupStarts(t, f.x, 2)
}

func TestWakeLifecycleOverlappingObservation(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	relay := f.relay()
	lifecycleRead(f, false)
	bound := generationBinding(f, relay)
	entered, proceed := make(chan struct{}), make(chan struct{})
	var blocked atomic.Bool
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/issues/31/comments" && blocked.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-proceed:
				return response(`[{"id":550,"body":"Stale conflicting discussion","user":{"login":"writer"}}]`), nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return transport.RoundTrip(req)
	})
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	t.Cleanup(unblock)
	done := make(chan error, 1)
	go func() { done <- f.scan() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("scheduled observation did not reach provider barrier: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("scheduled observation did not reach provider barrier")
	}
	lifecycleRead(f, true)
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if effect := lifecycleEffect(f, bound.Effects[0]); effect.Effect.State != assignment.EffectPending ||
		len(f.wakeEffects(assignment.EffectPending)) != 1 {
		t.Fatal("superseded detail cancelled the original effect or created stale work")
	}
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventDelivered)
	followupStarts(t, f.x, 2)
}

func waitEndReplay(f *wakeRevisionFixture, recipient reconstore.Recipient, binding reconstore.NativeWake, cancellation reconstore.NativeWakeCancellation) {
	f.Helper()
	terminal := generationReceipt(f, recipient, assignment.EventRejected)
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
	f.assertRelay(recipient, assignment.EventRejected)
	after := generationBinding(f, recipient)
	if generationReceipt(f, recipient, assignment.EventRejected) != terminal ||
		after.Read != binding.Read || after.Target != binding.Target || after.Effects[0] != binding.Effects[0] ||
		lifecycleCancelled(f, binding.Effects[0]) != cancellation {
		f.Fatal("restart or duplicate input changed exact cancellation evidence")
	}
}

func waitEndArchive(f *wakeRevisionFixture, recipient reconstore.Recipient, binding reconstore.NativeWake, cancellation reconstore.NativeWakeCancellation) {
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
	wake, _ := state.Records[reconstore.ThreadEffectKey(binding.Effects[0])].Value.(reconstore.ThreadEffect)
	copy, _ := state.Records[recipient.Key()].Value.(reconstore.Recipient)
	association, ok := state.Records[binding.Key()].Value.(reconstore.NativeWake)
	if wake.Native == nil || wake.Native.Cancellation != cancellation ||
		wake.Effect.Proof != reconstore.NativeWakeCancellationProof(wake) ||
		copy != generationReceipt(f, recipient, assignment.EventRejected) ||
		!ok || association.Read != binding.Read || association.Effects[0] != binding.Effects[0] {
		f.Fatal("archive lost exact wake, cancellation or recipient evidence")
	}
}

func TestWakeLifecycleBootBoundary(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	relay := f.relay()
	lifecycleRead(f, false)
	binding := generationBinding(f, relay)
	wake := lifecycleEffect(f, binding.Effects[0])
	path := filepath.Join(f.x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	freshID := "11111111-2222-4333-8444-666666666666"
	next := strings.ReplaceAll(string(script), nativeID, freshID)
	if next == string(script) {
		t.Fatal("fixture script missing original boot and session ID")
	}
	if err := os.WriteFile(path, []byte(next), 0700); err != nil {
		t.Fatal(err)
	}
	reply := withdrawRevisionReply(f, "104.1")
	f.start()
	f.restart()
	successor := newestNativeThreads(f.state(), relay.Member)[wake.Effect.Key.Thread]
	if successor.Native == nil || successor.Native.Session != freshID || successor.Native.Interest != binding.Target.Subject ||
		successor.Native.Boot == wake.Native.Boot || f.recipient(reply).State != assignment.EventDelivered {
		t.Fatal("fixture did not persist the verified successor")
	}
	if log := followupStarts(t, f.x, 2); strings.Contains(log, "exec resume --json "+nativeID) {
		t.Fatal("new boot reused the old native session")
	}
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventRejected)
	proof := lifecycleCancelled(f, binding.Effects[0])
	if proof.Observed != binding.Target || proof.Successor != successor.Effect.Key.ID() || proof.Read.Sequence <= binding.Read.Sequence {
		t.Fatal("boot replacement lacked a positive newer same-scope read")
	}
	waitEndReplay(f, relay, binding, proof)
	waitEndArchive(f, relay, binding, proof)

	f.setDiscussion("Fresh discussion for the successor")
	newer := f.relay()
	lifecycleRead(f, false)
	f.assertRelay(newer, assignment.EventQueued)
	f.start()
	lifecycleRead(f, false)
	f.assertRelay(newer, assignment.EventDelivered)
	generationReceipt(f, relay, assignment.EventRejected)
	followupStarts(t, f.x, 3)
}

func TestWakeLifecycleClearedProvisionalTarget(t *testing.T) {
	f, _ := expiryIssueFixture(t, false)
	relay := f.relay()
	lifecycleRead(f, false)
	binding := generationBinding(f, relay)
	original := lifecycleEffect(f, binding.Effects[0])
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING issue #32")
	entered, proceed := make(chan struct{}), make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(proceed) }) }
	t.Cleanup(unblock)
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/repos/sample/service/issues/32" {
			return transport.RoundTrip(req)
		}
		close(entered)
		select {
		case <-proceed:
			return response(`{"number":32,"state":"open","user":{"login":"writer"},"labels":[]}`), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	})
	reply := withdrawRevisionReply(f, "104.1")
	done := make(chan error, 1)
	go func() { done <- f.execute() }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("successor did not reach provisional coverage: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("successor did not reach provisional coverage")
	}
	successor := newestNativeThreads(f.state(), relay.Member)[original.Effect.Key.Thread]
	if successor.Native == nil || successor.Native.Interest.Number != 32 || successor.Native.Coverage != (reconstore.NativeThreadTarget{}) ||
		f.recipient(reply).State != assignment.EventDelivered {
		t.Fatal("coverage barrier did not leave a confirmed provisional successor")
	}
	lifecycleRead(f, true)
	f.assertRelay(relay, assignment.EventRejected)
	c := lifecycleCancelled(f, binding.Effects[0])
	if c.Successor != successor.Effect.Key.ID() || c.Observed != binding.Target {
		t.Fatal("cancellation did not identify exact provisional successor")
	}
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	after := lifecycleEffect(f, c.Successor)
	if after.Native.Interest != (assignment.Subject{}) || after.Effect.Proof != successor.Effect.Proof {
		t.Fatal("provider disqualification did not clear the provisional interest")
	}
	waitEndReplay(f, relay, binding, c)
	waitEndArchive(f, relay, binding, c)
	followupStarts(t, f.x, 2)
}

func TestWakeLifecyclePlainWaitAmbiguousSibling(t *testing.T) {
	f, _ := expiryIssueFixture(t, true)
	relay := f.relay()
	lifecycleRead(f, false)
	binding := f.state().Records[(reconstore.NativeWake{Delivery: relay.Delivery, Member: relay.Member}).Key()].Value.(reconstore.NativeWake)
	if len(binding.Effects) != 2 {
		t.Fatal("expected a binding with two native obligations")
	}
	first, second := lifecycleEffect(f, binding.Effects[0]), lifecycleEffect(f, binding.Effects[1])
	if first.Effect.Key.Thread.Root != f.roots[0].Ts {
		first, second = second, first
	}
	setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS WAITING")
	reply := withdrawRevisionReply(f, "104.1")
	f.start()
	f.breakStream()
	one := second
	if stop, err := f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil, one.Effect.Authority, one.Effect.Key.Thread, one); !stop || !errors.Is(err, interrupted) {
		t.Fatalf("fixture did not retain an uncertain sibling: %v, %v", stop, err)
	}
	f.restart()
	lifecycleRead(f, false)
	f.assertRelay(relay, assignment.EventPending)
	proof := lifecycleCancelled(f, first.Effect.Key.ID())
	if proof.Successor == (assignment.EffectID{}) || proof.Observed != binding.Target ||
		lifecycleEffect(f, second.Effect.Key.ID()).Effect.State != assignment.EffectDispatched ||
		f.recipient(reply).State != assignment.EventDelivered {
		t.Fatal("plain wait did not settle just its exact unstarted obligation")
	}
	followupStarts(t, f.x, 4)
}

func TestWakeLifecycleResumeBindingChange(t *testing.T) {
	for _, mode := range []string{"root", "team-dir", "unchanged", "root-with-ambiguous-sibling"} {
		t.Run(mode, func(t *testing.T) {
			mixed := mode == "root-with-ambiguous-sibling"
			f, _ := expiryIssueFixture(t, mixed)
			relay := f.relay()
			lifecycleRead(f, false)
			key := (reconstore.NativeWake{Delivery: relay.Delivery, Member: relay.Member}).Key()
			binding, ok := f.state().Records[key].Value.(reconstore.NativeWake)
			if !ok || len(binding.Effects) != len(f.roots) {
				t.Fatal("expected an exact wake for each waiting thread")
			}
			var wake, sibling reconstore.ThreadEffect
			for _, id := range binding.Effects {
				effect := lifecycleEffect(f, id)
				if effect.Effect.Key.Thread.Root == f.roots[0].Ts {
					wake = effect
				} else {
					sibling = effect
				}
			}
			thread := wake.Effect.Key.Thread
			previous := lifecycleEffect(f, wake.Native.Previous)
			enrollment, err := reviewConfig(f.x.f.dir, f.x.Policy)
			if err != nil || enrollment == nil {
				t.Fatalf("read fixture enrollment: %v", err)
			}
			next := *enrollment
			switch mode {
			case "root", "root-with-ambiguous-sibling":
				next.Root = filepath.Join(next.Root, "replacement")
			case "team-dir":
				next.TeamDir = filepath.Join(next.TeamDir, "replacement")
			}
			f.x.write("review-sessions.json", next)
			f.restart()
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			successor := newestNativeThreads(f.state(), relay.Member)[thread]
			if successor.Native == nil || successor.Native.Previous != previous.Effect.Key.ID() ||
				successor.Native.Session != previous.Native.Session || successor.Native.Session != nativeID ||
				successor.Native.Boot != wake.Native.Boot || successor.Native.Sandbox != wake.Native.Sandbox || successor.Native.Runtime != wake.Native.Runtime ||
				successor.Native.Interest != binding.Target.Subject || successor.Native.Trigger != (reconstore.NativeThreadTarget{}) ||
				f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("expected a same-UUID Slack successor on the original boot and subject")
			}
			log := followupStarts(t, f.x, len(f.roots)+1)
			resumed := strings.Contains(log, "exec resume --json "+nativeID)
			if resumed != (mode == "unchanged") || !strings.Contains(log, next.TeamDir+"/NORMS.md") ||
				!strings.Contains(log, "--workdir "+next.eventGrant(f.x.Policy, thread.Root).Workdir+" --") {
				t.Fatal("fixture did not use the expected resume and workspace arguments")
			}
			if lifecycleEffect(f, wake.Effect.Key.ID()).Effect.State != assignment.EffectPending {
				t.Fatal("successor alone cancelled the wake before a fresh detail read")
			}
			generationReceipt(f, relay, assignment.EventQueued)
			if mode == "unchanged" {
				if successor.Native.Lineage != wake.Native.Lineage || successor.Native.Coverage != previous.Native.Coverage {
					t.Fatal("compatible successor did not inherit coverage")
				}
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventQueued)
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(relay, assignment.EventDelivered)
				followupStarts(t, f.x, 3)
				return
			}
			if successor.Native.Lineage == wake.Native.Lineage || successor.Native.Coverage != binding.Target {
				t.Fatal("fresh successor did not establish its own binding and matching snapshot")
			}

			if mixed {
				// Restoring the old enrollment permits the other still-bound
				// thread to release. This does not undo the first successor.
				f.x.write("review-sessions.json", *enrollment)
				f.restart()
				f.breakStream()
				if stop, err := f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil, sibling.Effect.Authority, sibling.Effect.Key.Thread, sibling); !stop || !errors.Is(err, interrupted) {
					t.Fatalf("fixture did not retain the ambiguous sibling: %t, %v", stop, err)
				}
			} else if mode == "root" {
				f.beforeComments = func(context.Context) error { return unavailable }
				if err := f.scan(); !errors.Is(err, unavailable) {
					t.Fatalf("expected incomplete detail, got %v", err)
				}
				if lifecycleEffect(f, wake.Effect.Key.ID()).Effect.State != assignment.EffectPending {
					t.Fatal("unavailable detail established cancellation")
				}
				f.beforeComments = nil
			}

			f.restart()
			lifecycleRead(f, mode == "team-dir")
			cancel := lifecycleCancelled(f, wake.Effect.Key.ID())
			if cancel.Successor != successor.Effect.Key.ID() || cancel.Observed != binding.Target ||
				cancel.Read.Scope != binding.Read.Scope || cancel.Read.Sequence <= binding.Read.Sequence {
				t.Fatal("cancellation did not identify the exact successor and newer same-scope read")
			}
			if mixed {
				f.assertRelay(relay, assignment.EventPending)
				if lifecycleEffect(f, sibling.Effect.Key.ID()).Effect.State != assignment.EffectDispatched {
					t.Fatal("binding replacement settled an ambiguous sibling")
				}
				followupStarts(t, f.x, 4)
				return
			}
			f.assertRelay(relay, assignment.EventRejected)
			waitEndReplay(f, relay, binding, cancel)
			waitEndArchive(f, relay, binding, cancel)
			followupStarts(t, f.x, 2)

			f.setDiscussion("Fresh discussion for the replacement workspace")
			receipt := f.relay()
			lifecycleRead(f, false)
			f.assertRelay(receipt, assignment.EventQueued)
			f.start()
			lifecycleRead(f, false)
			f.assertRelay(receipt, assignment.EventDelivered)
			if nextWake := generationBinding(f, receipt); nextWake.Effects[0] == wake.Effect.Key.ID() ||
				lifecycleEffect(f, nextWake.Effects[0]).Native.Lineage != successor.Native.Lineage {
				t.Fatal("fresh discussion did not use the replacement binding")
			}
			followupStarts(t, f.x, 3)
		})
	}
}
