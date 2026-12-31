package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestWakeLifecycleWithdrawalWhileSlackRuns(t *testing.T) {
	for _, mode := range []string{"withdrawal-first", "settlement-first", "settlement-first-no-wake", "targeted-first", "alternate-reader", "incomplete-reader", "legacy-successor"} {
		t.Run(mode, func(t *testing.T) {
			f, owner := expiryIssueFixture(t, false)
			member := f.rt.owner.member(f.x.Policy.Handle)
			var originalRelay reconstore.Recipient
			var originalBinding reconstore.NativeWake
			if mode != "settlement-first-no-wake" {
				originalRelay = f.relay()
				lifecycleRead(f, false)
				originalBinding = generationBinding(f, originalRelay)
			}
			var predecessor reconstore.ThreadEffect
			for _, head := range newestNativeThreads(f.state(), member) {
				predecessor = head
			}
			if predecessor.Native == nil || predecessor.Native.Coverage == (reconstore.NativeThreadTarget{}) {
				t.Fatal("fixture did not establish the original wait")
			}
			thread := predecessor.Effect.Key.Thread
			var closed atomic.Bool
			lifecycleIssue(f, &closed)
			readers := f.rt.config.Members[f.x.Policy.Handle].Readers
			originalReader := readers[f.x.Policy.Repo]
			if mode == "alternate-reader" {
				rotated := originalReader
				rotated.App++
				readers[f.x.Policy.Repo] = rotated
				f.restart()
				if f.rt.owner.repositoryReader(f.x.svc) == predecessor.Native.Coverage.Reader {
					t.Fatal("fixture did not rotate the reader")
				}
			}

			reply := withdrawRevisionReply(f, "104.1")
			if mode == "legacy-successor" {
				// Mimic a historical writer that saved coverage from the
				// withdrawn ancestor instead of fencing the subscription.
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for i, row := range delta.Records {
						effect, ok := row.Value.(reconstore.ThreadEffect)
						if !ok || effect.Effect.State != assignment.EffectConfirmed || effect.Effect.Authority.Recipient.Source.Slack.MessageTS != reply.Ts {
							continue
						}
						attempt := *effect.Native
						attempt.Withdrawn, attempt.Coverage = false, predecessor.Native.Coverage
						effect.Native = &attempt
						delta.Records[i].Value = effect
					}
					return nil
				}}
			}
			entered, proceed := make(chan struct{}), make(chan struct{})
			var release sync.Once
			resumeRead := func() { release.Do(func() { close(proceed) }) }
			t.Cleanup(resumeRead)
			if strings.HasPrefix(mode, "settlement-first") {
				var blocked atomic.Bool
				f.rt.owner.writer = wakeRevisionWriter{Writer: f.store, before: func(_ reconstore.Expect, delta reconstore.Delta) error {
					for _, row := range delta.Records {
						effect, ok := row.Value.(reconstore.ThreadEffect)
						if ok && effect.Key() == predecessor.Key() && effect.Native.Withdrawn && blocked.CompareAndSwap(false, true) {
							close(entered)
							<-proceed
							break
						}
					}
					return nil
				}}
			}
			releaseStream, slackDone := holdWithdrawRaceStream(f)
			dispatched := f.recipient(reply)
			foundDispatch := false
			for _, row := range f.state().Records {
				if turn, ok := row.Value.(reconstore.ThreadEffect); ok && turn.Effect.Authority.Recipient.Source.Slack.MessageTS == reply.Ts {
					foundDispatch = turn.Effect.State == assignment.EffectDispatched && turn.Native.Previous == predecessor.Effect.Key.ID()
				}
			}
			if !foundDispatch || terminalRelayRecipient(dispatched) {
				t.Fatal("fixture did not retain the dispatched Slack turn")
			}

			if mode == "incomplete-reader" {
				*owner = "error"
				if err := f.scan(); !errors.Is(err, unavailable) {
					t.Fatalf("want incomplete provider evidence, got %v", err)
				}
				*owner = "owned"
			} else if mode == "targeted-first" {
				*owner = "removed"
			} else {
				closed.Store(true)
			}
			if strings.HasPrefix(mode, "settlement-first") {
				scanDone := make(chan error, 1)
				go func() { scanDone <- f.scan() }()
				select {
				case <-entered:
				case err := <-scanDone:
					t.Fatalf("withdrawal missed the commit barrier: %v", err)
				case <-time.After(8 * time.Second):
					t.Fatal("withdrawal missed the commit barrier")
				}
				releaseStream()
				awaitWithdrawRace(t, slackDone)
				head := newestNativeThreads(f.state(), member)[thread]
				if head.Native == nil || head.Native.Withdrawn || head.Native.Coverage != predecessor.Native.Coverage ||
					f.recipient(reply).State != assignment.EventDelivered {
					t.Fatal("Slack did not settle before the prepared withdrawal")
				}
				resumeRead()
				awaitWithdrawRace(t, scanDone)
			} else {
				if mode != "incomplete-reader" {
					lifecycleRead(f, mode == "targeted-first")
				}
				interim := lifecycleEffect(f, predecessor.Effect.Key.ID())
				wantWithdrawn := mode != "alternate-reader" && mode != "incomplete-reader"
				if interim.Native.Withdrawn != wantWithdrawn || f.recipient(reply) != dispatched {
					t.Fatal("overlapping evidence changed the wrong turn or recipient")
				}
				if wantWithdrawn {
					f.assertRelay(originalRelay, assignment.EventRejected)
					lifecycleCancelled(f, originalBinding.Effects[0])
				}
				releaseStream()
				awaitWithdrawRace(t, slackDone)
			}

			state := f.state()
			successor := newestNativeThreads(state, member)[thread]
			slack := f.recipient(reply)
			if successor.Native == nil || successor.Native.Session != predecessor.Native.Session ||
				successor.Native.Previous != predecessor.Effect.Key.ID() || slack.State != assignment.EventDelivered ||
				slack.Proof != successor.Effect.Proof {
				t.Fatal("withdrawal altered the already started Slack turn's exact outcome")
			}
			followupStarts(t, f.x, 2)
			closed.Store(false)
			*owner = "owned"
			readers[f.x.Policy.Repo] = originalReader
			f.restart()
			if mode == "alternate-reader" || mode == "incomplete-reader" {
				if successor.Native.Withdrawn || successor.Native.Coverage != predecessor.Native.Coverage {
					t.Fatal("unproved withdrawal displaced the original wait")
				}
				f.start()
				lifecycleRead(f, false)
				f.assertRelay(originalRelay, assignment.EventDelivered)
				confirmed := lifecycleEffect(f, originalBinding.Effects[0])
				if confirmed.Effect.State != assignment.EffectConfirmed || confirmed.Native.Trigger != originalBinding.Target {
					t.Fatal("restored reader failed to resume the existing wake")
				}
				followupStarts(t, f.x, 3)
				return
			}

			if mode != "legacy-successor" && !successor.Native.Withdrawn {
				t.Fatal("authoritative withdrawal did not reach the compatible successor")
			}
			if successor.Native.RestartsWait {
				t.Fatal("in-flight Slack turn was classified as a fresh subscription")
			}
			if len(originalBinding.Effects) != 0 {
				cancellation := lifecycleCancelled(f, originalBinding.Effects[0])
				waitEndReplay(f, originalRelay, originalBinding, cancellation)
				waitEndArchive(f, originalRelay, originalBinding, cancellation)
			}
			reopened := f.relay()
			lifecycleRead(f, false)
			f.start()
			if len(f.wakeEffects(assignment.EffectPending)) != 0 || f.recipient(reply) != slack {
				t.Fatal("reopening recreated a forge wake or changed Slack's terminal proof")
			}
			followupStarts(t, f.x, 2)

			freshReply := withdrawRevisionReply(f, "106.1")
			f.start()
			fresh := newestNativeThreads(f.state(), member)[thread]
			if fresh.Native == nil || !fresh.Native.RestartsWait || fresh.Native.Withdrawn ||
				fresh.Native.Coverage.Reader != predecessor.Native.Coverage.Reader ||
				fresh.Native.Coverage.Discussion == predecessor.Native.Coverage.Discussion ||
				f.recipient(freshReply).State != assignment.EventDelivered {
				t.Fatal("fresh Slack request did not establish the reopened baseline")
			}
			lifecycleRead(f, false)
			f.assertRelay(reopened, assignment.EventDelivered)
			if len(f.wakeEffects(assignment.EffectPending)) != 0 {
				t.Fatal("fresh baseline created a wake for the existing discussion")
			}
			f.restart()
			f.setDiscussion("A distinct discussion after the fresh Slack request")
			future := f.relay()
			lifecycleRead(f, false)
			next := generationBinding(f, future)
			pending := lifecycleEffect(f, next.Effects[0])
			if pending.Native.Previous != fresh.Effect.Key.ID() || reflect.DeepEqual(next, originalBinding) {
				t.Fatal("new discussion did not bind to the fresh wait")
			}
			f.start()
			lifecycleRead(f, false)
			f.assertRelay(future, assignment.EventDelivered)
			followupStarts(t, f.x, 4)
			if mode == "withdrawal-first" {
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
				state, _, err := archive.Snapshot(t.Context(), reconstore.Scope{Members: []assignment.MemberKey{member}})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(state.Records[fresh.Key()].Value, fresh) || state.Records[slack.Key()].Value != slack {
					t.Fatal("archive lost the fresh wait boundary or original Slack proof")
				}
			}
		})
	}
}

