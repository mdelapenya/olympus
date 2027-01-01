package supervisor

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestObservatoryProjection(t *testing.T) {
	k := assignment.AssignmentKey{Member: assignment.MemberKey{Installation: "private", Member: "reader"}, Target: assignment.Subject{Kind: assignment.Issue, Number: 17}, Role: assignment.Reviewer, Phase: assignment.Implementation}
	row := assignment.Assignment{Binding: assignment.PRBinding{Subject: assignment.Subject{Kind: assignment.PR, Number: 42}, Head: strings.Repeat("a", 40), Author: "private"}, Attempts: map[assignment.LaunchID]assignment.Attempt{
		{1}: {State: assignment.AttemptRunning, Reservation: assignment.Reservation{Attempt: 1, Checkout: "private"}, Process: "private"},
		{2}: {State: assignment.AttemptAmbiguous, Reservation: assignment.Reservation{Attempt: 2, Generation: 1}},
	}}
	state := reconstore.State{State: assignment.State{Assignments: map[assignment.AssignmentKey]assignment.Assignment{k: row}}}
	s := selectedReport{Mode: "active", Available: true, Epoch: 3, Queued: 2, Associations: []runtimeAssociation{{Reason: "private"}}}
	data, err := json.Marshal(s.observatory(state))
	if err != nil || bytes.Contains(data, []byte("private")) {
		t.Fatal("unsafe report", err)
	}
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	r := ReadReport(path)
	if r == nil || r.Reconciliation.Queued != 2 || len(r.Work) != 1 {
		t.Fatal("missing report")
	}
	w := r.Work[0]
	if w.Phase != "running" || w.Issue != 17 || w.PR != 42 || w.Head != row.Binding.Head || w.Attempts != 2 {
		t.Fatal(w)
	}
	row.Generation = 1
	if displayPhase(row) != "blocked" {
		t.Fatal("ambiguous launch")
	}
	row.Retired = true
	if displayPhase(row) != "retired" {
		t.Fatal("retirement")
	}
	s.Available = false
	if r := s.observatory(state); !r.Degraded || len(r.Work) != 0 || r.Reconciliation.Queued != 0 {
		t.Fatal("outage displayed old work")
	}
}
