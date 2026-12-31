package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type settleStartingWriter struct {
	reconstore.Writer
	attempt assignment.Reservation
	started func(context.Context) error
}

func (w settleStartingWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	receipt, err := w.Writer.Apply(ctx, id, expect, delta)
	if err == nil && delta.Assignments[w.attempt.Assignment].Attempts[w.attempt.LaunchID()].State == assignment.AttemptStarting {
		err = w.started(ctx)
	}
	return receipt, err
}

func TestSettleSelectedStartingDolt(t *testing.T) {
	for _, order := range []string{"inhibitor-first", "starting-first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			x := newExecutionFixture(t)
			dsn := e2eDatabase(t)
			meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: x.k.Member.Installation, Epoch: 1, Manifest: assignment.Digest{1}}
			store, err := reconstore.Initialize(ctx, dsn, meta)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			x.writer = store
			pull, _ := x.x.svc.convert(x.x.rows[0])
			pin := x.repositories[x.g.Repo]
			read := observation.ScanScope{Provider: observation.GitHub, Member: x.k.Member, Reader: pin.reader, Repo: pin.key,
				Subject: x.k.Target, Endpoint: "detail"}
			token, err := store.AllocateRead(ctx, reconciliationScope(read))
			if err != nil {
				t.Fatal(err)
			}
			proof := typedFixtureReview(t, x.k, x.x.Policy, pull)
			ref := slackReviewEvent(x.k.Member, proof.request.Source)
			rec := assignmentRecipient(ref)
			rec.State, rec.Reason = assignment.EventQueued, "review-admitted"
			fanout := reconstore.Fanout{Delivery: reconstore.Delivery{Delivery: rec.Delivery,
				Recipients: []assignment.MemberKey{rec.Member}, Proof: ref.Revision}, Recipients: []reconstore.Recipient{rec}}
			if _, err := store.ObserveAndFanout(ctx, reconstore.ChangeID(ref.ID()), x.epoch, fanout); err != nil {
				t.Fatal(err)
			}
			if err := x.acceptReview(ctx, x.k, pull, proof, token); err != nil {
				t.Fatal(err)
			}
			res, err := x.reserveSelected(ctx, x.k, ref, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease)
			if err != nil {
				t.Fatal(err)
			}
			fact := assignment.Observation{Scope: x.k.Fence(), Key: assignment.ObservationKey{Stream: "fixture-detail", Sequence: 999},
				OrderDomain: "fixture-detail", Order: 999, Status: assignment.Removed, Proof: assignment.Digest{99}}
			starts := filepath.Join(x.x.f.dir, "settle-selected-starts")
			cmd := exec.Command("/bin/sh", "-c", `printf 'start\n' >> "$1"`, "sh", starts)
			didRetire := make(chan error, 1)
			x.writer = settleStartingWriter{Writer: store, attempt: res, started: func(check context.Context) error {
				if order != "starting-first" || cmd.Process != nil {
					t.Fatal("local launch did not follow the expected Starting commit")
				}
				go func() { didRetire <- x.applyRetirement(ctx, fact) }()
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				for {
					state, _, err := store.Snapshot(check, executionScope(x.k))
					if err != nil || pendingFenceInhibition(state, fact.Scope) {
						return err
					}
					select {
					case <-check.Done():
						return check.Err()
					case err := <-didRetire:
						t.Fatalf("retirement bypassed the held launch gate: %v", err)
					case <-ticker.C:
					}
				}
			}}
			prepare := func(check context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
				p, err := x.releaseProof(check, a)
				if order == "inhibitor-first" {
					err = errors.Join(err, x.applyRetirement(check, fact))
				}
				return p, err
			}
			err = x.startSelected(ctx, x.x.f.dir, x.g, res, prepare, cmd)
			wantStart := order == "starting-first"
			if wantStart {
				if err != nil || cmd.Process == nil {
					t.Fatalf("authorized process did not start: %v", err)
				}
				if err := cmd.Wait(); err != nil {
					t.Fatal(err)
				}
				if err := <-didRetire; err != nil {
					t.Fatal(err)
				}
				if err := x.launchUpdate(ctx, res, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, reconstore.ErrConflict) || cmd.Process != nil {
				t.Fatalf("stale launch was not refused: %v", err)
			}
			log, logErr := os.ReadFile(starts)
			if wantStart && (logErr != nil || string(log) != "start\n") || !wantStart && !os.IsNotExist(logErr) {
				t.Fatalf("local starts=%q, err=%v", log, logErr)
			}
			state, _, err := store.Snapshot(ctx, executionScope(x.k))
			if err != nil {
				t.Fatal(err)
			}
			row := state.Assignments[x.k]
			if !row.Retired || row.Turn != "" || row.Attempts[res.LaunchID()].Progress != (assignment.Digest{}) || len(row.Effects) != 0 {
				t.Fatal("revocation did not fence later progress")
			}
			if wantStart {
				settleRecipientState(t, state, rec, assignment.EventDelivered)
			} else {
				settleRecipientState(t, state, rec, assignment.EventRejected)
			}
		})
	}
}
