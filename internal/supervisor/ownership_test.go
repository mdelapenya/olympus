package supervisor

import "testing"

func TestAssignmentRouting(t *testing.T) {
	p, g := sessionFixture()
	e := setup().restart()
	e.Policy = p
	e.Mentions = map[string]*Mention{}
	send := func(ts, thread, text string) *Mention {
		m := &Mention{Job: Job{Request: ts, Thread: thread, Phase: "event"}}
		e.Mentions[ts] = m
		e.bindEvent(m, text)
		return m
	}
	first := send("101.2", "101.2", "design #42")
	next := send("102.1", "102.1", "see <https://github.com/"+p.Repo+"/issues/42#issuecomment-1|issue #42>")
	if first.anchor() != next.anchor() || next.Thread == first.Thread || send("103.1", "102.1", "any news?").anchor() != first.Thread {
		t.Fatal(first, next)
	}
	for i, text := range []string{"#42 and #43", "https://github.com/other/project/pull/42", "#55"} {
		ts := []string{"104.1", "105.1", "106.1"}[i]
		if m := send(ts, first.Thread, text); m.Owner != "" || m.anchor() != ts {
			t.Fatal(m)
		}
	}
	g.Scope = "team"
	g.Request = first.Request
	e.session = &g
	e.AuthorAssignment = g.id(p)
	e.AuthorPR = 99
	for _, text := range []string{"issue #42", "PR #99"} {
		if m := send("108.1", "108.1", text); m.Owner != g.id(p) {
			t.Fatal(m)
		}
	}
}
