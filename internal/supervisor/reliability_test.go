package supervisor

import (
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
