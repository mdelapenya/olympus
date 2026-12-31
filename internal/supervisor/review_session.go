package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"

	"golang.org/x/sys/unix"
)

// An additional repository requires both a reviewer policy and an explicit
// native enrollment timestamp. Each repository has its own receipt namespace.
type reviewEnrollment struct {
	Operator                           Candidate
	RecoverMention, RecoverReview      string
	EventsSince, RecoverEvent          string
	Member, Repo, Root, TeamDir, Since string
	Repositories                       map[string]string
	Replace                            map[int]string
	dir                                string
}
type ReviewSession struct {
	PresentAfterRetirement bool      `json:",omitempty"`
	RetiredAt              time.Time `json:",omitzero"`
	Previous               string    `json:",omitempty"`
	Request, Head          string
	Status                 SessionStatus
}

func reviewConfig(dir string, p Policy) (*reviewEnrollment, error) {
	var c reviewEnrollment
	err := readPrivate(filepath.Join(dir, "review-sessions.json"), &c)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || c.Member != p.Handle || c.Repo != p.Repo || !p.GuestAPI || p.Role != "engineer" || p.PlansOnly || p.Lifecycle.Enabled || !enrolled(c.Since, p.Since) {
		return nil, badHandoff
	}
	for _, path := range []string{c.Root, c.TeamDir} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || strings.ContainsAny(path, "\r\n\x00") {
			return nil, badHandoff
		}
	}
	if c.Operator != (Candidate{}) && (!name.MatchString(c.Operator.Bot) || !login.MatchString(c.Operator.Login) || c.Operator.Bot == p.Bot || c.Operator.Login == p.Reviewer) {
		return nil, badHandoff
	}
	if c.RecoverMention != "" && (c.Operator.Bot == "" || !stamp.MatchString(c.RecoverMention) || !slackTime(c.RecoverMention).After(slackTime(c.Since))) {
		return nil, badHandoff
	}
	if c.RecoverReview != "" && (!stamp.MatchString(c.RecoverReview) || !slackTime(c.RecoverReview).After(slackTime(c.Since)) || c.EventsSince == "") {
		return nil, badHandoff
	}
	if c.EventsSince != "" && !enrolled(c.EventsSince, p.Since) || c.RecoverEvent != "" && (c.EventsSince == "" || !enrolled(c.RecoverEvent, p.Since)) {
		return nil, badHandoff
	}
	c.dir = dir
	return &c, nil
}
func (c *reviewEnrollment) secondary(p Policy) *reviewEnrollment {
	if c == nil || !p.secondary || !enrolled(c.Repositories[p.Repo], p.Since) {
		return nil
	}
	return &reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: filepath.Join(c.Root, p.Repo), TeamDir: c.TeamDir, Since: c.Repositories[p.Repo], dir: c.dir}
}
func (c *reviewEnrollment) grant(p Policy, n int, head, actor, ts string) SessionGrant {
	return SessionGrant{Repo: p.Repo, Member: p.Handle, Role: "reviewer", Phase: "implementation", Scope: "team", PR: n, Head: head, Sender: actor, Request: ts, TeamDir: c.TeamDir, Workdir: filepath.Join(c.Root, fmt.Sprintf("pr-%d-%s", n, head))}
}
func (j *Journal) nativeRequest(r Receipt) *Mention {
	if j.native == nil || r.PR <= 0 || !stamp.MatchString(r.Thread) {
		return nil
	}
	ts, ok := strings.CutPrefix(r.ID, j.Policy.Workspace+"/"+j.Policy.Channel+"/")
	m := j.Mentions[ts]
	if !ok || m == nil || m.Execution != key("mention", j.Policy.Workspace, j.Policy.Channel, j.Policy.Bot, ts) || m.Request != ts || m.Thread != r.Thread || m.Actor != r.Actor || m.Verdict != "REVIEW" || m.Phase != "complete" || m.Digest == "" || !slackTime(ts).After(slackTime(j.native.Since)) {
		return nil
	}
	if m.Operator != "" && (j.native.Operator != Candidate{Login: m.Operator, Bot: m.Actor}) {
		return nil
	}
	if !slackTime(ts).After(j.ReviewSessions[r.PR].RetiredAt) {
		return nil
	}
	if prior := j.Jobs[r.PR]; prior != nil && (prior.Revoked || prior.Phase == "retired") && !prior.freshRequest(r) && (prior.Revoked || j.ReviewSessions[r.PR].Request != r.ID) {
		return nil
	}
	return m
}
func (j *Journal) nativePR(n int) bool {
	if _, ok := j.ReviewSessions[n]; ok {
		return true
	}
	for _, r := range j.Receipts {
		if r.PR == n && j.nativeRequest(r) != nil {
			return true
		}
	}
	return false
}

