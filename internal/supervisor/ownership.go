package supervisor

import (
	"context"
	"path/filepath"
	"regexp"
	"strconv"
)

// Issue and pull numbers share a namespace within one repository.
// References are routing hints only. Grants and live authorization still apply.
var workRef = regexp.MustCompile(`https://github\.com/([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)/(?:pull|issues)/([1-9][0-9]*)\b|(?:^|[[:space:](])#([1-9][0-9]*)\b`)

func reference(repo, text string) int {
	n := 0
	for _, match := range workRef.FindAllStringSubmatch(text, -1) {
		if match[1] != "" && match[1] != repo {
			return -1
		}
		id, err := strconv.Atoi(match[2] + match[3])
		if err != nil || n != 0 && n != id {
			return -1
		}
		n = id
	}
	return n
}
func (m *Mention) anchor() string {
	if m.Anchor != "" {
		return m.Anchor
	}
	return m.Thread
}
func reviewOwner(n int) string { return "review-" + strconv.Itoa(n) }
func (j *Journal) bindEvent(m *Mention, text string) {
	n := reference(j.Policy.Repo, text)
	m.Subject = n
	if n < 0 {
		m.Anchor = m.Request
		return
	}
	same := func(thread string, issue, pr int) bool {
		if n > 0 {
			return n == issue || n == pr
		}
		return thread == m.Thread
	}
	if g := j.session; g != nil && g.Scope == "team" {
		id := g.id(j.Policy)
		req := g.Request
		if req == "" {
			req = j.SessionRequests[id]
		}
		if first := j.Mentions[req]; first != nil && same(first.Thread, g.Issue, j.linkedPR(*g)) {
			m.Owner = id
			return
		}
	}
	for id, r := range j.Receipts {
		if j.nativeRequest(r) != nil && same(r.Thread, 0, r.PR) && (j.ReviewSessions[r.PR].Request == id || j.ReviewSessions[r.PR].Request == "") {
			if m.Owner != "" && m.Owner != reviewOwner(r.PR) {
				m.Owner = ""
				return
			}
			m.Owner = reviewOwner(r.PR)
		}
	}
	if m.Owner != "" {
		return
	}
	// Keep the first workspace and session even when Slack delivers another
	// thread before the first runner has persisted its native session ID.
	var anchor string
	for thread, st := range j.ThreadSessions {
		if same(thread, st.Issue, st.PR) {
			if anchor != "" && anchor != thread {
				m.Anchor = m.Request
				return
			}
			anchor = thread
		}
	}
	if anchor != "" {
		m.Anchor = anchor
		return
	}
	conflict := func(anchor string) bool {
		st := j.ThreadSessions[anchor]
		return n > 0 && (st.PR > 0 || st.Issue > 0) && !same(anchor, st.Issue, st.PR)
	}
	for _, old := range j.Mentions {
		if old == nil || old == m || old.Owner != "" || old.Anchor == "" || conflict(old.anchor()) || old.Phase == "retired" {
			continue
		}
		if n > 0 && old.Subject == n || n == 0 && old.Thread == m.Thread {
			if anchor != "" && old.anchor() != anchor {
				m.Anchor = m.Request
				return
			}
			anchor = old.anchor()
		}
	}
	if anchor == "" {
		anchor = m.Thread
		if conflict(anchor) {
			anchor = m.Request
		}
		if n > 0 {
			for _, old := range j.Mentions {
				if old != nil && old != m && old.Thread == m.Thread && old.Subject > 0 && old.Subject != n {
					anchor = m.Request
					break
				}
			}
		}
	}
	m.Anchor = anchor
}

// The assignment runner consumes cross-thread deliveries under session.lock.
// A crash before it records the event leaves the receipt eligible for retry.
func (e *engine) alert(ctx context.Context, s service, owner string, st SessionStatus, t *sessionTicket) error {
	if e.native == nil || s.secondary {
		return nil
	}
	var next *Mention
	for _, m := range e.Mentions {
		if m == nil || m.Owner != owner || m.Phase != "event" {
			continue
		}
		if m.Request == st.Alert {
			// The checkpoint precedes exec. Revalidate this delivery before
			// considering newer alerts, even if they arrived out of order.
			if st.State == "running" || st.State == "interrupted" {
				next = m
				break
			}
			if st.State == "waiting" || st.State == "complete" || st.State == "blocked" {
				m.Phase = "dispatched"
				if err := e.save(); err != nil {
					return err
				}
			}
			continue
		}
		if next == nil || slackTime(m.Request).Before(slackTime(next.Request)) {
			next = m
		}
	}
	if next == nil {
		return nil
	}
	var cfg mentionConfig
	if readPrivate(filepath.Join(e.native.dir, "mentions.json"), &cfg) != nil || !cfg.allowed(s.Policy, next.Actor) || !e.native.accepts(s.Policy, next.Actor, next.Request) || !slackTime(next.Request).After(slackTime(cfg.Since)) {
		return badHandoff
	}
	ok, err := s.eventPresent(ctx, next)
	if err != nil {
		return err
	}
	if !ok {
		next.Phase = "retired"
		return e.save()
	}
	t.Alert = next.Request
	t.Thread = next.Thread
	return nil
}
func (t sessionTicket) newAlert(st SessionStatus) bool {
	return t.Alert != "" && (t.Alert != st.Alert || st.State == "running" || st.State == "interrupted") && stamp.MatchString(t.Alert)
}
