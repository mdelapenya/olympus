package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type wakeRevisionFixture struct {
	*testing.T
	rt             *selectedRuntime
	x              *slackReviewFixture
	store          *reconstore.Store
	dsn            string
	metadata       reconstore.Metadata
	roots, replies []message
	comments       []feedback
	beforeComments func(context.Context) error
}

func newWakeRevisionFixture(t *testing.T) *wakeRevisionFixture {
	t.Helper()
	dsn, metadata, store := e2eStore(t)
	rt, x := runtimeFixture(t, store, "active")
	routeRuntimeMarker(t, x, "OLYMPUS WAITING #31")
	x.rows[0].User.Login = x.Policy.Reviewer
	f := &wakeRevisionFixture{T: t, rt: rt, x: x, store: store, dsn: dsn, metadata: metadata, comments: []feedback{},
		roots: []message{{Ts: slackReviewTS, User: "U1", Text: "<@U2> Please look at the Slack context.", ReplyCountKnown: true}}}
	routeSlackFixture(t, x, func() []message { return f.roots }, func(ts string) []message {
		var rows []message
		for _, root := range f.roots {
			if root.Ts == ts {
				rows = append(rows, root)
			}
		}
		for _, reply := range f.replies {
			if reply.Thread == ts {
				rows = append(rows, reply)
			}
		}
		return rows
	})
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/pulls/31/reviews", "/repos/sample/service/pulls/31/comments":
			return response("[]"), nil
		case "/repos/sample/service/issues/31/comments":
			if f.beforeComments != nil {
				if err := f.beforeComments(req.Context()); err != nil {
					return nil, err
				}
			}
			body, err := json.Marshal(f.comments)
			return response(string(body)), err
		default:
			return transport.RoundTrip(req)
		}
	})
	return f
}

func (f *wakeRevisionFixture) restart() {
	f.Helper()
	if err := f.store.Close(); err != nil {
		f.Fatal(err)
	}
	store, err := reconstore.Open(f.Context(), f.dsn, f.metadata)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = store.Close() })
	next, err := newSelectedRuntime(f.rt.root, f.rt.selector, f.rt.config,
		map[string]*channelGroup{"fixture": {members: []*subscription{f.x.f}}}, store)
	if err != nil {
		f.Fatal(err)
	}
	next.client = f.rt.client
	f.x.f.github.reconciliation = next.owner
	f.rt, f.store = next, store
}

func (f *wakeRevisionFixture) state() reconstore.State {
	f.Helper()
	state, _, err := f.store.Snapshot(f.Context(), reconstore.Scope{Members: []assignment.MemberKey{f.rt.owner.member(f.x.Policy.Handle)}})
	if err != nil {
		f.Fatal(err)
	}
	return state
}

func (f *wakeRevisionFixture) capture() {
	f.Helper()
	if err := f.rt.slackPass(f.Context(), f.x.f); err != nil {
		f.Fatal(err)
	}
}

func (f *wakeRevisionFixture) execute() error {
	return f.rt.executeMember(f.Context(), f.x.f)
}

func (f *wakeRevisionFixture) start() {
	f.Helper()
	if err := f.execute(); err != nil {
		f.Fatal(err)
	}
}

func (f *wakeRevisionFixture) scan() error {
	return f.rt.owner.scanPulls(f.Context(), f.x.svc)
}

func (f *wakeRevisionFixture) setDiscussion(body string) {
	comment := feedback{ID: 550, Body: body, Created: time.Unix(400, 0).UTC()}
	comment.User.Login = f.x.Policy.Author
	f.comments = []feedback{comment}
}

func (f *wakeRevisionFixture) relay() reconstore.Recipient {
	f.Helper()
	f.x.batch.Items[0].Generation++
	if err := f.x.f.github.acceptContext(f.Context(), f.x.batch); err != nil {
		f.Fatal(err)
	}
	for _, work := range f.x.f.github.state.Pending {
		if work.Item.Generation == f.x.batch.Items[0].Generation {
			return f.rt.owner.relayRecipient(work)
		}
	}
	f.Fatal("relay did not retain the exact object generation")
	return reconstore.Recipient{}
}

