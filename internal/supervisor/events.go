package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Conversation-only senders cannot start coding agents. Event enrollment
// adds transport for the existing roster, without interpreting message prose.
func (c *reviewEnrollment) accepts(p Policy, actor, ts string) bool {
	if c == nil || p.secondary || !stamp.MatchString(ts) || c.EventsSince == "" || actor == "" || actor == p.Bot || !enrolled(ts, p.Since) || ts != c.RecoverEvent && !slackTime(ts).After(slackTime(c.EventsSince)) {
		return false
	}
	return actor == c.Operator.Bot || (mentionConfig{}).allowed(p, actor)
}
func (c *reviewEnrollment) eventGrant(p Policy, thread string) SessionGrant {
	return SessionGrant{Member: p.Handle, Repo: p.Repo, Role: "engineer", Scope: "team", Request: thread, TeamDir: c.TeamDir, Workdir: filepath.Join(c.Root, "threads", key(p.Workspace, p.Channel, p.Bot, thread))}
}
func (c *reviewEnrollment) recoverEvent(p Policy, m *Mention) bool {
	return c != nil && m.Request == c.RecoverEvent && m.Phase == "complete" && m.Operator == "" && m.Digest != "" && c.accepts(p, m.Actor, m.Request)
}
func eventGrant(dir string, p Policy, t sessionTicket) (*SessionGrant, error) {
	c, err := reviewConfig(dir, p)
	if err != nil || slackTime(t.Thread).IsZero() || slackTime(t.Event).Before(slackTime(t.Thread)) || !c.accepts(p, t.EventActor, t.Event) || t.Review != nil || t.AuthorPR != 0 || t.Resume != 0 {
		return nil, badHandoff
	}
	cfg, err := readMentionConfig(dir, p)
	if err != nil {
		return nil, err
	}
	if !cfg.allowed(p, t.EventActor) || !slackTime(t.Event).After(slackTime(cfg.Since)) {
		return nil, badHandoff
	}
	anchor := t.Thread
	if t.Anchor != "" {
		if !stamp.MatchString(t.Anchor) {
			return nil, badHandoff
		}
		anchor = t.Anchor
	}
	g := c.eventGrant(p, anchor)
	return &g, nil
}

// The first message creates a private workspace. Resumes never reset it.
func (g SessionGrant) eventBoot(ctx context.Context, p Policy) (string, error) {
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(check, "sbx", "exec", "--no-progress", p.Guest, "--", "sh", "-ec", `
umask 077
test -f "$2/NORMS.md" && test -f "$2/LOOPS.md" || exit 1
mkdir -p "$1"
cd "$1"
test "$(pwd -P)" = "$1"
if ! test -e .git; then git init -q .; fi
if ! git remote get-url origin >/dev/null 2>&1; then git remote add origin "$3"; fi
test "$(git remote get-url origin)" = "$3"
cat /proc/sys/kernel/random/boot_id`, "sh", g.Workdir, g.TeamDir, "https://github.com/"+g.Repo+".git").Output()
	boot := strings.TrimSpace(string(out))
	if err != nil || !sessionUUID.MatchString(boot) {
		return "", offline
	}
	return boot, nil
}

func (st SessionStatus) exitedThread() bool {
	return st.State == "interrupted" && st.UnparsedExit && st.Session != ""
}