// A supplied SHA fences initial delivery. After a native session accepted
// this exact receipt the assignment follows the PR, still checked on every head.
func (v ReviewSession) accepted(r Receipt) bool {
	return v.Request == r.ID && sha.MatchString(v.Head) && (sessionUUID.MatchString(v.Status.Session) && v.Status.Turns > 0 || sessionUUID.MatchString(v.Previous))
}

var reviewerRemoved = errors.New("review assignment removed")

// Re-read both sources, including the original Slack digest, before release.
func (s service) reviewEvidence(ctx context.Context, r Receipt, m *Mention, c *reviewEnrollment, prior ReviewSession) (Pull, error) {
	var pr remotePR
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d", s.pulls(), r.PR), nil, &pr); err != nil {
		return Pull{}, err
	}
	p, err := s.convert(pr)
	if err != nil || p.Number != r.PR || pr.ChangedFiles == nil {
		return Pull{}, unavailable
	}
	if !p.Open || !p.Assigned || s.senderFor(p.Author) == "" {
		return p, reviewerRemoved
	}
	operator := m.Operator != ""
	if operator && (c == nil || c.Operator != (Candidate{Login: m.Operator, Bot: r.Actor}) || !operatorHeader(pr.Body, m.Operator)) {
		return Pull{}, nil
	}
	if p.Empty || !operator && s.senderFor(p.Author) != r.Actor {
		return Pull{}, nil
	}
	matched := false
	snap := newSnapshot()
	snap.Pulls[p.Number] = p
	err = s.readMessages(ctx, snap, r.Thread, &messageScan{oldest: "0", observe: func(msg message) {
		if m.matchesSlack(s.Policy, msg) {
			matched = !operator || c.operatorPing(s.Policy, msg) == r.PR
		}
	}})
	if err != nil {
		return Pull{}, err
	}
	live := snap.Requests[r.ID]
	if !matched || !operator && (live.PR != r.PR || live.Head != p.Head && !prior.accepted(r) || live.Actor != m.Actor) {
		return Pull{}, nil
	}
	return p, nil
}

// Only the primary repository routes Slack alerts by PR number.
func (j *Journal) retireReviewAlerts(n int) bool {
	cutoff := j.ReviewSessions[n].RetiredAt
	if j.Policy.secondary || cutoff.IsZero() {
		return false
	}
	owner := reviewOwner(n)
	dirty := false
	for _, m := range j.Mentions {
		if m != nil && m.Owner == owner && m.Phase == "event" && !slackTime(m.Request).After(cutoff) {
			m.Phase = "retired"
			dirty = true
		}
	}
	return dirty
}

// Keep a durable cutoff even after a new session starts. History recovery
// can rediscover requests from before removal or closure.
func (e *engine) retireNative(snap Snapshot) error {
	if e.native == nil {
		return nil
	}
	for n := range snap.Pulls {
		snap.details[n] = true
	}
	return e.reconcilePulls(snap)
}