func (f *wakeRevisionFixture) assertRelay(rec reconstore.Recipient, disposition assignment.EventState) {
	f.Helper()
	got, _ := f.state().Records[rec.Key()].Value.(reconstore.Recipient)
	if got.State != disposition {
		f.Fatalf("relay disposition %s, want %s", got.State, disposition)
	}
	if err := f.x.f.github.completeSelected(f.Context(), f.x.Policy.Handle, f.x.Policy.Repo); err != nil {
		f.Fatal(err)
	}
	if pending := len(f.x.f.github.state.Pending); (pending == 0) != terminalRelayRecipient(got) {
		f.Fatalf("relay checkpoint retained %d items for %s", pending, got.State)
	}
}

func (f *wakeRevisionFixture) recipient(input message) reconstore.Recipient {
	f.Helper()
	ref := routeRecipient(f.rt.owner.member(f.x.Policy.Handle), f.x.Policy, input)
	row, ok := f.state().Records[ref.Key()].Value.(reconstore.Recipient)
	if !ok {
		f.Fatalf("no recipient for %s", input.Ts)
	}
	return row
}

func (f *wakeRevisionFixture) wakeEffects(want assignment.EffectState) []reconstore.ThreadEffect {
	f.Helper()
	var effects []reconstore.ThreadEffect
	for _, row := range f.state().Records {
		if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Native != nil &&
			effect.Native.Trigger != (reconstore.NativeThreadTarget{}) && effect.Effect.State == want {
			effects = append(effects, effect)
		}
	}
	return effects
}

type wakeRevisionWriter struct {
	reconstore.Writer
	before func(reconstore.Expect, reconstore.Delta) error
	after  func(reconstore.Delta) error
}

func (w wakeRevisionWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	if w.before != nil {
		if err := w.before(expect, delta); err != nil {
			return reconstore.CommitReceipt{}, err
		}
	}
	receipt, err := w.Writer.Apply(ctx, id, expect, delta)
	if err == nil && w.after != nil {
		err = w.after(delta)
	}
	return receipt, err
}

func TestWakeRevisionDefinitiveRefusal(t *testing.T) {
	for _, mode := range []string{"single", "mixed", "mixed-ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			count := 1
			if mode != "single" {
				count = 2
			}
			f := newWakeRevisionFixture(t)
			if count == 2 {
				f.roots = append(f.roots, message{Ts: "105.1", User: "U1", Text: "<@U2> Please check my context too.", ReplyCountKnown: true})
			}
			f.capture()
			for range count {
				f.start()
			}
			followupStarts(t, f.x, count)
			f.setDiscussion("First change")
			rejected := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(rejected, assignment.EventQueued)
			path := filepath.Join(f.x.f.dir, "sbx")
			script, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, after: func(delta reconstore.Delta) error {
				for _, row := range delta.Records {
					if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Effect.State == assignment.EffectDispatched {
						return os.Remove(path)
					}
				}
				return nil
			}}
			if err := f.execute(); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("wanted definitive local Start refusal, got %v", err)
			}
			followupStarts(t, f.x, count)
			if err := os.WriteFile(path, script, 0700); err != nil {
				t.Fatal(err)
			}
			f.restart()
			cancelled := f.wakeEffects(assignment.EffectCancelled)
			if len(cancelled) != 1 || cancelled[0].Effect.Proof == (assignment.Digest{}) {
				t.Fatal("restart lost definitive no-start evidence")
			}
			consume := func() {
				t.Helper()
				if err := f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f); err != nil {
					t.Fatal(err)
				}
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
			}
			consume()
			if count == 2 {
				f.assertRelay(rejected, assignment.EventQueued)
				if mode == "mixed-ambiguous" {
					f.breakStream()
					if err := f.execute(); !errors.Is(err, interrupted) {
						t.Fatalf("expected unreadable continuation output, got %v", err)
					}
					f.restart()
					consume()
					f.assertRelay(rejected, assignment.EventPending)
					if len(f.wakeEffects(assignment.EffectDispatched)) != 1 {
						t.Fatal("restart lost unresolved GitHub continuation")
					}
					followupStarts(t, f.x, count+1)
					return
				}
				f.start()
				consume()
			}
			f.assertRelay(rejected, assignment.EventRejected)
			f.start()
			followupStarts(t, f.x, 2*count-1)

			f.setDiscussion("A later distinct change")
			later := f.relay()
			consume()
			for range count {
				f.start()
			}
			consume()
			f.assertRelay(later, assignment.EventDelivered)
			if got := f.wakeEffects(assignment.EffectCancelled); len(got) != 1 || got[0].Key() != cancelled[0].Key() {
				t.Fatal("distinct change mutated cancelled intent")
			}
			followupStarts(t, f.x, 3*count-1)
		})
	}
}

