package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mdelapenya/olympus/internal/privatejson"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// PlanReview persists references only. The guest keeps the private answer.
type PlanReview struct {
	peer  Candidate
	turns []planTurn
	Job
	Issue                            int
	Grant, Comment, Digest, Response string
}

type handoff struct {
	Grant string
	State DispatchState
}

var badHandoff = errors.New("check private plan handoff and reviewer identity")

func (e *engine) reviewCycle(ctx context.Context, svc service) error {
	if e.paused() {
		return nil
	}
	var err error
	if e.Policy.PlanInbox != "" {
		err = e.plans(ctx, svc)
		e.LastScan = e.now().UTC()
		if errors.Is(err, invalid) || e.Policy.PlansOnly {
			return err
		}
	}
	return errors.Join(err, e.cycle(ctx))
}

func (e *engine) plans(ctx context.Context, svc service) error {
	p := e.Policy
	info, err := os.Lstat(p.PlanInbox)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return badHandoff
	}
	dirs, err := os.ReadDir(p.PlanInbox)
	if err != nil {
		return badHandoff
	}
	if e.Plans == nil {
		e.Plans = map[string]*PlanReview{}
	}
	var first error
	for _, entry := range dirs {
		if !entry.IsDir() || e.paused() || ctx.Err() != nil {
			continue
		}
		dir := filepath.Join(p.PlanInbox, entry.Name())
		var h handoff
		raw, err := os.ReadFile(filepath.Join(dir, "dispatch.json"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || json.Unmarshal(raw, &h) != nil {
			first = badHandoff
			continue
		}
		st := h.State
		if st.Phase != "requested" {
			continue
		}
		var a Assignment
		raw, err = os.ReadFile(filepath.Join(dir, "assignment.json"))
		if err != nil || json.Unmarshal(raw, &a) != nil {
			first = badHandoff
			continue
		}
		if st.Reviewer != p.Handle && a.Handle != p.Handle {
			continue
		}
		if e.session != nil && e.session.Issue == a.Issue && e.session.Repo == a.Repo {
			continue
		}
		peer := a.Reviewers[st.Reviewer]
		author := a.Handle == p.Handle
		if !a.valid() || h.Grant != key(a) || st.ID != a.id() || a.Head != st.Head || !a.validComment(st.Comment) || !stamp.MatchString(st.Request) || !stamp.MatchString(st.Acceptance) || a.Digest == "" || st.Digest == "" || a.Team != p.Team || a.TeamRoot != p.TeamRoot || a.Repo != p.Repo || a.Workspace != p.Workspace || a.Channel != p.Channel || peer.Login == "" || !author && (p.senderFor(a.Login) != a.Bot || peer != (Candidate{p.Reviewer, p.Bot})) || author && (p.Reviewer != a.Login || p.Bot != a.Bot || p.Guest != a.Guest || p.SandboxID != a.SandboxID || p.Runtime != a.Runtime || p.senderFor(peer.Login) != peer.Bot) {
			first = badHandoff
			continue
		}
		if !enrolled(st.Request, p.Since) {
			continue
		}
		id, turns, err := nextPlanTurn(dir, h, a, peer)
		if err != nil {
			first = err
			continue
		}
		if id == "" || author != (len(turns)%2 == 1) {
			continue
		}
		j := e.Plans[id]
		if j == nil {
			j = &PlanReview{Job: Job{Pull: Pull{Head: a.Head, Base: a.Head, Author: a.Login}, Execution: id, Thread: st.Request, Request: st.ID, Bead: "review-" + id, Generation: len(turns) + 1, Phase: "waiting"}, Issue: a.Issue, Grant: h.Grant, Comment: st.Comment, Digest: st.Digest}
			e.Plans[id] = j
			if err = e.save(); err != nil {
				return err
			}
		}
		j.peer = peer
		j.turns = turns
		if j.Grant != h.Grant || j.Request != st.ID || j.Thread != st.Request || j.Digest != st.Digest || j.Comment != st.Comment {
			first = badHandoff
			continue
		}
		before := e.Runs
		if j.Phase != "complete" {
			err = e.reviewPlan(ctx, svc, a, j)
		}
		// Reconcile a successful write now. If the response was lost the
		// next pass enters publishing and only reads the remote evidence.
		if err == nil && j.Phase == "publishing" {
			err = e.reviewPlan(ctx, svc, a, j)
		}
		if err == nil && j.Phase == "complete" {
			err = e.publishTurn(ctx, svc, dir, a, j)
		}
		if err != nil {
			if errors.Is(err, invalid) {
				return err
			}
			first = err
		}
		if before != e.Runs {
			break
		}
	}
	return first
}

// Read the authoritative root by timestamp even when Socket Mode was offline.
// Never treat another user's reply or a matching URL alone as a request.
func (s service) planEvidence(ctx context.Context, a Assignment, j *PlanReview) (Snapshot, string, string, error) {
	s.Sender = a.Bot
	snap := newSnapshot()
	w := assignedWorker{api: s, dispatchCall: dispatchCall{Grant: a}}
	digest, err := w.inspect(ctx)
	if err != nil {
		return snap, "", "", err
	}
	if digest != a.Digest {
		return snap, "", "", changed
	}
	expected := fmt.Sprintf("<@%s> Please discuss the proposed plan on GitHub %s [olympus:%s]", j.peer.Bot, j.Comment, key(j.Request, "request"))
	matched := false
	scan := &messageScan{observe: func(m message) {
		if m.Ts == j.Thread && m.User == s.Sender && (m.Subtype == "" || m.Subtype == "bot_message") && (m.Text == expected || m.Text == strings.Replace(expected, j.Comment, "<"+j.Comment+">", 1)) {
			matched = true
		}
	}}
	if err = s.readMessages(ctx, snap, j.Thread, scan); err != nil {
		return snap, "", "", err
	}
	if !matched {
		return snap, "", "", changed
	}
	rows, err := pages[feedback](ctx, s, fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), a.Issue))
	if err != nil {
		return snap, "", "", err
	}
	var plan, link string
	for _, c := range rows {
		if c.ID <= 0 || c.URL != a.commentPrefix()+strconv.FormatInt(c.ID, 10) {
			continue
		}
		if c.URL == j.Comment && c.User.Login == a.Login {
			suffix := "\n<!-- olympus:" + j.Request + " -->"
			if strings.HasSuffix(c.Body, suffix) {
				plan = strings.TrimSuffix(c.Body, suffix)
			}
		}
		if c.User.Login == s.Reviewer && strings.HasSuffix(c.Body, "<!-- olympus:"+j.Execution+" -->") {
			if j.Response == "" || key(c.Body) != j.Response || link != "" {
				return snap, "", "", uncertain
			}
			link = c.URL
		}
	}
	if plan == "" || key(plan) != j.Digest {
		return snap, "", "", changed
	}
	discussion := w.source.Title + "\n" + w.source.Body + "\n\n" + plan
	for i, turn := range j.turns {
		login := j.peer.Login
		if i%2 == 1 {
			login = a.Login
		}
		found := false
		for _, c := range rows {
			if c.URL != turn.Link {
				continue
			}
			if found || c.User.Login != login || c.URL != a.commentPrefix()+strconv.FormatInt(c.ID, 10) || key(c.Body) != turn.Digest || !strings.HasSuffix(c.Body, "<!-- olympus:"+turn.ID+" -->") {
				return snap, "", "", changed
			}
			found = true
			discussion += "\n\n" + turn.Verdict + "\n" + c.Body
		}
		if !found {
			return snap, "", "", changed
		}
	}
	if len(discussion) > 120000 {
		return snap, "", "", changed
	}
	return snap, discussion, link, nil
}