func (e *engine) nativeReviews(ctx context.Context, s service, snap Snapshot) error {
	c := e.native
	if c == nil {
		return nil
	}
	if err := e.reconcilePulls(snap); err != nil {
		return err
	}
	e.refreshReviews(c.dir)
	var ids []string
	candidates := map[int]int{}
	for id, r := range e.Receipts {
		if req := e.nativeRequest(r); req != nil && snap.blocked[r.PR] == nil {
			p := snap.Pulls[r.PR]
			if !p.Open || !p.Assigned || s.senderFor(p.Author) == "" || req.Operator == "" && s.senderFor(p.Author) != r.Actor {
				continue
			}
			if v, ok := e.ReviewSessions[r.PR]; ok && v.Status.State == "blocked" && snap.Pulls[r.PR].Head == v.Head {
				continue
			}
			ids = append(ids, id)
			candidates[r.PR]++
		}
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Slice(ids, func(i, j int) bool {
		left, right := e.Receipts[ids[i]], e.Receipts[ids[j]]
		if a, b := e.ReviewSessions[left.PR].Request == left.ID, e.ReviewSessions[right.PR].Request == right.ID; a != b {
			return a
		}
		return slackTime(e.nativeRequest(e.Receipts[ids[i]]).Request).After(slackTime(e.nativeRequest(e.Receipts[ids[j]]).Request))
	})
	return e.dispatchCandidates(ctx, s, snap, ids, candidates)
}

func (e *engine) dispatchCandidates(ctx context.Context, s service, snap Snapshot, ids []string, candidates map[int]int) error {
	primary := e.Policy
	if e.primaryReviewPolicy != nil {
		primary = *e.primaryReviewPolicy
	}
	cfg, err := readMentionConfig(e.native.dir, primary)
	if err != nil {
		return err
	}
	var problems error
	seen := map[int]bool{}
	for _, id := range ids {
		r := e.Receipts[id]
		m := e.nativeRequest(r)
		// A previous dispatch can refresh a detached revocation under session.lock.
		if m == nil || seen[r.PR] || !nativeReviewSenderAllowed(primary, s.Policy, cfg, m) || !slackTime(m.Request).After(slackTime(cfg.Since)) || e.session != nil && e.session.PR == r.PR {
			continue
		}
		err := e.dispatchReview(ctx, s, r, m, snap.Pulls[r.PR], candidates[r.PR] > 1)
		if err != nil {
			if pass, ok := ctx.Value(passKey{}).(*githubPass); ok {
				pass.hold(s.Repo, r.PR, 0)
			}
		}
		if errors.Is(err, noReviewEvidence) {
			continue
		}
		// A transient failure is not proof of withdrawal. Only try another
		// receipt after the active request failed a complete evidence check.
		seen[r.PR] = true
		if err != nil {
			if errors.Is(err, invalid) {
				return err
			}
			problems = errors.Join(problems, fmt.Errorf("PR #%d: %w", r.PR, err))
		}
	}
	return problems
}
func (j *Journal) refreshReviews(dir string) {
	for thread, st := range j.ThreadSessions {
		var live SessionStatus
		if name.MatchString(st.Assignment) && readPrivate(filepath.Join(dir, "sessions", st.Assignment+".json"), &live) == nil && live.Assignment == st.Assignment {
			j.ThreadSessions[thread] = live
		}
	}
	for _, st := range j.Repositories {
		if st != nil {
			child := Journal{ReviewSessions: st.ReviewSessions}
			child.refreshReviews(dir)
		}
	}
	for n, v := range j.ReviewSessions {
		var st SessionStatus
		id := v.Status.Assignment
		if name.MatchString(id) && readPrivate(filepath.Join(dir, "sessions", id+".json"), &st) == nil && st.Assignment == id {
			if !st.RevokedAt.IsZero() {
				j.ReviewSessions[n] = ReviewSession{RetiredAt: st.RevokedAt}
				j.retireReviewAlerts(n)
				continue
			}
			v.Status = st
			j.ReviewSessions[n] = v
		}
	}
}

var noReviewEvidence = errors.New("review evidence withdrawn")

func (e *engine) dispatchReview(ctx context.Context, s service, r Receipt, m *Mention, observed Pull, alternatives bool) error {
	ctx = trackDispatch(ctx, func(pass *githubPass) { pass.hold(s.Repo, r.PR, 0) })
	c := e.native
	lock, err := sessionLock(c.dir)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return pendingTarget(ctx)
	}
	if err != nil {
		return invalid
	}
	defer lock.Close()
	e.refreshReviews(c.dir)
	if e.nativeRequest(r) == nil {
		return noReviewEvidence
	}
	prior := e.ReviewSessions[r.PR]
	// Also discard stale alerts recovered from history after retirement.
	if e.retireReviewAlerts(r.PR) {
		if err := e.save(); err != nil {
			return err
		}
	}
	var notice sessionTicket
	if err = e.alert(ctx, s, reviewOwner(r.PR), prior.Status, &notice); err != nil {
		return err
	}
	if prior.Head != "" && prior.Head == observed.Head && prior.Request == r.ID && (prior.Status.State == "waiting" || prior.Status.State == "complete") {
		// Check the cheaper GitHub snapshot before reading the Slack thread again.
		if prior.Status.Session == "" {
			return pendingTarget(ctx)
		}
		d, err := s.discussionSnapshot(ctx, r.PR, true, observed.Author)
		if err != nil {
			return err
		}
		var probe sessionTicket
		if err = observeDiscussion(c.dir, &prior.Status, &probe, d); err != nil {
			return err
		}
		if !alternatives && !probe.discussionChanged(prior.Status) && !notice.newAlert(prior.Status) {
			return nil
		}
	}
	p, err := s.reviewEvidence(ctx, r, m, c, e.ReviewSessions[r.PR])
	if errors.Is(err, reviewerRemoved) {
		snap := newSnapshot()
		snap.Pulls[p.Number] = p
		snap.details[p.Number] = true
		return e.retireNative(snap)
	}
	if err != nil {
		return err
	}
	if p.Number == 0 {
		return noReviewEvidence
	}
	g := c.grant(s.Policy, p.Number, p.Head, m.Actor, m.Request)
	if g.paused(c.dir) {
		return pendingTarget(ctx)
	}

	st, err := readSession(c.dir, s.Policy, g)
	if err != nil {
		return err
	}
	if e.ReviewSessions == nil {
		e.ReviewSessions = map[int]ReviewSession{}
	}
	record := ReviewSession{RetiredAt: prior.RetiredAt, Request: r.ID, Head: p.Head, Status: st}
	if prior.accepted(r) && st.Session == "" {
		record.Previous = prior.Previous
		if prior.Status.State == "waiting" || prior.Status.State == "complete" {
			record.Previous = prior.Status.Session
		}
	}
	e.ReviewSessions[p.Number] = record
	ticket := sessionTicket{Assignment: st.Assignment, Event: p.Head, Thread: m.Thread, SourceDigest: m.Digest, SourceRevision: m.SourceRevision, Review: &g, Author: p.Author, Operator: m.Operator, Previous: record.Previous}
	if notice.Alert != "" {
		ticket.Alert = notice.Alert
		ticket.Thread = notice.Thread
	}
	if st.State != "" && st.Session == "" {
		return pendingTarget(ctx)
	}
	if st.State == "running" || st.State == "interrupted" {
		boot, err := g.boot(ctx, s.Policy)
		if err != nil {
			return err
		}
		if !sessionDue(st, g, p.Head, boot) {
			return interrupted
		}
	} else {
		if st.State == "complete" && st.Turns == 0 {
			return nil
		}
		d, err := s.discussionSnapshot(ctx, p.Number, true, p.Author)
		if err != nil {
			return err
		}
		if err = observeDiscussion(c.dir, &st, &ticket, d); err != nil {
			return err
		}
		if !ticket.due(st, g, "") {
			return nil
		}
	}
	if j := e.Jobs[p.Number]; j != nil && j.Phase != "complete" && j.Phase != "retired" {
		if targeted(ctx) {
			return interrupted
		}
		if err = e.transferReview(ctx, s.Policy, r, j); err != nil {
			return err
		}
		j.Phase = "retired"
		j.RetiredAt = e.now().UTC()
	}
	if err = e.save(); err != nil {
		return err
	}
	return e.deliverTicket(ctx, c.dir, lock, ticket)
}
func (c *reviewEnrollment) canReplace(j *Job, r Receipt) bool {
	return interruptedReview(j, r) && j.Execution == c.Replace[r.PR]
}
func interruptedReview(j *Job, r Receipt) bool {
	return !j.Revoked && j.Phase == "running" && j.ReviewInterrupted && j.Execution != "" && j.Request == r.ID && j.Verdict == "" && j.ReplyID == 0
}

