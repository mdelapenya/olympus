package supervisor

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
)

// A private journal pins the source selected at intake. Session output cannot
// establish a source or a repository grant.
func (t sessionTicket) localEvidence(dir string, p Policy, g SessionGrant) (Journal, *Mention, string, error) {
	var j Journal
	var configured Policy
	if readPrivate(filepath.Join(dir, "journal.json"), &j) != nil || readPrivate(filepath.Join(dir, "policy.json"), &configured) != nil {
		return j, nil, "", changed
	}
	if g.paused(dir) {
		return j, nil, "", changed
	}
	cfg, err := readMentionConfig(dir, p)
	if err != nil {
		return j, nil, "", err
	}
	var enrollment *reviewEnrollment
	var route = p
	if t.Review != nil || t.EventActor != "" {
		enrollment, err = reviewConfig(dir, p)
		if err != nil || enrollment == nil {
			return j, nil, "", changed
		}
	}
	if g.Repo != p.Repo {
		routes, err := reviewPolicies(dir, p)
		repo := j.Repositories[g.Repo]
		route = routes[g.Repo]
		if err != nil || repo == nil || repo.Grant != key(route) {
			return j, nil, "", changed
		}
		j.Receipts, j.Jobs, j.ReviewSessions = repo.Receipts, repo.Jobs, repo.ReviewSessions
	}
	request := g.Request
	switch {
	case t.EventActor != "":
		request = t.Event
	case request == "":
		request = j.SessionRequests[g.id(p)]
	}
	m := j.Mentions[request]
	if m == nil || m.Request != request || m.Digest == "" || !stamp.MatchString(m.Thread) ||
		m.Execution != key("mention", p.Workspace, p.Channel, p.Bot, request) ||
		!enrolled(request, p.Since) || !slackTime(request).After(slackTime(cfg.Since)) ||
		t.SourceDigest != "" && t.SourceDigest != m.Digest || t.SourceRevision != "" && t.SourceRevision != m.SourceRevision {
		return j, nil, "", changed
	}
	if t.EventActor != "" {
		anchor := t.Anchor
		if anchor == "" {
			anchor = t.Thread
		}
		if m.Actor != t.EventActor || m.Thread != t.Thread || m.anchor() != anchor || m.Owner != "" || m.Phase != "event" && m.Phase != "dispatched" || !cfg.allowed(p, m.Actor) || !enrollment.accepts(p, m.Actor, m.Request) {
			return j, nil, "", changed
		}
	} else if t.Review == nil && (m.Actor != g.Sender || m.Phase != "complete" && m.Phase != "dispatched" || !cfg.allowed(p, m.Actor)) {
		return j, nil, "", changed
	}
	var rt ReviewSession
	var receipt Receipt
	var job *Job
	pr := max(g.PR, t.AuthorPR, t.ThreadPR)
	if pr > 0 {
		rt, job = j.ReviewSessions[pr], j.Jobs[pr]
		if job != nil && (job.pendingPublication() || job.Phase == "running" || job.Phase == "starting") {
			return j, nil, "", changed
		}
	}
	if t.Review != nil {
		id := p.Workspace + "/" + p.Channel + "/" + request
		receipt = j.Receipts[id]
		if rt.Request != id || rt.Head != t.Event || rt.Status.Assignment != t.Assignment || !slackTime(request).After(rt.RetiredAt) || !nativeReviewSenderAllowed(p, route, cfg, m) {
			return j, nil, "", changed
		}
	}
	if imp := j.Implementations[g.Issue]; imp != nil && imp.Phase == "running" && !imp.ReviewInterrupted {
		return j, nil, "", changed
	}
	alert := j.Mentions[t.Alert]
	return j, m, key("release", configured, cfg, enrollment, route, g, t, m, alert, receipt, rt.RetiredAt,
		rt.Request, rt.Head, rt.Status.Assignment, job, j.Implementations[g.Issue], j.linkedPR(g)), nil
}