func (e *engine) reviewPlan(ctx context.Context, s service, a Assignment, j *PlanReview) error {
	if e.paused() {
		return changed
	}
	if err := e.ready(ctx); err != nil {
		return err
	}
	snap, discussion, link, err := s.planEvidence(ctx, a, j)
	if err != nil {
		return err
	}
	if j.Phase == "publishing" || j.Phase == "verified" {
		if link == "" || e.paused() {
			return uncertain
		}
		j.Link = link
		j.Phase = "verified"
		if err = e.save(); err != nil {
			return err
		}
		if err = e.store.close(ctx, j.Job, link); err != nil {
			return err
		}
		if err = e.notify(ctx, snap, &j.Job, "feedback", planStatus(j.Verdict)+link); err != nil {
			return err
		}
		j.Phase = "complete"
		j.Ended = e.now().UTC()
		return e.save()
	}
	recovering := j.Phase == "running"
	if !recovering && j.Phase != "waiting" && j.Phase != "starting" {
		return invalid
	}
	if !recovering && (j.Preparations >= 3 || j.Attempts >= 3 || j.Attempts == 0 && e.Runs >= e.Policy.MaxRuns) {
		return errors.New("review run limit reached")
	}
	if e.paused() {
		return changed
	}
	if err = workerOwnership(ctx, e.store, j.Job); err != nil {
		return err
	}
	if !recovering {
		j.Preparations++
		j.Started = e.now().UTC()
		j.Phase = "starting"
		if err = e.save(); err != nil {
			return err
		}
	}
	work, cancel := context.WithTimeout(ctx, time.Duration(e.Policy.TimeoutSeconds)*time.Second)
	defer cancel()
	check := func() error {
		var current string
		snap, current, _, err = s.planEvidence(work, a, j)
		if err != nil {
			return err
		}
		if current != discussion || e.paused() {
			return changed
		}
		if err = e.ready(work); err != nil {
			return err
		}
		return e.store.verify(work, j.Job)
	}
	input := j.Job
	input.plan = true
	input.reply = len(j.turns)%2 == 1
	input.discussion = discussion
	result, err := e.worker.run(work, e.Policy, input, func() error {
		if err := check(); err != nil {
			return err
		}
		if len(j.turns) == 0 {
			if err := e.notify(work, snap, &j.Job, "accept", "Accepted plan review "+j.Comment); err != nil {
				return err
			}
		}
		return e.releaseReview(work, &j.Job)
	})
	if err != nil {
		return err
	}
	if j.Phase != "running" || !result.validWorker("", input.reply) || strings.Contains(result.Body, "<!-- olympus:") {
		return interrupted
	}
	if err = check(); err != nil {
		return err
	}
	j.Verdict = result.Verdict
	body := planHeader(j) + "\n\n" + result.Body + "\n\n<!-- olympus:" + j.Execution + " -->"
	j.Response = key(body)
	e.record(j.Job, e.Policy.Handle, e.Policy.Runtime, "plan-"+strings.ToLower(result.Verdict), e.now())
	if err = e.beginPublication(work, &j.Job); err != nil {
		return err
	}
	var posted feedback
	return s.api(work, s.github, fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), a.Issue), map[string]string{"body": body}, &posted)
}

