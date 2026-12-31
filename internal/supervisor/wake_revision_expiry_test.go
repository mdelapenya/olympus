package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func expiryIssueFixture(t *testing.T, sibling bool) (*wakeRevisionFixture, *string) {
	t.Helper()
	f := newWakeRevisionFixture(t)
	path := filepath.Join(f.x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script = []byte(strings.ReplaceAll(string(script), "OLYMPUS WAITING #31", "OLYMPUS WAITING issue #31"))
	if err := os.WriteFile(path, script, 0700); err != nil {
		t.Fatal(err)
	}
	f.x.batch.Items[0].Kind = "issue"
	f.x.rows = f.x.rows[:0]
	owner := "owned"
	transport := f.x.svc.client.Transport
	f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/repos/sample/service/issues/31" {
			return transport.RoundTrip(req)
		}
		if owner == "error" {
			return nil, unavailable
		}
		row := map[string]any{"number": 31, "state": "open", "user": map[string]string{"login": f.x.Policy.Author}}
		if owner != "missing" {
			labels := []map[string]string{}
			if owner == "owned" {
				labels = append(labels, map[string]string{"name": "owner:" + f.x.Policy.Handle})
			}
			row["labels"] = labels
		}
		raw, err := json.Marshal(row)
		return response(string(raw)), err
	})
	if sibling {
		f.roots = append(f.roots, message{Ts: "105.1", User: "U1", Text: "<@U2> Please check my context too.", ReplyCountKnown: true})
	}
	f.capture()
	for range f.roots {
		f.start()
	}
	f.setDiscussion("One verified issue discussion change")
	return f, &owner
}

func TestExpiryNativeWithdrawal(t *testing.T) {
	for _, order := range []string{"targeted-first", "poll-first", "restored-before-replay", "poll-observes-withdrawal"} {
		t.Run(order, func(t *testing.T) {
			f, owner := expiryIssueFixture(t, false)
			rec := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(rec, assignment.EventQueued)
			queued := f.wakeEffects(assignment.EffectPending)
			if len(queued) != 1 {
				t.Fatal("expected first queued issue wake")
			}
			*owner = "removed"
			if order == "poll-observes-withdrawal" {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
			} else {
				f.start()
			}
			followupStarts(t, f.x, 1)
			f.restart()
			cancelled := f.wakeEffects(assignment.EffectCancelled)
			if len(cancelled) != 1 || cancelled[0].Key() != queued[0].Key() || cancelled[0].Effect.Proof == (assignment.Digest{}) {
				t.Fatal("withdrawal and exact no-start wake were not persisted")
			}
			before := f.state().Records[cancelled[0].Key()].Version
			latest := newestNativeThreads(f.state(), rec.Member)[queued[0].Effect.Key.Thread]
			if latest.Native == nil || !latest.Native.Withdrawn {
				t.Fatal("restart lost withdrawn parent")
			}
			if order == "restored-before-replay" {
				*owner = "owned"
			}
			for range 2 {
				var err error
				if order == "targeted-first" {
					err = f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f)
				} else {
					err = f.scan()
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			f.assertRelay(rec, assignment.EventRejected)
			*owner = "owned"
			f.setDiscussion("Different discussion after ownership restoration")
			different := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(different, assignment.EventPending)
			f.start()
			followupStarts(t, f.x, 1)
			if row := f.state().Records[cancelled[0].Key()]; row.Version != before {
				t.Fatal("replay rewrote cancelled intent")
			}
		})
	}
}

func TestExpiryWithdrawalPreservesUnknownAndSibling(t *testing.T) {
	for _, mode := range []string{"missing-labels", "provider-error", "sibling-pending", "sibling-ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			sibling := strings.HasPrefix(mode, "sibling")
			f, owner := expiryIssueFixture(t, sibling)
			rec := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			queued := f.wakeEffects(assignment.EffectPending)
			if len(queued) != len(f.roots) {
				t.Fatal("unexpected pending effects")
			}
			slices.SortFunc(queued, func(a, b reconstore.ThreadEffect) int {
				return strings.Compare(a.Effect.Key.Thread.Root, b.Effect.Key.Thread.Root)
			})
			run := func(effect reconstore.ThreadEffect) (bool, error) {
				return f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil, effect.Effect.Authority, effect.Effect.Key.Thread, effect)
			}
			if !sibling {
				*owner = "missing"
				if mode == "provider-error" {
					*owner = "error"
				}
				if started, err := run(queued[0]); started || !errors.Is(err, unavailable) {
					t.Fatalf("unknown evidence allowed launch or disqualification: %t, %v", started, err)
				}
				f.restart()
				if len(f.wakeEffects(assignment.EffectPending)) != 1 || len(f.wakeEffects(assignment.EffectCancelled)) != 0 {
					t.Fatal("unknown evidence disposed of queued wake")
				}
				*owner = "owned"
				f.start()
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				f.assertRelay(rec, assignment.EventDelivered)
				followupStarts(t, f.x, 2)
				return
			}
			*owner = "removed"
			if started, err := run(queued[0]); started || err != nil {
				t.Fatalf("release withdrawal started or failed: %t, %v", started, err)
			}
			*owner = "owned"
			f.restart()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(rec, assignment.EventQueued)
			if mode == "sibling-ambiguous" {
				f.breakStream()
				if started, err := run(queued[1]); !started || !errors.Is(err, interrupted) {
					t.Fatalf("failed to hold ambiguous sibling: %t, %v", started, err)
				}
				*owner = "removed"
			} else if started, err := run(queued[1]); !started || err != nil {
				t.Fatalf("eligible sibling did not run: %t, %v", started, err)
			}
			f.restart()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			if mode == "sibling-ambiguous" {
				f.assertRelay(rec, assignment.EventPending)
				if len(f.wakeEffects(assignment.EffectDispatched)) != 1 {
					t.Fatal("withdrawal cleared a sibling with uncertain effects")
				}
			} else {
				f.assertRelay(rec, assignment.EventRejected)
			}
			followupStarts(t, f.x, 3)
		})
	}
}

