package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/mdelapenya/olympus/internal/wake"
)

func TestCarryOverlappingDetail(t *testing.T) {
	for _, scenario := range []struct {
		name                          string
		terminal, targetFirst, failed bool
	}{
		{name: "terminal-checkpoint", terminal: true},
		{name: "scheduled-response-first"},
		{name: "targeted-response-first", targetFirst: true},
		{name: "targeted-provider-failure", targetFirst: true, failed: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			_, _, store := e2eStore(t)
			rt, x := runtimeFixture(t, store, "delivery-only")
			f, r := x.f, rt.owner
			h := f.github
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := h.acceptContext(ctx, x.batch); err != nil {
				t.Fatal(err)
			}
			target := e2eSubject(10)
			pin := reconciliationRepo{key: target.Repo, reader: r.repositoryReader(x.svc)}
			first := r.relayRecipient(githubWork{Epoch: x.batch.Epoch, Item: x.batch.Items[0], Member: f.policy.Handle})
			batch := x.batch
			newItem := batch.Items[0]
			newItem.Generation++
			batch.Items = []wake.Item{newItem}
			second := r.relayRecipient(githubWork{Epoch: batch.Epoch, Item: newItem, Member: f.policy.Handle})
			state := func() (assignment.EventState, assignment.EventState) {
				t.Helper()
				s, _, err := store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{first.Key(), second.Key()}})
				if err != nil {
					t.Fatal(err)
				}
				a, _ := s.Records[first.Key()].Value.(reconstore.Recipient)
				b, _ := s.Records[second.Key()].Value.(reconstore.Recipient)
				return a.State, b.State
			}
			var independent reconstore.Recipient
			if scenario.failed {
				item := x.batch.Items[0]
				item.Number++
				independent = r.relayRecipient(githubWork{Epoch: batch.Epoch, Item: item, Member: f.policy.Handle})
				if _, err := r.writeRelayRecipients(ctx, []reconstore.Recipient{independent}); err != nil {
					t.Fatal(err)
				}
			}
			if scenario.terminal {
				if err := h.acceptContext(ctx, batch); err != nil {
					t.Fatal(err)
				}
				second.State, second.Reason, second.Proof = assignment.EventDelivered, "", reconciliationDigest("fixture-terminal")
				_, versions, err := store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{second.Key()}})
				if err != nil {
					t.Fatal(err)
				}
				err = r.write(ctx, second.Proof, reconstore.Expect{VersionSet: versions},
					reconstore.Delta{Records: []reconstore.Row{{Value: second, Version: 2}}})
				if err != nil {
					t.Fatal(err)
				}
				// Reproduce a durable prefix with an older queued SQL recipient.
				first.State, first.Proof = assignment.EventQueued, reconciliationDigest("fixture-queued")
				_, versions, err = store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{first.Key()}})
				if err != nil {
					t.Fatal(err)
				}
				err = r.write(ctx, first.Proof, reconstore.Expect{VersionSet: versions},
					reconstore.Delta{Records: []reconstore.Row{{Value: first, Version: 2}}})
				if err != nil {
					t.Fatal(err)
				}
			}

			scheduledRead, targetRead := make(chan struct{}, 4), make(chan struct{}, 1)
			releaseScheduled, releaseTarget := make(chan struct{}), make(chan struct{})
			releaseRetry := make(chan struct{})
			var primaryScheduledReads atomic.Int32
			var row remotePR
			n := 1
			row.Number, row.State, row.User.Login, row.Head.SHA, row.Base.SHA, row.ChangedFiles = 31, "closed", x.Policy.Author, head, base, &n
			row.Body = "Reviewers: @reader"
			raw, err := json.Marshal(row)
			if err != nil {
				t.Fatal(err)
			}
			s := x.svc
			s.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/sample/service":
					return response(`{"id":10,"full_name":"sample/service"}`), nil
				case "/graphql":
					return response(`{"data":{"viewer":{"login":"reader"}}}`), nil
				case "/repos/sample/service/pulls":
					return response("[]"), nil
				case "/repos/sample/service/pulls/32":
					other := row
					other.Number = 32
					body, err := json.Marshal(other)
					return response(string(body)), err
				case "/repos/sample/service/pulls/31":
					entered, release := scheduledRead, releaseScheduled
					if targeted(req.Context()) {
						entered, release = targetRead, releaseTarget
					} else if primaryScheduledReads.Add(1) == 2 && !scenario.targetFirst && !scenario.terminal {
						release = releaseRetry
					}
					entered <- struct{}{}
					select {
					case <-release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
					if scenario.failed && targeted(req.Context()) {
						return nil, errors.New("fixture detail unavailable")
					}
					return response(string(raw)), nil
				default:
					return nil, fmt.Errorf("unexpected provider path %s", req.URL.Path)
				}
			})}
			waitRead := func(entered <-chan struct{}) uint64 {
				t.Helper()
				select {
				case <-entered:
				case <-ctx.Done():
					t.Fatal("detail read did not reach provider")
				}
				scope := reconciliationScope(observation.ScanScope{Provider: observation.GitHub, Member: r.member(s.Handle), Reader: pin.reader, Repo: pin.key, Subject: target, Endpoint: "detail"}).Key()
				all, _, err := store.Snapshot(ctx, reconstore.Scope{All: true})
				if err != nil {
					t.Fatal(err)
				}
				for _, record := range all.Records {
					if cursor, ok := record.Value.(reconstore.ScanCursor); ok && cursor.Scope.Key() == scope {
						return cursor.Allocated
					}
				}
				t.Fatal("missing detail token")
				return 0
			}
			waitResult := func(result <-chan error) error {
				t.Helper()
				select {
				case err := <-result:
					return err
				case <-ctx.Done():
					t.Fatal("detail read did not return")
					return ctx.Err()
				}
			}
			scheduled := make(chan error, 1)
			go func() { scheduled <- r.scanPulls(ctx, s) }()
			t.Logf("scheduled captured generation 1 with token %d", waitRead(scheduledRead))
			if !scenario.terminal {
				if err := h.acceptContext(ctx, batch); err != nil {
					t.Fatal(err)
				}
			}
			e := engine{Journal: &Journal{reconciliation: r}, paused: func() bool { return false }}
			optional := make(chan error, 1)
			if scenario.terminal {
				close(releaseTarget)
			}
			go func() { optional <- e.consumeGithub(ctx, s, f) }()
			if scenario.terminal {
				if err := waitResult(optional); err != nil {
					t.Fatal(err)
				}
				redundant := len(targetRead) != 0
				h.mu.Lock()
				checkpointCount, optionalUsage := len(h.state.Pending), len(h.state.Usage)
				h.mu.Unlock()
				if redundant {
					t.Logf("redundant targeted captured generation 2 with token %d", waitRead(targetRead))
				}
				close(releaseScheduled)
				err := waitResult(scheduled)
				a, b := state()
				if redundant || checkpointCount != 0 || optionalUsage != 0 || err != nil || a != assignment.EventRejected || b != assignment.EventDelivered {
					t.Fatalf("terminal compatibility detail=%t checkpoint=%d metered=%d scheduled err=%v old=%s new=%s", redundant, checkpointCount, optionalUsage, err, a, b)
				}
				return
			}

			t.Logf("targeted captured generation 2 with token %d", waitRead(targetRead))
			if scenario.targetFirst {
				close(releaseTarget)
				err := waitResult(optional)
				if (err != nil) != scenario.failed {
					t.Fatalf("targeted error = %v", err)
				}
				a, b := state()
				if a != assignment.EventPending || (b == assignment.EventRejected) == scenario.failed {
					t.Fatalf("targeted read advanced uncaptured or failed generation: old=%s new=%s", a, b)
				}
			}
			close(releaseScheduled)
			var newest reconstore.Recipient
			if !scenario.targetFirst {
				t.Logf("scheduled recovery retained generation 1 with fresh token %d", waitRead(scheduledRead))
				close(releaseTarget)
				if err := waitResult(optional); !errors.Is(err, reconstore.ErrConflict) {
					t.Fatalf("superseded targeted disposition returned %v", err)
				}
				newItem.Generation++
				batch.Items = []wake.Item{newItem}
				newest = r.relayRecipient(githubWork{Epoch: batch.Epoch, Item: newItem, Member: f.policy.Handle})
				if err := h.acceptContext(ctx, batch); err != nil {
					t.Fatal(err)
				}
				if err := e.consumeGithub(ctx, s, f); !errors.Is(err, errScheduledDetailRecovery) {
					t.Fatalf("new optional allocation did not yield to scheduled recovery: %v", err)
				}
				close(releaseRetry)
			}
			if err := waitResult(scheduled); err != nil {
				t.Fatalf("scheduled pass did not recover its exact generation: %v", err)
			}
			a, b := state()
			if a != assignment.EventRejected || (!scenario.targetFirst || scenario.failed) && b != assignment.EventPending {
				t.Fatalf("scheduled read did not preserve original capture: old=%s new=%s", a, b)
			}
			if scenario.failed {
				state, _, err := store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{independent.Key()}})
				row, ok := state.Records[independent.Key()].Value.(reconstore.Recipient)
				if err != nil || !ok || row.State != assignment.EventRejected {
					t.Fatalf("failed targeted detail blocked independent subject: %v %+v", err, row)
				}
			}
			if !scenario.targetFirst {
				state, _, err := store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{newest.Key()}})
				row, ok := state.Records[newest.Key()].Value.(reconstore.Recipient)
				if err != nil || !ok || row.State != assignment.EventPending {
					t.Fatalf("scheduled recovery advanced new generation: %v %+v", err, row)
				}
			}
			if err := r.scanPulls(ctx, s); err != nil {
				t.Fatal(err)
			}
			a, b = state()
			if a != assignment.EventRejected || b != assignment.EventRejected {
				t.Fatalf("independent retry did not settle both exact generations: old=%s new=%s", a, b)
			}
			if !scenario.targetFirst {
				state, _, err := store.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{newest.Key()}})
				row, ok := state.Records[newest.Key()].Value.(reconstore.Recipient)
				if err != nil || !ok || row.State != assignment.EventRejected {
					t.Fatalf("fresh scheduled read did not settle newest generation: %v %+v", err, row)
				}
			}
		})
	}
}