func TestWakeRevisionInputOrders(t *testing.T) {
	for _, order := range []string{"slack-first", "forge-first", "previously-reserved-slack", "observation-overlaps-slack"} {
		t.Run(order, func(t *testing.T) {
			f := newWakeRevisionFixture(t)
			f.capture()
			f.start()
			f.setDiscussion("One verified discussion change")
			rec := f.relay()
			reply := message{Ts: "103.1", Thread: slackReviewTS, User: "U1", Text: "<@U2> I have more Slack details."}
			f.replies = []message{reply}
			f.roots[0].Replies, f.roots[0].LatestReply = 1, reply.Ts
			f.capture()
			if order == "previously-reserved-slack" {
				failure := errors.New("stop after persisting the Slack intent")
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Effect.State == assignment.EffectDispatched {
							return failure
						}
					}
					return nil
				}}
				if err := f.execute(); !errors.Is(err, failure) {
					t.Fatalf("could not hold the unstarted Slack intent: %v", err)
				}
				f.rt.owner.writer = f.store
			}
			var original reconstore.ThreadEffect
			if order == "observation-overlaps-slack" {
				entered, proceed := make(chan struct{}), make(chan struct{})
				f.beforeComments = func(ctx context.Context) error {
					select {
					case <-entered:
						return nil
					default:
						close(entered)
					}
					select {
					case <-proceed:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				done := make(chan error, 1)
				go func() { done <- f.scan() }()
				t.Cleanup(func() {
					select {
					case <-proceed:
					default:
						close(proceed)
					}
				})
				select {
				case <-entered:
				case err := <-done:
					t.Fatalf("observation missed its coverage barrier: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("observation did not reach coverage")
				}
				f.start()
				close(proceed)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				f.beforeComments = nil
			} else {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				queued := f.wakeEffects(assignment.EffectPending)
				if len(queued) != 1 {
					t.Fatalf("expected one queued GitHub input, got %d", len(queued))
				}
				original = queued[0]
				if order == "slack-first" {
					f.start()
				} else if err := f.rt.executeNativeThreadWakes(t.Context(), f.x.f, f.state()); err != nil {
					t.Fatal(err)
				}
			}
			f.assertRelay(rec, assignment.EventQueued)
			f.restart()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.start()
			f.start()
			log := followupStarts(t, f.x, 3)
			if strings.Count(log, "updated GitHub discussion for pr #31") != 1 ||
				strings.Count(log, "exact Slack request "+reply.Ts) != 1 ||
				f.recipient(reply).State != assignment.EventDelivered {
				t.Fatalf("each exact input should receive one turn: %s", log)
			}
			confirmed := f.wakeEffects(assignment.EffectConfirmed)
			if len(confirmed) != 1 || original.Native != nil &&
				(confirmed[0].Key() != original.Key() || confirmed[0].Native.Nonce != original.Native.Nonce) {
				t.Fatal("wake attribution changed across the Slack successor")
			}
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(rec, assignment.EventDelivered)
		})
	}
}

