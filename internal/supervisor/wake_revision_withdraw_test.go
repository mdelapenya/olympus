package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func withdrawRevisionReply(f *wakeRevisionFixture, timestamp string) message {
	f.Helper()
	root := &f.roots[0]
	reply := message{Ts: timestamp, Thread: root.Ts, User: root.User, Text: "<@U2> I have more Slack details."}
	f.replies = append(f.replies, reply)
	root.Replies++
	root.LatestReply = reply.Ts
	f.capture()
	return reply
}

func setWithdrawRevisionMarker(f *wakeRevisionFixture, before, after string) {
	f.Helper()
	path := filepath.Join(f.x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		f.Fatal(err)
	}
	from := `"text":"` + before + `"`
	to := `"text":"` + after + `"`
	if !strings.Contains(string(script), from) {
		f.Fatalf("missing fixture marker %q", before)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(script), from, to, 1)), 0700); err != nil {
		f.Fatal(err)
	}
}

func TestWithdrawRevisionHistoricalReplay(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		targeted, restored, carry, hold bool
	}{
		{name: "scheduled-still-disqualified"},
		{name: "targeted-restored-after-carried-wait", targeted: true, restored: true, carry: true},
		{name: "scheduled-with-ambiguous-sibling", restored: true, hold: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, owner := expiryIssueFixture(t, tc.hold)
			starts := len(f.roots)
			relay := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(relay, assignment.EventQueued)
			thread := assignment.ThreadKey{Member: relay.Member, Workspace: f.x.Policy.Workspace, Channel: f.x.Policy.Channel, Root: f.roots[0].Ts}
			var wake, sibling reconstore.ThreadEffect
			for _, pending := range f.wakeEffects(assignment.EffectPending) {
				if pending.Effect.Key.Thread == thread {
					wake = pending
				} else {
					sibling = pending
				}
			}
			if wake.Native == nil || tc.hold && sibling.Native == nil {
				t.Fatal("expected scoped pending wake effects")
			}

			if tc.carry {
				first := withdrawRevisionReply(f, "103.1")
				f.start()
				starts++
				if f.recipient(first).State != assignment.EventDelivered {
					t.Fatal("earlier Slack reply did not preserve the wait")
				}
			}
			before := newestNativeThreads(f.state(), relay.Member)[thread]
			if tc.carry && before.Effect.Key.ID() == wake.Native.Previous {
				t.Fatal("withdrawal fixture requires a different turn from the wake predecessor")
			}
			*owner = "removed"
			started, err := f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil, wake.Effect.Authority, thread, wake)
			if started || err != nil {
				t.Fatalf("positive disqualification started a wake or failed: %t, %v", started, err)
			}
			withdrawal := f.state().Records[wake.Key()]
			cancelled := withdrawal.Value.(reconstore.ThreadEffect)
			if cancelled.Effect.State != assignment.EffectCancelled || cancelled.Effect.Proof != nativeWakeWithdrawalProof(before, wake) {
				t.Fatal("missing exact cancellation and withdrawing predecessor proof")
			}
			f.assertRelay(relay, assignment.EventQueued)

			setWithdrawRevisionMarker(f, "OLYMPUS WAITING issue #31", "OLYMPUS COMPLETE")
			reply := withdrawRevisionReply(f, "104.1")
			f.start()
			starts++
			if tc.restored {
				*owner = "owned"
			}
			if tc.hold {
				f.breakStream()
				started, err := f.rt.executeNativeThreadTurn(t.Context(), f.x.f, nil,
					sibling.Effect.Authority, sibling.Effect.Key.Thread, sibling)
				if !started || !errors.Is(err, interrupted) {
					t.Fatalf("ambiguous sibling fixture returned %t, %v", started, err)
				}
				starts++
			}
			f.restart()
			state := f.state()
			successor := newestNativeThreads(state, relay.Member)[thread]
			if successor.Native == nil || successor.Native.Order <= before.Native.Order ||
				successor.Native.Withdrawn || successor.Native.Interest != (assignment.Subject{}) ||
				f.recipient(reply).State != assignment.EventDelivered {
				t.Fatal("same-thread Slack successor was not independently confirmed")
			}
			archived := state.Records[before.Key()].Value.(reconstore.ThreadEffect)
			if !archived.Native.Withdrawn || state.Records[wake.Key()].Version != withdrawal.Version {
				t.Fatal("restart did not preserve exact historical withdrawal")
			}

			replay := f.scan
			if tc.targeted {
				replay = func() error { return f.rt.slackEngine(f.x.f).consumeGithub(t.Context(), f.x.svc, f.x.f) }
			}
			for range 2 {
				if err := replay(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.hold {
				f.assertRelay(relay, assignment.EventPending)
				if effect := f.wakeEffects(assignment.EffectDispatched); len(effect) != 1 || effect[0].Key() != sibling.Key() {
					t.Fatal("historical rejection settled an ambiguous sibling")
				}
				followupStarts(t, f.x, starts)
				return
			}
			f.assertRelay(relay, assignment.EventRejected)
			receipt := f.state().Records[relay.Key()]
			if err := f.x.f.github.acceptContext(t.Context(), f.x.batch); err != nil {
				t.Fatal(err)
			}
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(relay, assignment.EventRejected)
			if state := f.state(); state.Records[relay.Key()] != receipt || state.Records[wake.Key()].Version != withdrawal.Version ||
				state.Records[wake.Key()].Value.(reconstore.ThreadEffect).Effect.Proof != cancelled.Effect.Proof {
				t.Fatal("idempotent replay rewrote terminal evidence")
			}
			if log := followupStarts(t, f.x, starts); strings.Contains(log, "updated GitHub discussion") {
				t.Fatal("withdrawn wake started")
			}

			*owner = "owned"
			f.setDiscussion("Different discussion under restored ownership")
			later := f.relay()
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventPending)
			setWithdrawRevisionMarker(f, "OLYMPUS COMPLETE", "OLYMPUS WAITING issue #31")
			fresh := withdrawRevisionReply(f, "106.1")
			f.start()
			starts++
			if f.recipient(fresh).State != assignment.EventDelivered {
				t.Fatal("new Slack work could not establish a fresh waiting baseline")
			}
			f.setDiscussion("New discussion under the fresh wait")
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventQueued)
			f.start()
			starts++
			if err := f.scan(); err != nil {
				t.Fatal(err)
			}
			f.assertRelay(later, assignment.EventDelivered)
			if log := followupStarts(t, f.x, starts); strings.Count(log, "updated GitHub discussion for issue #31") != 1 {
				t.Fatal("only the newly authorized forge wake should start")
			}
		})
	}
}