func ticketGrant(dir string, p Policy, t sessionTicket) (*SessionGrant, error) {
	if t.EventActor != "" {
		return eventGrant(dir, p, t)
	}
	if t.Review == nil {
		return sessionConfig(dir, p)
	}
	c, err := reviewConfig(dir, p)
	g := t.Review
	if err == nil && c != nil && g.Repo != p.Repo {
		routes, routeErr := reviewPolicies(dir, p)
		if routeErr != nil {
			return nil, routeErr
		}
		p = routes[g.Repo]
		c = c.secondary(p)
		if c == nil || p.senderFor(t.Author) != g.Sender || g.Sender == "" {
			return nil, badHandoff
		}
	}
	if t.Operator == "" && t.Author != "" && p.senderFor(t.Author) != g.Sender {
		return nil, badHandoff
	}
	if err != nil || c == nil || g.PR <= 0 || t.Event != g.Head || !sha.MatchString(g.Head) || !slackTime(g.Request).After(slackTime(c.Since)) || *g != c.grant(p, g.PR, g.Head, g.Sender, g.Request) {
		return nil, badHandoff
	}
	if t.Operator != "" && (c.Operator != (Candidate{Login: t.Operator, Bot: g.Sender}) || p.senderFor(t.Author) == "") {
		return nil, badHandoff
	}
	return g, nil
}