func TestWakeRevisionTerminalPersistence(t *testing.T) {
	t.Run("coverage-outage-and-unrelated-change", func(t *testing.T) {
		f := newWakeRevisionFixture(t)
		f.capture()
		exact := f.recipient(f.roots[0])
		other := message{Ts: "107.1", User: "U1", Text: "<@U2> Please help with this other thread."}
		e := f.rt.slackEngine(f.x.f)
		if _, err := e.captureSlack(t.Context(), f.x.svc, other); err != nil {
			t.Fatal(err)
		}
		rec := f.recipient(other)
		unrelatedStore, err := reconstore.Open(t.Context(), f.dsn, f.metadata)
		if err != nil {
			t.Fatal(err)
		}
		defer unrelatedStore.Close()
		independent := reconciliationOwner{writer: unrelatedStore, epoch: f.metadata.Epoch}
		f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(expect reconstore.Expect, delta reconstore.Delta) error {
			for _, row := range delta.Records {
				if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Effect.State == assignment.EffectConfirmed {
					if _, present := expect.Records[rec.Key()]; present {
						t.Error("final compare included the unrelated recipient")
					}
					return independent.slackDisposition(t.Context(), rec, assignment.EventPending, "sibling-updated-before-write")
				}
			}
			return nil
		}}
		f.beforeComments = func(ctx context.Context) error {
			before := f.state()
			if before.Records[exact.Key()].Value.(reconstore.Recipient).State != assignment.EventDelivered {
				t.Error("optional coverage read began before exact terminal receipt was durable")
			}
			if err := independent.slackDisposition(ctx, rec, assignment.EventPending, "sibling-updated"); err != nil {
				t.Error(err)
			}
			after := f.state()
			if after.Records[rec.Key()].Version != before.Records[rec.Key()].Version+1 {
				t.Error("coverage barrier did not change an existing sibling recipient")
			}
			return unavailable
		}
		if err := f.execute(); !errors.Is(err, unavailable) {
			t.Fatalf("expected the optional coverage outage, got %v", err)
		}
		f.beforeComments = nil
		f.restart()
		state := f.state()
		latest := newestNativeThreads(state, exact.Member)
		if len(latest) != 1 || f.recipient(f.roots[0]).State != assignment.EventDelivered {
			t.Fatal("restart lost exact completion")
		}
		for _, effect := range latest {
			if effect.Native.Interest.Number != 31 || effect.Native.Coverage != (reconstore.NativeThreadTarget{}) {
				t.Fatalf("restart lost unresolved coverage interest: %+v", effect.Native)
			}
		}
		followupStarts(t, f.x, 1)
		f.roots = append(f.roots, other)
		f.capture()
		f.start()
		followupStarts(t, f.x, 2)
	})

	for _, fault := range []string{"exact-recipient", "exact-attempt", "unreadable-stream"} {
		t.Run(fault, func(t *testing.T) {
			f := newWakeRevisionFixture(t)
			f.capture()
			rec := f.recipient(f.roots[0])
			if fault == "unreadable-stream" {
				f.breakStream()
			} else {
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(expect reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						effect, ok := row.Value.(reconstore.ThreadEffect)
						if !ok || effect.Effect.State != assignment.EffectConfirmed {
							continue
						}
						if fault == "exact-recipient" {
							return (&reconciliationOwner{writer: f.store, epoch: f.metadata.Epoch}).slackDisposition(
								t.Context(), rec, assignment.EventRejected, "independent-source-invalidation")
						}
						snapshot := f.state()
						prior := snapshot.Records[effect.Key()].Value.(reconstore.ThreadEffect)
						prior.Effect.State = assignment.EffectAmbiguous
						prior.Effect.Proof = reconciliationDigest("fixture-independent-attempt-observation")
						return (&reconciliationOwner{writer: f.store, epoch: f.metadata.Epoch}).write(t.Context(),
							reconciliationDigest("fixture-exact-attempt-race"), expect, reconstore.Delta{Records: []reconstore.Row{{Value: prior, Version: row.Version}}})
					}
					return nil
				}}
			}
			want := assignment.ErrStale
			if fault == "unreadable-stream" {
				want = interrupted
			}
			if err := f.execute(); !errors.Is(err, want) {
				t.Fatalf("execution returned %v, want %v", err, want)
			}
			f.restart()
			state := f.state()
			var unresolved int
			for _, row := range state.Records {
				if effect, ok := row.Value.(reconstore.ThreadEffect); ok && unresolvedThreadEffect(effect) {
					unresolved++
				}
			}
			if unresolved != 1 || len(newestNativeThreads(state, rec.Member)) != 0 {
				t.Fatal("competing exact evidence or unreadable stream ceased to hold the attempt")
			}
			got := f.recipient(f.roots[0])
			if got.State == assignment.EventDelivered || fault == "exact-recipient" && got.Reason != "independent-source-invalidation" {
				t.Fatalf("uncertain completion rewrote the exact receipt: %+v", got)
			}
			if err := f.execute(); !errors.Is(err, assignment.ErrHeld) {
				t.Fatalf("restart should hold uncertain attempt, got %v", err)
			}
			followupStarts(t, f.x, 1)
		})
	}
}

func (f *wakeRevisionFixture) breakStream() {
	f.Helper()
	path := filepath.Join(f.x.f.dir, "sbx")
	raw, err := os.ReadFile(path)
	if err != nil {
		f.Fatal(err)
	}
	script := strings.Replace(string(raw), " echo '{\"type\":\"thread.started\"", " exit 1\n echo '{\"type\":\"thread.started\"", 1)
	if script == string(raw) {
		f.Fatal("could not interrupt fake stream")
	}
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		f.Fatal(err)
	}
}
