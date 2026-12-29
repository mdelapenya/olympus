package supervisor

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// Scope the reusable list to one scheduled cycle and provider identity.
// Recovery and targeted reads never inherit this context.
type authorPageKey struct{}
type authorPages struct {
	policy Policy
	rows   []remotePR
}

func (s service) discoverAuthor(ctx context.Context, g SessionGrant) (int, error) {
	if err := s.githubIdentity(ctx); err != nil {
		return 0, err
	}
	rows, err := pages[remotePR](ctx, s, s.pulls())
	if err != nil {
		return 0, err
	}
	snap := newSnapshot()
	for _, pr := range rows {
		p, err := s.convert(pr)
		if err != nil || !p.Open || snap.Pulls[p.Number].Number != 0 {
			return 0, unavailable
		}
		snap.Pulls[p.Number] = p
		snap.observeAuthor(&g, s.Policy, pr)
	}
	if cache, ok := ctx.Value(authorPageKey{}).(*authorPages); ok {
		cache.policy, cache.rows = s.Policy, rows
	}
	if snap.authorPR < 0 {
		return 0, changed
	}
	return snap.authorPR, nil
}

// Bind the issue grant to an open pull without changing the native session
// identity. Only the enrolled author's own header can establish the link.
func (g *SessionGrant) ownsPull(p Policy, pr remotePR) bool {
	if g == nil || g.Scope != "team" || g.Role != "author" || g.Repo != p.Repo || pr.User.Login != p.Reviewer || pr.State != "open" || pr.Number <= 0 {
		return false
	}
	if g.PR != 0 {
		return g.PR == pr.Number
	}
	return linkedIssue(pr.Body, p.Repo) == g.Issue && g.Issue > 0
}

func linkedIssue(body, repo string) int {
	lines := strings.SplitN(body, "\n", 4)
	found := 0
	for _, line := range lines[:min(3, len(lines))] {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Issue:") {
			continue
		}
		if found != 0 {
			return 0
		}
		ref := strings.TrimSpace(strings.TrimPrefix(line, "Issue:"))
		for _, verb := range []string{"Closes ", "Fixes ", "Relates to "} {
			if !strings.HasPrefix(ref, verb) {
				continue
			}
			value := strings.TrimPrefix(strings.TrimPrefix(ref, verb), repo)
			n, err := strconv.Atoi(strings.TrimPrefix(value, "#"))
			if err == nil && n > 0 && value == fmt.Sprintf("#%d", n) {
				found = n
			}
		}
		if found == 0 {
			return 0
		}
	}
	return found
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
	if (t.discussionChanged(st) || t.newAlert(st)) && st.Session != "" && g.Scope == "team" && (st.State == "waiting" || st.State == "complete") && g.Resume >= st.Resume {
		return true
	}
	if t.EventActor != "" && g.Role == "engineer" && st.exitedThread() {
		return t.Event != st.Event
	}
	if t.EventActor != "" && g.Role == "engineer" && st.Session != "" && (st.State == "waiting" || st.State == "complete" || st.State == "blocked") {
		return t.Event != st.Event || st.State == "waiting" && st.PR > 0 && t.Feedback > st.Feedback
	}
	if (st.State == "complete" || st.State == "waiting") && st.Session != "" && g.Role == "author" && g.Scope == "team" && t.AuthorPR > 0 && t.Feedback > st.Feedback && g.Resume >= st.Resume {
		return true
	}
	return sessionDue(st, g, t.Event, boot)
}