func (t sessionTicket) verifyLocal(ctx context.Context, dir string, p Policy, g SessionGrant, j Journal, m *Mention, st SessionStatus) error {
	if t.Review != nil {
		return t.verifyReview(ctx, dir, p)
	}
	s := service{p, "guest", "guest", "guest", guestClient(dir, p.Guest)}
	ctx = withSlackGate(withRetries(ctx, retryBook{}), &subscription{dir: dir})
	membership, err := s.slackMembership(ctx)
	if err != nil {
		return err
	}
	if membership != reconpolicy.Verified {
		return changed
	}
	if t.EventActor != "" {
		return t.verifyThread(ctx, s, m)
	}
	if g.Role == "author" && g.Scope == "team" && g.PR == 0 {
		n, err := s.discoverAuthor(ctx, g)
		if err != nil {
			return err
		}
		if n != t.AuthorPR || n != j.linkedPR(g) {
			return changed
		}
	}
	live := t
	event, err := g.evidence(ctx, s, m, dir, &live, &st)
	if err != nil {
		return err
	}
	if event != t.Event && !(t.Alert != "" && t.Thread != m.Thread && (t.Event == st.Event || t.Event == key("pending assignment", m.Request))) ||
		live.Discussion != t.Discussion || live.Feedback != t.Feedback || live.CheckoutHead != t.CheckoutHead {
		return changed
	}
	if t.Alert == "" {
		if m.Thread != t.Thread {
			return changed
		}
		return nil
	}
	a := j.Mentions[t.Alert]
	cfg, err := readMentionConfig(dir, p)
	if err != nil || a == nil || a.Digest == "" || a.Thread != t.Thread || a.Owner != g.id(p) || a.Phase != "event" ||
		!cfg.allowed(p, a.Actor) || !slackTime(a.Request).After(slackTime(cfg.Since)) {
		return changed
	}
	ok, err := s.eventPresent(ctx, a)
	if err == nil && !ok {
		return changed
	}
	return err
}

func (t sessionTicket) verifyThread(ctx context.Context, s service, m *Mention) error {
	var target slackWorkTarget
	found := false
	if err := s.readMessages(ctx, newSnapshot(), m.Thread, &messageScan{oldest: "0", observe: func(input message) {
		if m.matchesSlack(s.Policy, input) {
			ref, reason := slackAssociation(s.Policy, input)
			if reason == "" {
				target, found = ref, true
			}
		}
	}}); err != nil {
		return err
	}
	if !found || target.repo != "" && target.repo != s.Repo || t.ThreadPR > 0 && t.ThreadIssue > 0 {
		return changed
	}
	if target.number != 0 && (target.number != max(t.ThreadPR, t.ThreadIssue) || target.kind == "pull" && t.ThreadPR == 0 || target.kind == "issues" && t.ThreadIssue == 0) {
		return changed
	}
	if t.ThreadPR == 0 && t.ThreadIssue == 0 {
		return nil
	}
	if err := s.githubIdentity(ctx); err != nil {
		return err
	}
	if t.ThreadIssue > 0 {
		d, err := s.issueDiscussion(ctx, t.ThreadIssue)
		if err != nil {
			return err
		}
		if d.Digest == "" || d.Digest != t.Discussion {
			return changed
		}
		return nil
	}
	var row remotePR
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d", s.pulls(), t.ThreadPR), nil, &row); err != nil {
		return err
	}
	if row.Number != t.ThreadPR || row.State != "open" || row.User.Login != s.Reviewer || !sha.MatchString(row.Head.SHA) || row.Head.SHA != t.CheckoutHead {
		return changed
	}
	d, err := s.discussionSnapshot(ctx, t.ThreadPR, true, row.User.Login)
	if err != nil {
		return err
	}
	if d.Digest == "" || d.Digest != t.Discussion || t.Feedback > s.latestReview(row, d.Reviews) {
		return changed
	}
	return nil
}

func (t sessionTicket) localReady(dir string, p Policy, g SessionGrant, evidence string, began time.Time) error {
	if time.Since(began) >= launchWindow {
		return changed
	}
	current, err := ticketGrant(dir, p, t)
	if err != nil || current == nil || *current != g {
		return changed
	}
	_, _, live, err := t.localEvidence(dir, p, g)
	if err != nil || live != evidence {
		return changed
	}
	var saved sessionTicket
	path := filepath.Join(dir, "session-ticket.json")
	if err := readPrivate(path, &saved); err != nil || key(saved) != key(t) {
		return changed
	}
	return nil
}

// A durable terminal status linked to the exact runtime ID can close the gap
// between saving a finished turn and updating its delivery receipt.
func (t sessionTicket) recoverLocal(dir string, a localAttempt) bool {
	if a.State != localRunning || !sessionUUID.MatchString(a.Native) {
		return false
	}
	var st SessionStatus
	if readPrivate(filepath.Join(dir, "sessions", t.Assignment+".json"), &st) != nil || st.Assignment != t.Assignment ||
		st.Delivery != t.Delivery || st.Session != a.Native || st.Boot != a.Boot || st.Started.IsZero() || st.Updated.Before(st.Started) {
		return false
	}
	if st.State != "complete" && st.State != "waiting" && st.State != "blocked" && !st.exitedThread() {
		return false
	}
	a.State = localFinished
	return t.writeAttempt(dir, a) == nil
}