// The detached worker holds session.lock, but checkout preparation can
// outlive the Slack request or GitHub assignment. Recheck both before exec.
func (t sessionTicket) verifyReview(ctx context.Context, dir string, p Policy) error {
	g := t.Review
	var journal Journal
	if readPrivate(filepath.Join(dir, "journal.json"), &journal) != nil || t.SourceDigest == "" {
		return changed
	}
	c, err := reviewConfig(dir, p)
	if err != nil || c == nil {
		return changed
	}
	primary := p
	repo := ""
	if g.Repo != p.Repo {
		routes, err := reviewPolicies(dir, p)
		route, ok := routes[g.Repo]
		state := journal.Repositories[g.Repo]
		if err != nil || !ok || state == nil || state.Grant != key(route) {
			return changed
		}
		p, repo = route, g.Repo
		c = c.secondary(p)
		journal.Receipts, journal.ReviewSessions, journal.Jobs = state.Receipts, state.ReviewSessions, state.Jobs
	}
	journal.Policy, journal.native = p, c
	id := p.Workspace + "/" + p.Channel + "/" + g.Request
	r := journal.Receipts[id]
	m := journal.nativeRequest(r)
	prior := journal.ReviewSessions[g.PR]
	if m == nil || m.Digest != t.SourceDigest || m.Operator != t.Operator || r.ID != id || r.PR != g.PR || r.Actor != g.Sender || prior.Request != id || prior.Head != g.Head || prior.Status.Assignment != t.Assignment {
		return changed
	}
	cfg, err := readMentionConfig(dir, primary)
	if err != nil {
		return err
	}
	if !nativeReviewSenderAllowed(primary, p, cfg, m) || !slackTime(m.Request).After(slackTime(cfg.Since)) {
		return changed
	}
	svc := service{p, "guest", "guest", "guest", repositoryClient(dir, p.Guest, repo)}
	ctx = withSlackGate(withRetries(ctx, retryBook{}), &subscription{dir: dir})
	if err = svc.githubIdentity(ctx); err != nil {
		return err
	}
	membership, err := svc.slackMembership(ctx)
	if err != nil {
		return err
	}
	if membership != reconpolicy.Verified {
		return changed
	}
	if t.Alert != "" {
		a := journal.Mentions[t.Alert]
		if p.secondary || a == nil || a.Request != t.Alert || !slackTime(a.Request).After(prior.RetiredAt) || a.Owner != reviewOwner(g.PR) || a.Phase != "event" || a.Thread != t.Thread || !cfg.allowed(p, a.Actor) || !c.accepts(p, a.Actor, a.Request) || !slackTime(a.Request).After(slackTime(cfg.Since)) {
			return changed
		}
		ok, err := svc.eventPresent(ctx, a)
		if err != nil {
			return err
		}
		if !ok {
			return changed
		}
	} else if t.Thread != m.Thread {
		return changed
	}
	live, err := svc.reviewEvidence(ctx, r, m, c, prior)
	if err != nil {
		return err
	}
	if live.Number != g.PR || live.Head != g.Head || live.Author != t.Author {
		return changed
	}
	return nil
}

// Build a fresh directory per revision. Only fixed GitHub refs and verified
// identifiers cross the guest boundary. Never reset a reviewer's edits.
func (g SessionGrant) prepareReview(ctx context.Context, p Policy) error {
	if err := p.ready(ctx); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(check, "sbx", "exec", "--no-progress", p.Guest, "--", "sh", "-ec", `
umask 077
export GIT_TERMINAL_PROMPT=0
if ! test -e "$1"; then
 mkdir -p "$(dirname "$1")"
 tmp=$(mktemp -d "$1.tmp.XXXXXXXX")
 trap 'rm -rf -- "$tmp"' EXIT
 git init -q "$tmp"
 git -C "$tmp" remote add origin "$2"
 git -C "$tmp" fetch --quiet --no-tags origin "+refs/heads/main:refs/remotes/origin/main" "+refs/pull/$3/head:refs/remotes/origin/review"
 test "$(git -C "$tmp" rev-parse refs/remotes/origin/review)" = "$4"
 git -C "$tmp" checkout -q --detach "$4"
 mv -T "$tmp" "$1"
 trap - EXIT
fi
test "$(git -C "$1" remote get-url origin)" = "$2"
test "$(git -C "$1" rev-parse HEAD)" = "$4"
test -z "$(git -C "$1" status --porcelain)"
`, "sh", g.Workdir, "https://github.com/"+g.Repo+".git", fmt.Sprint(g.PR), g.Head)
	if cmd.Run() != nil {
		return offline
	}
	return nil
}

