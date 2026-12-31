package supervisor

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type refusalReplayFixture struct {
	*wakeRevisionFixture
	relayReceipt   reconstore.Recipient
	refused, other reconstore.ThreadEffect
}

func newRefusalReplayFixture(t *testing.T, sibling bool) refusalReplayFixture {
	t.Helper()
	f, _ := expiryIssueFixture(t, sibling)
	result := refusalReplayFixture{wakeRevisionFixture: f, relayReceipt: f.relay()}
	if err := f.scan(); err != nil {
		t.Fatal(err)
	}
	f.assertRelay(result.relayReceipt, assignment.EventQueued)
	var first reconstore.ThreadEffect
	for _, effect := range f.wakeEffects(assignment.EffectPending) {
		if effect.Effect.Key.Thread.Root == f.roots[0].Ts {
			first = effect
		} else {
			result.other = effect
		}
	}
	if first.Native == nil || sibling && result.other.Native == nil {
		t.Fatal("expected scoped pending wake effects")
	}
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
	if stop, err := result.attempt(first); stop || !errors.Is(err, os.ErrNotExist) || !errors.Is(err, errSelectedNoStart) {
		t.Fatalf("fixture did not settle local Start refusal: %v, %v", stop, err)
	}
	f.rt.owner.writer = f.store
	if err := os.WriteFile(path, script, 0700); err != nil {
		t.Fatal(err)
	}
	row := f.state().Records[first.Key()]
	refused, ok := row.Value.(reconstore.ThreadEffect)
	if !ok || refused.Effect.State != assignment.EffectCancelled || refused.Effect.Proof != nativeThreadLocalRefusalProof(refused) ||
		refused.Native.Trigger != first.Native.Trigger || refused.Native.Nonce != first.Native.Nonce {
		t.Fatal("missing durable exact local refusal")
	}
	result.refused = refused
	f.assertRelay(result.relayReceipt, assignment.EventQueued)
	followupStarts(t, f.x, len(f.roots))
	return result
}

func (f refusalReplayFixture) attempt(effect reconstore.ThreadEffect) (bool, error) {
	return f.rt.executeNativeThreadTurn(f.Context(), f.x.f, nil, effect.Effect.Authority, effect.Effect.Key.Thread, effect)
}

func (f refusalReplayFixture) completeSlack() {
	f.Helper()
	setWithdrawRevisionMarker(f.wakeRevisionFixture, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
	reply := withdrawRevisionReply(f.wakeRevisionFixture, "104.1")
	f.start()
	latest := newestNativeThreads(f.state(), f.relayReceipt.Member)[f.refused.Effect.Key.Thread]
	if latest.Native == nil || latest.Native.Waiting || latest.Native.Interest != (assignment.Subject{}) ||
		f.recipient(reply).State != assignment.EventDelivered {
		f.Fatal("same-thread Slack successor was not independently confirmed")
	}
}

func TestRefusalReplayHistorical(t *testing.T) {
	for _, order := range []string{"scheduled-after-successor", "targeted-after-successor", "replay-before-successor"} {
		t.Run(order, func(t *testing.T) {
			f := newRefusalReplayFixture(t, false)
			before := f.state().Records[f.refused.Key()].Version
			if order == "replay-before-successor" {
				if err := f.scan(); err != nil {
					t.Fatal(err)
				}
				f.assertRelay(f.relayReceipt, assignment.EventRejected)
			}
			f.completeSlack()
			f.restart()
			if order == "targeted-after-successor" {
				if err := f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f); err != nil {
					t.Fatal(err)
				}
			} else if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(f.relayReceipt, assignment.EventRejected)
			receipt := f.state().Records[f.relayReceipt.Key()]
			if err := f.x.f.github.acceptContext(t.Context(), f.x.batch); err != nil {
				t.Fatal(err)
			}
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(f.relayReceipt, assignment.EventRejected)
			state := f.state()
			row := state.Records[f.refused.Key()]
			if row.Version != before || row.Value.(reconstore.ThreadEffect).Effect.Proof != f.refused.Effect.Proof ||
				state.Records[f.relayReceipt.Key()] != receipt {
				t.Fatal("replay rewrote exact settled evidence")
			}
			if log := followupStarts(t, f.x, 2); strings.Contains(log, "updated GitHub discussion") {
				t.Fatal("refused wake started")
			}

			f.setDiscussion("Different discussion after the refusal")
			later := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventPending)
			setWithdrawRevisionMarker(f.wakeRevisionFixture, "OLYMPUS COMPLETE", "OLYMPUS WAITING issue #31")
			fresh := withdrawRevisionReply(f.wakeRevisionFixture, "106.1")
			f.start()
			if f.recipient(fresh).State != assignment.EventDelivered {
				t.Fatal("fresh Slack turn did not establish new baseline")
			}
			f.setDiscussion("New discussion under the new wait")
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventQueued)
			f.start()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventDelivered)
			if log := followupStarts(t, f.x, 4); strings.Count(log, "updated GitHub discussion for issue #31") != 1 {
				t.Fatal("only the new forge input should start")
			}
		})
	}
}