// Keep each receipt queued until the child has durably saved its event.
// An older delayed reply is distinct even when a newer timestamp ran first.
func (e *engine) dispatchEvents(ctx context.Context, s service, dir string) error {
	c := e.native
	if c == nil || c.EventsSince == "" {
		return nil
	}
	var pending []*Mention
	for _, m := range e.Mentions {
		if m != nil && m.Phase == "event" && m.Owner == "" {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 && len(e.ThreadSessions) == 0 {
		return nil
	}
	// Any launch ends the thread walk, leaving other subscriptions unread.
	ctx = trackDispatch(ctx, func(pass *githubPass) {
		for _, st := range e.ThreadSessions {
			pass.hold(s.Repo, st.PR, st.Issue)
		}
	})
	lock, err := sessionLock(dir)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return pendingTarget(ctx)
	}
	if err != nil {
		return invalid
	}
	defer lock.Close()
	e.refreshReviews(dir)
	sort.Slice(pending, func(i, j int) bool { return slackTime(pending[i].Request).Before(slackTime(pending[j].Request)) })
	var problems error
	for _, m := range pending {
		ticket := sessionTicket{Event: m.Request, EventActor: m.Actor, Thread: m.Thread, Anchor: m.anchor(), SourceDigest: m.Digest, SourceRevision: m.SourceRevision}
		g, err := eventGrant(dir, s.Policy, ticket)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if g.paused(dir) {
			return errors.Join(problems, pendingTarget(ctx))
		}
		st, err := readSession(dir, s.Policy, *g)
		if err != nil {
			return err
		}
		if st.State == "waiting" || st.State == "complete" || st.State == "blocked" || st.exitedThread() {
			// Commit the last delivery before replacing its timestamp, even if an
			// earlier event was discovered out of order after a disconnected interval.
			if prior := e.Mentions[st.Event]; prior != nil && prior.anchor() == m.anchor() && prior.Phase == "event" {
				prior.Phase = "dispatched"
				if err = e.save(); err != nil {
					return err
				}
			}
			if st.Event == m.Request || m.Phase != "event" {
				continue
			}
		}
		if st.State == "launch-failed" || st.State != "" && st.Session == "" {
			problems = errors.Join(problems, interrupted)
			continue
		}
		if st.State == "running" || st.State == "interrupted" && !st.exitedThread() {
			if st.Event != m.Request {
				problems = errors.Join(problems, interrupted)
				continue
			}
			boot, err := g.boot(ctx, s.Policy)
			if err != nil || !sessionDue(st, *g, m.Request, boot) {
				problems = errors.Join(problems, interrupted)
				continue
			}
		}
		if !c.accepts(s.Policy, m.Actor, m.Request) || m.Digest == "" || m.Execution != key("mention", s.Workspace, s.Channel, s.Bot, m.Request) {
			return invalid
		}
		matched, err := s.eventPresent(ctx, m)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if !matched {
			m.Phase = "retired"
			if err = e.save(); err != nil {
				return err
			}
			continue
		}
		if err = s.slackIdentity(ctx); err != nil {
			return err
		}
		ticket.Assignment = st.Assignment
		if e.ThreadSessions == nil {
			e.ThreadSessions = map[string]SessionStatus{}
		}
		e.ThreadSessions[m.anchor()] = st
		if err = e.save(); err != nil {
			return err
		}
		return errors.Join(problems, e.deliverTicket(ctx, dir, lock, ticket))
	}
	return errors.Join(problems, e.threadFeedback(ctx, s, dir, lock))
}

func (s service) eventPresent(ctx context.Context, m *Mention) (bool, error) {
	matched := false
	err := s.readMessages(ctx, newSnapshot(), m.Thread, &messageScan{oldest: "0", observe: func(msg message) {
		if m.Digest != "" && m.matchesSlack(s.Policy, msg) {
			matched = true
		}
	}})
	return matched, err
}

// Watch a verified issue or pull request without interpreting its discussion.
func (e *engine) threadFeedback(ctx context.Context, s service, dir string, lock *os.File) error {
	for thread, st := range e.ThreadSessions {
		if target, ok := ctx.Value(targetThreadKey{}).(string); ok && target != thread {
			continue
		}
		// Only a distinct verified Slack event can resume an unparsed exit.
		if st.exitedThread() {
			continue
		}
		recovering := st.State == "interrupted" || st.State == "running"
		if st.State != "waiting" && !recovering || st.PR <= 0 && st.Issue <= 0 {
			continue
		}
		if e.session != nil && (st.PR > 0 && e.linkedPR(*e.session) == st.PR || st.Issue > 0 && e.session.Issue == st.Issue) {
			continue
		}
		m := e.Mentions[st.Event]
		if st.Session == "" || st.Started.IsZero() || m == nil || m.anchor() != thread || m.Phase != "dispatched" {
			if targeted(ctx) {
				return interrupted
			}
			if pass, ok := ctx.Value(passKey{}).(*githubPass); ok {
				pass.hold(s.Repo, st.PR, st.Issue)
			}
			continue
		}
		t := sessionTicket{Event: st.Event, Thread: m.Thread, Anchor: thread, EventActor: m.Actor, Assignment: st.Assignment, SourceDigest: m.Digest, SourceRevision: m.SourceRevision, ThreadPR: st.PR, ThreadIssue: st.Issue}
		g, err := eventGrant(dir, s.Policy, t)
		if err != nil || g.paused(dir) || g.id(s.Policy) != st.Assignment {
			if targeted(ctx) {
				return changed
			}
			if pass, ok := ctx.Value(passKey{}).(*githubPass); ok {
				pass.hold(s.Repo, st.PR, st.Issue)
			}
			continue
		}
		if recovering {
			boot, err := g.boot(ctx, s.Policy)
			if err != nil || !sessionDue(st, *g, st.Event, boot) {
				return interrupted
			}
		}
		if err = s.identity(ctx); err != nil {
			return err
		}
		var d discussion
		if st.Issue > 0 {
			d, err = s.issueDiscussion(ctx, st.Issue)
		} else {
			path := s.pulls() + "/" + strconv.Itoa(st.PR)
			var pr remotePR
			if err = s.api(ctx, s.github, path, nil, &pr); err != nil {
				return err
			}
			if pr.Number != st.PR || pr.State != "open" || pr.User.Login != s.Reviewer || !sha.MatchString(pr.Head.SHA) {
				continue
			}
			t.CheckoutHead = pr.Head.SHA
			d, err = s.discussionSnapshot(ctx, st.PR, true, pr.User.Login)
		}
		if err != nil {
			return err
		}
		if d.Digest == "" {
			continue
		}
		if err = observeDiscussion(dir, &st, &t, d); err != nil {
			return err
		}
		if recovering {
			t.Feedback = st.Feedback
		}
		if !recovering && !t.discussionChanged(st) {
			continue
		}
		present, err := s.eventPresent(ctx, m)
		if err != nil {
			return err
		}
		if !present {
			continue
		}
		return e.deliverTicket(ctx, dir, lock, t)
	}
	return nil
}