type expiryDispatchWriter struct {
	reconstore.Writer
	after func(context.Context, reconstore.ThreadEffect) error
}

func (w expiryDispatchWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	receipt, err := w.Writer.Apply(ctx, id, expect, delta)
	if err != nil {
		return receipt, err
	}
	for _, row := range delta.Records {
		if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Effect.State == assignment.EffectDispatched {
			return receipt, w.after(ctx, effect)
		}
	}
	return receipt, nil
}

func TestExpiryNativeReleaseRefreshes(t *testing.T) {
	for _, mode := range []string{"slack", "forge", "lost-dispatch-result"} {
		t.Run(mode, func(t *testing.T) {
			f := newWakeRevisionFixture(t)
			f.capture()
			var relay reconstore.Recipient
			starts := 0
			if mode == "forge" {
				f.start()
				starts++
				f.setDiscussion("Discussion queued before launch deadline")
				relay = f.relay()
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
			}
			var stale reconstore.ThreadEffect
			f.rt.owner.writer = expiryDispatchWriter{Writer: f.store, after: func(ctx context.Context, effect reconstore.ThreadEffect) error {
				stale = effect
				if mode == "lost-dispatch-result" {
					return io.ErrUnexpectedEOF
				}
				<-ctx.Done()
				if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
					t.Errorf("fixture did not expire release: %v", ctx.Err())
				}
				return nil
			}}
			err := f.execute()
			followupStarts(t, f.x, starts)
			f.restart()
			got, _ := f.state().Records[stale.Key()].Value.(reconstore.ThreadEffect)
			if got.Native == nil {
				t.Fatal("dispatch intent missing after restart")
			}
			if mode == "lost-dispatch-result" {
				if !errors.Is(err, io.ErrUnexpectedEOF) || got.Effect.State != assignment.EffectDispatched {
					t.Fatalf("lost dispatch result should hold: %v, %s", err, got.Effect.State)
				}
				if err := f.execute(); !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("uncertain attempt replayed: %v", err)
				}
				followupStarts(t, f.x, starts)
				return
			}
			if !errors.Is(err, assignment.ErrStale) || got.Effect.State != assignment.EffectPending ||
				got.Effect.Proof != reconstore.NativeThreadExpiryProof(stale) || got.Native.Nonce == stale.Native.Nonce {
				t.Fatalf("expiry should keep a proved, retryable intent: %v, %s", err, got.Effect.State)
			}
			if mode == "forge" {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				f.assertRelay(relay, assignment.EventQueued)
			} else if f.recipient(f.roots[0]).State != assignment.EventPending {
				t.Fatal("expiry settled the exact Slack recipient")
			}
			f.start()
			f.restart()
			f.start()
			followupStarts(t, f.x, starts+1)
			confirmed := f.state().Records[stale.Key()].Value.(reconstore.ThreadEffect)
			if confirmed.Effect.State != assignment.EffectConfirmed || confirmed.Native.Nonce != got.Native.Nonce {
				t.Fatal("fresh release did not consume the same intent under the new attempt")
			}
			if mode == "forge" {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				f.assertRelay(relay, assignment.EventDelivered)
			} else if f.recipient(f.roots[0]).State != assignment.EventDelivered {
				t.Fatal("fresh release did not settle the exact Slack receipt")
			}
		})
	}
}