func TestRefusalReplayUnresolvedSibling(t *testing.T) {
	for _, mode := range []string{"pending", "ambiguous"} {
		t.Run(mode, func(t *testing.T) {
			f := newRefusalReplayFixture(t, true)
			f.completeSlack()
			if mode == "ambiguous" {
				f.breakStream()
				if started, err := f.attempt(f.other); !started || !errors.Is(err, interrupted) {
					t.Fatalf("expected ambiguous sibling: %t, %v", started, err)
				}
			}
			f.restart()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			if mode == "ambiguous" {
				f.assertRelay(f.relayReceipt, assignment.EventPending)
				followupStarts(t, f.x, 4)
				return
			}
			f.assertRelay(f.relayReceipt, assignment.EventQueued)
			followupStarts(t, f.x, 3)
			if started, err := f.attempt(f.other); !started || err != nil {
				t.Fatalf("eligible sibling did not run: %t, %v", started, err)
			}
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(f.relayReceipt, assignment.EventRejected)
			followupStarts(t, f.x, 4)
		})
	}
}

func TestRefusalReplayCurrentScope(t *testing.T) {
	t.Run("incomplete-discussion", func(t *testing.T) {
		f := newRefusalReplayFixture(t, false)
		f.completeSlack()
		f.restart()
		f.beforeComments = func(context.Context) error { return unavailable }
		if err := f.scan(); !errors.Is(err, unavailable) {
			t.Fatalf("want incomplete provider evidence, got %v", err)
		}
		f.assertRelay(f.relayReceipt, assignment.EventPending)
		f.beforeComments = nil
		if err := f.scan(); err != nil {
			t.Fatal(err)
		}
		f.assertRelay(f.relayReceipt, assignment.EventRejected)
		followupStarts(t, f.x, 2)
	})

	t.Run("different-reader", func(t *testing.T) {
		f := newRefusalReplayFixture(t, false)
		f.completeSlack()
		pin := f.rt.config.Members[f.x.Policy.Handle]
		base := pin.Readers[f.x.Policy.Repo]
		other := base
		other.App++
		pin.Readers[f.x.Policy.Repo] = other
		f.restart()
		if err := f.scan(); err != nil {
			t.Fatal(err)
		}
		f.assertRelay(f.relayReceipt, assignment.EventPending)
		pin.Readers[f.x.Policy.Repo] = base
		f.restart()
		if err := f.scan(); err != nil {
			t.Fatal(err)
		}
		f.assertRelay(f.relayReceipt, assignment.EventRejected)
		followupStarts(t, f.x, 2)
	})

	t.Run("different-subject", func(t *testing.T) {
		f := newRefusalReplayFixture(t, false)
		f.completeSlack()
		f.restart()
		if err := f.scan(); err != nil {
			t.Fatal(err)
		}
		f.assertRelay(f.relayReceipt, assignment.EventRejected)
		transport := f.x.svc.client.Transport
		f.x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/repos/sample/service/issues/32":
				return response(`{"number":32,"state":"open","user":{"login":"writer"},"labels":[{"name":"owner:reader"}]}`), nil
			default:
				return transport.RoundTrip(req)
			}
		})
		f.x.batch.Items[0].Number = 32
		different := f.relay()
		if err := f.scan(); err != nil {
			t.Fatal(err)
		}
		f.assertRelay(different, assignment.EventPending)
		followupStarts(t, f.x, 2)
	})
}