// A previously dispatched generic thread is eligible only by explicit
// timestamp. Do not scan or replay old mentions on an upgrade.
func (c *reviewEnrollment) recoverReview(p Policy, m *Mention) bool {
	return c != nil && c.RecoverReview != "" && c.RecoverReview == m.Request && m.Phase == "dispatched" && m.Owner == "" && m.Operator == "" && m.Digest != "" && c.accepts(p, m.Actor, m.Request)
}

// adoptReview binds a completed first review to its original receipt.
// The ordinary native path still checks the live author, header, Slack digest
// and current head before each launch. Never repeat the original review.
func (e *engine) adoptReview(ctx context.Context, s service, m *Mention, r Receipt) error {
	c := e.native
	if r.PR <= 0 {
		return fmt.Errorf("%w: legacy review target missing or ambiguous", badHandoff)
	}
	if !c.recoverReview(s.Policy, m) || !sha.MatchString(r.Head) || r.Actor != m.Actor || r.Thread != m.Thread || r.ID != s.Workspace+"/"+s.Channel+"/"+m.Request || e.nativePR(r.PR) || !e.ReviewSessions[r.PR].RetiredAt.IsZero() {
		return badHandoff
	}
	if old := e.Jobs[r.PR]; old != nil && (old.Revoked || old.Phase == "retired" || old.Phase == "starting" || old.Phase == "running" || old.Phase == "publishing") {
		return fmt.Errorf("%w: legacy review fenced by bounded work", badHandoff)
	}
	lock, err := sessionLock(c.dir)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	g := c.eventGrant(s.Policy, m.anchor())
	st, err := readSession(c.dir, s.Policy, g)
	if err != nil {
		return err
	}
	if st.Event != m.Request || st.Session == "" || st.State != "waiting" && st.State != "complete" || st.Turns != 1 ||
		st.PR != 0 || st.Issue != 0 || st.Started.IsZero() || st.Updated.Before(st.Started) || g.paused(c.dir) {
		return badHandoff
	}
	rows, err := pages[feedback](ctx, s, fmt.Sprintf("%s/%d/reviews", s.pulls(), r.PR))
	if err != nil {
		return err
	}
	verified := false
	for _, row := range rows {
		if row.User.Login != s.Reviewer || row.ID <= 0 || row.State == "PENDING" {
			continue
		}
		if row.Commit == r.Head && (row.State == "CHANGES_REQUESTED" || row.State == "APPROVED" || row.State == "COMMENTED") &&
			!row.Submitted.Before(st.Started.Truncate(time.Second)) && !row.Submitted.After(st.Updated) {
			verified = true
		}
	}
	if !verified {
		return fmt.Errorf("%w: exact old-head review unverified", badHandoff)
	}
	prior := ReviewSession{Request: r.ID, Head: r.Head, Previous: st.Session}
	p, err := s.reviewEvidence(ctx, r, m, c, prior)
	if err != nil {
		return err
	}
	if p.Number != r.PR || p.Head == r.Head {
		return badHandoff
	}
	for _, row := range rows {
		if row.User.Login == s.Reviewer && row.Commit == p.Head && row.State != "PENDING" {
			return badHandoff
		}
	}
	if e.Receipts == nil {
		e.Receipts = map[string]Receipt{}
	}
	if e.ReviewSessions == nil {
		e.ReviewSessions = map[int]ReviewSession{}
	}
	e.Receipts[r.ID] = r
	e.ReviewSessions[r.PR] = prior
	delete(e.ThreadSessions, m.anchor())
	m.Phase, m.Verdict, m.Subject = "complete", "REVIEW", r.PR
	return e.save()
}
