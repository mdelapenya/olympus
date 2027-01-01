package supervisor

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type selectedReport struct {
	Mode                                                                         string
	Available, Dirty                                                             bool
	Epoch                                                                        uint64
	Observed, Pending, Queued, Delivered, Rejected, Completed, Retired, WorkAcks int
	Associations                                                                 []runtimeAssociation
}

type runtimeAssociation struct {
	Scope, Delivery, State, Reason string
}

func inspectRuntime(ctx context.Context, op, dir string, out io.Writer) error {
	root, selected, err := selectedRoot(dir)
	if err != nil || !selected {
		return invalid
	}
	s, _, err := readRuntimeSelector(root)
	if err != nil {
		return err
	}
	report := selectedReport{Mode: s.Mode, Dirty: s.Dirty, Epoch: s.Metadata.Epoch}
	member := assignment.MemberKey{Installation: s.Metadata.Installation, Member: filepath.Base(dir)}
	actual, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return invalid
	}
	scope := reconstore.Scope{All: root == actual}
	if !scope.All {
		scope.Members = []assignment.MemberKey{member}
	}
	var state reconstore.State
	encode := func() error {
		if op == "reconcile-report" {
			return json.NewEncoder(out).Encode(report.observatory(state))
		}
		return json.NewEncoder(out).Encode(report)
	}
	store, err := openRuntimeStore(ctx, root, "reconciliation-inspect-sql.json", s.Metadata)
	if err != nil {
		if op != "reconcile-export" {
			return encode()
		}
		return err
	}
	defer store.Close()
	reader, err := reconmigration.OpenInspection(ctx, s.Metadata, store)
	if err != nil {
		if op == "reconcile-export" {
			return errStore
		}
		return encode()
	}
	if op == "reconcile-export" {
		if !scope.All {
			return invalid
		}
		archive, err := reader.Export(ctx)
		if err != nil {
			return errStore
		}
		return privatejson.WriteDurable(filepath.Join(root, "reconciliation-export.json"), json.RawMessage(archive), 0600)
	}
	state, _, err = reader.Snapshot(ctx, scope)
	if err == nil {
		report.Available = true
		report.add(state)
	}
	return encode()
}

func (r *selectedReport) add(state reconstore.State) {
	observed := map[reconstore.DeliveryKey]bool{}
	owners := map[assignment.EventRef]assignment.AssignmentKey{}
	sharedEvents := map[assignment.EventRef]bool{}
	ambiguous := map[assignment.EventRef]bool{}
	for k, row := range state.Assignments {
		if row.Retired {
			r.Retired++
		}
		if row.Turn == assignment.TurnFinished {
			r.Completed++
		}
		for event := range row.Events {
			if prior, exists := owners[event]; exists && prior != k {
				sharedEvents[event] = true
				if prior.Target != k.Target {
					ambiguous[event] = true
				}
			}
			owners[event] = k
		}
		for _, attempt := range row.Attempts {
			if attempt.Reason != "" {
				r.Associations = append(r.Associations, runtimeAssociation{
					Scope: key(k.Member, k.Target), Delivery: key(attempt.Reservation.LaunchID()),
					State: string(attempt.State), Reason: attempt.Reason,
				})
			}
		}
	}
	for _, row := range state.Records {
		switch v := row.Value.(type) {
		case reconstore.WorkAck:
			r.WorkAcks++
		case reconstore.Delivery:
			observed[v.Delivery] = true
		case reconstore.Recipient:
			observed[v.Delivery] = true
			ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: v.Member, Source: v.Delivery.Source}, Revision: v.Delivery.Revision}
			if owner, ok := owners[ref]; ok && !sharedEvents[ref] &&
				(v.State == assignment.EventPending || v.State == assignment.EventQueued) {
				// Older stores can retain an open recipient for a settled event.
				domain := state.Assignments[owner]
				if disposition, known := terminalRecipient(domain, domain.Events[ref]); known {
					v = disposition
				}
			}
			switch v.State {
			case assignment.EventPending:
				r.Pending++
			case assignment.EventQueued:
				r.Queued++
			case assignment.EventDelivered:
				r.Delivered++
			case assignment.EventRejected:
				r.Rejected++
			}
			subject := v.Delivery.Relay.Subject
			if subject == (assignment.Subject{}) {
				if !ambiguous[ref] {
					subject = owners[ref].Target
				}
			}
			r.Associations = append(r.Associations, runtimeAssociation{
				Scope: key(v.Member, subject), Delivery: key(v.Key().ID), State: string(v.State), Reason: v.Reason,
			})
		}
	}
	r.Observed = len(observed)
	slices.SortFunc(r.Associations, func(a, b runtimeAssociation) int {
		if n := strings.Compare(a.Scope, b.Scope); n != 0 {
			return n
		}
		return strings.Compare(a.Delivery, b.Delivery)
	})
}