// Keep the reviewer singleton for the service lifetime, but share the
// publication lock with a foreground author between scans.
func (e *engine) lockedReviewCycle(ctx context.Context, s service, dir string) error {
	if e.paused() {
		return nil
	}
	if e.reconciliation != nil {
		return e.reconciledReviewCycle(ctx, s, dir)
	}
	ctx = context.WithValue(ctx, authorPageKey{}, &authorPages{})
	start := time.Now().UTC()
	err := e.withReviewConfig(ctx, dir, func() error { return e.scheduledCycle(ctx, s, dir) })
	if pass, ok := ctx.Value(passKey{}).(*githubPass); ok && e.feed != nil && e.feed.github != nil && !errors.Is(err, invalid) && !e.paused() && ctx.Err() == nil {
		e.feed.completeScheduled(start, e.Mentions, *pass)
	}
	return err
}

func (e *engine) withReviewConfig(ctx context.Context, dir string, run func() error) error {
	if e.Policy.GuestAPI {
		if err := e.ready(ctx); err != nil {
			return err
		}
	}
	if e.Policy.PlanInbox != "" {
		lock, err := publisherLock(e.Policy.Workspace, e.Policy.Bot)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	routes, err := reviewPolicies(dir, e.Policy)
	if err != nil {
		return err
	}
	e.routes = routes
	e.native, err = reviewConfig(dir, e.Policy)
	if err != nil {
		return err
	}
	e.session, err = sessionConfig(dir, e.Policy)
	if err != nil {
		return err
	}
	e.authorGrant = nil
	var grant implementationGrant
	if readPrivate(filepath.Join(dir, "author-handoff.json"), &grant) == nil {
		e.authorGrant = &grant
	}
	return run()
}

func (e *engine) scheduledCycle(ctx context.Context, s service, dir string) error {
	err := e.mentions(ctx, s, dir)
	if errors.Is(err, invalid) {
		return err
	}
	if e.Policy.GuestAPI {
		if ctx.Err() == nil {
			err = errors.Join(err, e.dispatchEvents(ctx, s, dir))
			if errors.Is(err, invalid) {
				return err
			}
		}
		if e.session != nil {
			err = errors.Join(err, e.dispatchSession(ctx, s, dir))
		} else {
			err = errors.Join(err, e.handoff(ctx, s, dir, bridge{filepath.Join(dir, "connect-author")}))
		}
		if errors.Is(err, invalid) {
			return err
		}
	}
	extra := e.reviewRepositories(ctx, dir)
	if errors.Is(extra, invalid) {
		return extra
	}
	return errors.Join(err, extra, e.reviewCycle(ctx, s))
}

// A turn transfers ownership only after GitHub read-back and the thread
// receipt. The shared operator directory holds references, never prose.
type planTurn struct{ ID, Link, Digest, Verdict string }

func nextPlanTurn(dir string, h handoff, a Assignment, peer Candidate) (string, []planTurn, error) {
	id := key("plan", a.Repo, h.State.Comment, peer.Login)
	var turns []planTurn
	for len(turns) < 100 {
		raw, err := os.ReadFile(filepath.Join(dir, "turn-"+id+".json"))
		if os.IsNotExist(err) {
			return id, turns, nil
		}
		var t planTurn
		if err != nil || json.Unmarshal(raw, &t) != nil || t.ID != id || !a.validComment(t.Link) || t.Digest == "" {
			return "", nil, badHandoff
		}
		if len(turns)%2 == 0 {
			if t.Verdict == "APPROVE" {
				return "", turns, nil
			}
			if t.Verdict != "REQUEST_CHANGES" {
				return "", nil, badHandoff
			}
		} else {
			if t.Verdict == "BLOCKED" {
				return "", turns, nil
			}
			if t.Verdict != "REVISED" {
				return "", nil, badHandoff
			}
		}
		turns = append(turns, t)
		id = key(h.Grant, t)
	}
	return "", nil, badHandoff
}
func planHeader(j *PlanReview) string {
	if len(j.turns) == 0 {
		if j.Verdict == "" {
			return "Plan feedback on " + j.Comment
		} // legacy checkpoint digest
		return planStatus(j.Verdict) + j.Comment
	}
	return planStatus(j.Verdict) + j.turns[len(j.turns)-1].Link
}
func planStatus(v string) string {
	switch v {
	case "APPROVE":
		return "Plan approved · "
	case "REQUEST_CHANGES":
		return "Changes requested · "
	case "REVISED":
		return "Plan revised · "
	case "BLOCKED":
		return "Decision needed · "
	}
	return "Plan feedback posted "
}

func (e *engine) publishTurn(ctx context.Context, s service, dir string, a Assignment, j *PlanReview) error {
	if j.Verdict == "" {
		// Early pilots persisted only the body digest. Recover the verdict from
		// the guest checkpoint without permission to run a replacement model.
		if _, ok := e.worker.(bridge); !ok || len(j.turns) != 0 {
			return interrupted
		}
		_, discussion, link, err := s.planEvidence(ctx, a, j)
		if err != nil {
			return err
		}
		if link != j.Link || e.paused() {
			return changed
		}
		input := j.Job
		input.plan = true
		input.Phase = "running"
		input.discussion = discussion
		result, err := e.worker.run(ctx, e.Policy, input, func() error { return e.ready(ctx) })
		if err != nil || !result.valid() || key(planHeader(j)+"\n\n"+result.Body+"\n\n<!-- olympus:"+j.Execution+" -->") != j.Response {
			return interrupted
		}
		j.Verdict = result.Verdict
		if err = e.save(); err != nil {
			return err
		}
	}
	if e.paused() {
		return changed
	}
	return privatejson.WriteDurable(filepath.Join(dir, "turn-"+j.Execution+".json"), planTurn{j.Execution, j.Link, j.Response, j.Verdict}, 0600)
}
