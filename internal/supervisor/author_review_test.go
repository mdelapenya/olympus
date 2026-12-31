package supervisor

import "testing"

func TestAuthorPullLink(t *testing.T) {
	p, g := sessionFixture()
	g.Scope = "team"
	id := g.id(p)
	var pr remotePR
	pr.Number = 12
	pr.State = "open"
	pr.User.Login = p.Reviewer
	pr.Body = "Channel: team\r\nIssue: Closes sample/service#42\r\nReviewers: @writer"
	snap := newSnapshot()
	snap.observeAuthor(&g, p, pr)
	j := Journal{Policy: p, AuthorAssignment: id, AuthorPR: snap.authorPR}
	if j.linkedPR(g) != 12 || id != g.id(p) {
		t.Fatal("lost author identity")
	}
	pr.Number = 13
	snap.observeAuthor(&g, p, pr)
	if snap.authorPR != -1 {
		t.Fatal("ambiguous PR")
	}
	pr.User.Login = "other"
	if g.ownsPull(p, pr) {
		t.Fatal("foreign author")
	}
	pr.User.Login = p.Reviewer
	pr.Body = "Issue: Closes other/service#42"
	if g.ownsPull(p, pr) {
		t.Fatal("foreign issue")
	}
	g.Issue++
	if j.linkedPR(g) != 0 {
		t.Fatal("link leaked to another assignment")
	}
}
func TestAuthorFeedback(t *testing.T) {
	p, g := sessionFixture()
	g.Scope = "team"
	s := service{Policy: p}
	var pr remotePR
	pr.Body = "Reviewers: @writer"
	pr.Head.SHA = head
	var f feedback
	f.User.Login = p.Author
	f.Commit = head
	f.ID = 76
	f.State = "CHANGES_REQUESTED"
	old := f
	old.ID++
	old.Commit = base
	outsider := f
	outsider.ID += 2
	outsider.User.Login = "other"
	dismissed := f
	dismissed.ID += 3
	dismissed.State = "DISMISSED"
	ticket := sessionTicket{AuthorPR: 12, Event: "same", Feedback: s.latestReview(pr, []feedback{f, old, outsider, dismissed})}
	if ticket.Feedback != 76 {
		t.Fatal(ticket)
	}
	for _, phase := range []string{"waiting", "complete", "running", "blocked"} {
		st := SessionStatus{State: phase, Event: "same", Session: nativeID, Boot: "same"}
		if ticket.due(st, g, "same") != (phase == "waiting" || phase == "complete") {
			t.Fatal(phase)
		}
		st.Feedback = 76
		if ticket.due(st, g, "same") {
			t.Fatal("duplicate", phase)
		}
	}
	g.Scope = "local"
	if ticket.due(SessionStatus{State: "complete", Session: nativeID}, g, "same") {
		t.Fatal("local assignment reopened")
	}
}

func TestIssueHeaderForms(t *testing.T) {
	for body, want := range map[string]int{"Issue: Closes #1": 1, "Issue: Fixes sample/service#42": 42, "Issue: Relates to #32": 32, "Issue: Fixes other/repo#42": 0, "Issue: Fixes #2 and #3": 0, "Issue: Closes #3\nIssue: Fixes #4": 0, "Issue: Fixes #0": 0} {
		if n := linkedIssue(body, "sample/service"); n != want {
			t.Fatal(body, n)
		}
	}
}
