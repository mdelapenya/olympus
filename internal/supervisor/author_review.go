package supervisor

import (
	"fmt"
	"strings"
)

// Bind the issue grant to an open pull without changing the native session
// identity. Only the enrolled author's own header can establish the link.
func (g *SessionGrant) ownsPull(p Policy, pr remotePR) bool {
	if g == nil || g.Scope != "team" || g.Role != "author" || g.Repo != p.Repo || pr.User.Login != p.Reviewer || pr.State != "open" || pr.Number <= 0 {
		return false
	}
	if g.PR != 0 {
		return g.PR == pr.Number
	}
	lines := strings.SplitN(pr.Body, "\n", 4)
	for _, line := range lines[:min(3, len(lines))] {
		line = strings.TrimSpace(line)
		if line == fmt.Sprintf("Issue: Closes %s#%d", p.Repo, g.Issue) || line == fmt.Sprintf("Issue: Closes #%d", g.Issue) {
			return true
		}
	}
	return false
}

func (snap *Snapshot) observeAuthor(g *SessionGrant, p Policy, pr remotePR) {
	if !g.ownsPull(p, pr) {
		return
	}
	if snap.authorPR != 0 && snap.authorPR != pr.Number {
		snap.authorPR = -1
		return
	}
	snap.authorPR = pr.Number
}

func (j *Journal) linkedPR(g SessionGrant) int {
	if g.PR > 0 {
		return g.PR
	}
	if g.Role == "author" && g.Scope == "team" && j.AuthorAssignment == g.id(j.Policy) && j.AuthorPR > 0 {
		return j.AuthorPR
	}
	return 0
}

func (s service) latestReview(pr remotePR, rows []feedback) int64 {
	var latest int64
	for _, row := range rows {
		if row.Commit != pr.Head.SHA || row.User.Login == s.Reviewer || s.senderFor(row.User.Login) == "" || !hasReviewer(pr.Body, row.User.Login) {
			continue
		}
		switch row.State {
		case "APPROVED", "CHANGES_REQUESTED", "COMMENTED":
			latest = max(latest, row.ID)
		}
	}
	return latest
}

func (t sessionTicket) due(st SessionStatus, g SessionGrant, boot string) bool {
	if t.EventActor != "" && g.Role == "engineer" && st.Session != "" && (st.State == "waiting" || st.State == "complete" || st.State == "blocked") {
		return t.Event != st.Event || st.State == "waiting" && st.PR > 0 && t.Feedback > st.Feedback
	}
	if (st.State == "complete" || st.State == "waiting") && st.Session != "" && g.Role == "author" && g.Scope == "team" && t.AuthorPR > 0 && t.Feedback > st.Feedback && g.Resume >= st.Resume {
		return true
	}
	return sessionDue(st, g, t.Event, boot)
}
