package supervisor

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestUnmatchedReceiptSurvivesRestart(t *testing.T) {
	f := setup()
	e := f.restart()
	e.Receipts["ping"] = Receipt{ID: "ping", PR: 1, Seen: f.now, Actor: "U1"}
	s := newSnapshot()
	s.excluded[1] = "policy-excluded"
	e.classify(s)
	raw, _ := json.Marshal(e.Journal)
	var j Journal
	if json.Unmarshal(raw, &j) != nil {
		t.Fatal("restart")
	}
	check := func(state string) {
		q := j.requests(f.now.Add(time.Minute))
		if len(q) != 1 || q[0].State != state || q[0].AgeSeconds != 60 {
			t.Fatal(q)
		}
	}
	check("policy-excluded")
	s.excluded[1] = "reassigned"
	j.classify(s)
	check("reassigned")
	j.Jobs[1] = &Job{Phase: "running", Request: "ping", Execution: "run"}
	check("accepted")
	j.Jobs[1].Phase = "complete"
	check("confirmed")
}

type failedPrep struct{}

func (failedPrep) run(context.Context, Policy, Job, func() error) (result, error) {
	return result{}, preparationError("fetch")
}
func TestPreparationBudget(t *testing.T) {
	f := setup()
	for i := 1; i <= 4; i++ {
		e := f.restart()
		e.worker = failedPrep{}
		if err := e.cycle(t.Context()); err == nil {
			t.Fatal("expected failure")
		}
		j := f.restart().Jobs[1]
		if e.Runs != 0 || j.Attempts != 0 || j.Preparations != min(i, 3) || j.PreparationFailure != "fetch" {
			t.Fatal(e.Runs, j)
		}
	}
	f = setup()
	f.failure = "worker"
	e := f.restart()
	if e.cycle(t.Context()) == nil || f.restart().Runs != 1 || f.restart().Jobs[1].Phase != "running" {
		t.Fatal("missing durable release")
	}
}
