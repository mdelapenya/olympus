package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// PlanReview persists references only. The guest keeps the private answer.
type PlanReview struct {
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
		if st.Phase != "requested" || st.Reviewer != p.Handle {
			continue
		}
		var a Assignment
		raw, err = os.ReadFile(filepath.Join(dir, "assignment.json"))
		if err != nil || json.Unmarshal(raw, &a) != nil || !a.valid() || h.Grant != key(a) || st.ID != a.id() || a.Head != st.Head || !a.validComment(st.Comment) || !stamp.MatchString(st.Request) || !stamp.MatchString(st.Acceptance) || a.Digest == "" || st.Digest == "" || a.Team != p.Team || a.TeamRoot != p.TeamRoot || a.Repo != p.Repo || a.Workspace != p.Workspace || a.Channel != p.Channel || p.senderFor(a.Login) != a.Bot || a.Reviewers[p.Handle] != (Candidate{p.Reviewer, p.Bot}) {
			first = badHandoff
			continue
		}
		sec, _ := strconv.ParseInt(strings.Split(st.Request, ".")[0], 10, 64)
		if sec < p.Since.Unix() {
			continue
		}
		id := key("plan", p.Repo, st.Comment, p.Reviewer)
		j := e.Plans[id]
		if j == nil {
			j = &PlanReview{Job: Job{Pull: Pull{Head: a.Head, Base: a.Head, Author: a.Login}, Execution: id, Thread: st.Request, Request: st.ID, Bead: "review-" + id, Generation: 1, Phase: "waiting"}, Issue: a.Issue, Grant: h.Grant, Comment: st.Comment, Digest: st.Digest}
			e.Plans[id] = j
			if err = e.save(); err != nil {
				return err
			}
		}
		if j.Phase == "complete" {
			continue
		}
		if j.Grant != h.Grant || j.Request != st.ID || j.Thread != st.Request || j.Digest != st.Digest || j.Comment != st.Comment {
			first = badHandoff
			continue
		}
		before := e.Runs
		if err = e.reviewPlan(ctx, svc, a, j); err != nil {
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
	expected := fmt.Sprintf("<@%s> Please discuss the proposed plan on GitHub %s [olympus:%s]", s.Bot, j.Comment, key(j.Request, "request"))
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
		if err = e.notify(ctx, snap, &j.Job, "feedback", "Plan feedback posted "+link); err != nil {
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
	if !recovering && (j.Attempts >= 3 || e.Runs >= e.Policy.MaxRuns) {
		return errors.New("review run limit reached")
	}
	if e.paused() {
		return changed
	}
	if err = e.store.claim(ctx, j.Job); err != nil {
		return err
	}
	if !recovering {
		j.Attempts++
		e.Runs++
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
	input.discussion = discussion
	result, err := e.worker.run(work, e.Policy, input, func() error {
		if err := check(); err != nil {
			return err
		}
		if err := e.notify(work, snap, &j.Job, "accept", "Accepted plan review "+j.Comment); err != nil {
			return err
		}
		if e.paused() {
			return changed
		}
		j.Phase = "running"
		return e.save()
	})
	if err != nil {
		return err
	}
	if j.Phase != "running" || !result.valid() || strings.Contains(result.Body, "<!-- olympus:") {
		return interrupted
	}
	if err = check(); err != nil {
		return err
	}
	body := "Plan feedback on " + j.Comment + "\n\n" + result.Body + "\n\n<!-- olympus:" + j.Execution + " -->"
	j.Response = key(body)
	j.Phase = "publishing"
	e.record(j.Job, e.Policy.Handle, e.Policy.Runtime, "plan-reviewed", e.now())
	if err = e.save(); err != nil {
		return err
	}
	if e.paused() {
		return changed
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
	err := e.mentions(ctx, s, dir)
	if errors.Is(err, invalid) {
		return err
	}
	return errors.Join(err, e.reviewCycle(ctx, s))
}
