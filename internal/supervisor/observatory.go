package supervisor

import (
	"cmp"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// ReconciliationSummary deliberately excludes association IDs, reasons,
// transport data and execution proofs from the operator's inspection view.
type ReconciliationSummary struct {
	Mode                                                                         string
	Available                                                                    bool
	Epoch                                                                        uint64
	Observed, Pending, Queued, Delivered, Rejected, Completed, Retired, WorkAcks int
	Assignments                                                                  int
}

func (s selectedReport) observatory(state reconstore.State) Report {
	x := &ReconciliationSummary{Mode: s.Mode, Available: s.Available, Epoch: s.Epoch}
	r := Report{At: time.Now().UTC(), Degraded: !s.Available, Reconciliation: x}
	if !s.Available {
		return r
	}
	x.Observed, x.Pending, x.Queued = s.Observed, s.Pending, s.Queued
	x.Delivered, x.Rejected, x.Completed, x.Retired, x.WorkAcks = s.Delivered, s.Rejected, s.Completed, s.Retired, s.WorkAcks
	x.Assignments = len(state.Assignments)
	for k, row := range state.Assignments {
		if !name.MatchString(k.Member.Member) || len(k.Member.Member) > 100 {
			continue
		}
		w := Summary{Owner: k.Member.Member, Role: string(k.Role), Stage: string(k.Phase), Phase: displayPhase(row), Attempts: len(row.Attempts)}
		if k.Target.Kind == assignment.PR {
			w.PR = int(k.Target.Number)
		} else {
			w.Issue = int(k.Target.Number)
		}
		if k.Target.Kind == assignment.Issue && row.Binding.Subject.Kind == assignment.PR {
			w.PR = int(row.Binding.Subject.Number)
		}
		if sha.MatchString(row.Revision.Head) {
			w.Head = row.Revision.Head
		} else if sha.MatchString(row.Binding.Head) {
			w.Head = row.Binding.Head
		}
		r.Work = append(r.Work, w)
	}
	priority := map[string]int{"blocked": 0, "running": 1, "starting": 2, "queued": 3, "waiting": 4, "finished": 5, "retired": 6}
	slices.SortFunc(r.Work, func(a, b Summary) int {
		return cmp.Or(
			cmp.Compare(priority[a.Phase], priority[b.Phase]),
			cmp.Compare(a.Owner, b.Owner),
			cmp.Compare(b.PR, a.PR),
			cmp.Compare(b.Issue, a.Issue),
			cmp.Compare(a.Role, b.Role),
			cmp.Compare(a.Stage, b.Stage),
			cmp.Compare(a.Head, b.Head),
			cmp.Compare(b.Attempts, a.Attempts),
		)
	})
	r.Work = r.Work[:min(100, len(r.Work))]
	return r
}

// An earlier revision's worker may still be settling. Only describe a
// launch for the current generation and revision as active.
func displayPhase(row assignment.Assignment) string {
	if row.Retired {
		return "retired"
	}
	if row.Turn == assignment.TurnBlocked {
		return "blocked"
	}
	var latest assignment.Attempt
	for _, a := range row.Attempts {
		r := a.Reservation
		if !a.Superseded && r.Generation == row.Generation && r.Revision == row.Revision && r.Attempt > latest.Reservation.Attempt {
			latest = a
		}
	}
	switch latest.State {
	case assignment.AttemptAmbiguous:
		return "blocked"
	case assignment.AttemptReserved:
		return "queued"
	case assignment.AttemptStarting, assignment.AttemptLocalStarted:
		return "starting"
	case assignment.AttemptRunning:
		return "running"
	}
	if row.Turn == assignment.TurnFinished {
		return "finished"
	}
	return "waiting"
}