func holdWithdrawRaceStream(f *wakeRevisionFixture) (func(), <-chan error) {
	f.Helper()
	path := filepath.Join(f.x.f.dir, "sbx")
	script, err := os.ReadFile(path)
	if err != nil {
		f.Fatal(err)
	}
	gated := strings.Replace(string(script), " echo '{\"type\":\"item.completed\"", ` : > "$HOME/withdraw-race-ready"
 i=0
 while [ ! -f "$HOME/withdraw-race-release" ]; do
  [ "$i" -lt 500 ] || exit 1
  i=$((i + 1))
  /bin/sleep 0.02
 done
 echo '{"type":"item.completed"`, 1)
	if gated == string(script) || os.WriteFile(path, []byte(gated), 0700) != nil {
		f.Fatal("could not gate the Slack fixture stream")
	}
	release := func() { _ = os.WriteFile(filepath.Join(f.x.f.dir, "withdraw-race-release"), nil, 0600) }
	f.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- f.execute() }()
	timeout := time.After(8 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(f.x.f.dir, "withdraw-race-ready")); err == nil {
			return release, done
		}
		select {
		case err := <-done:
			f.Fatalf("Slack exited before its stream barrier: %v", err)
		case <-timeout:
			f.Fatal("Slack stream missed its barrier")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func awaitWithdrawRace(t *testing.T, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("withdrawal or Slack settlement did not finish")
	}
}
