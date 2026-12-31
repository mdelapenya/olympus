package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Lifecycle is deliberately opt-in. The operator binds a pair of existing
// identities to a repository. A label selects work, never credentials.
type Lifecycle struct {
	Enabled, AutoMerge                   bool
	Requester, Label, Base, Scope, Human string
	RequesterID                          int64
	Writer, Guest, SandboxID, Runtime    string
	MaxRounds, MaxRuns                   int
	CheckName                            string
	CheckAppID                           int64
}

func (p Policy) validLifecycle() bool {
	l := p.Lifecycle
	if !l.Enabled {
		return l == (Lifecycle{})
	}
	for _, v := range []string{l.Label, l.Base, l.Scope, l.Human, l.Writer, l.Guest, l.SandboxID} {
		if !name.MatchString(v) {
			return false
		}
	}
	return login.MatchString(l.Requester) && l.RequesterID > 0 && l.Writer != p.Handle && l.Guest != p.Guest && l.SandboxID != p.SandboxID &&
		(l.Runtime == "codex" || l.Runtime == "claude") && l.MaxRounds > 0 && l.MaxRounds <= 20 && l.MaxRuns > 0 &&
		(l.CheckName == "" && l.CheckAppID == 0 || l.CheckName != "" && l.CheckAppID > 0) && !strings.EqualFold(strings.TrimSuffix(p.Author, "[bot]"), strings.TrimSuffix(p.Reviewer, "[bot]")) &&
		!strings.EqualFold(l.Base, "prod") && !strings.EqualFold(l.Base, "production")
}

func (p Policy) writer() Policy {
	l := p.Lifecycle
	p.Handle, p.Guest, p.SandboxID, p.Runtime = l.Writer, l.Guest, l.SandboxID, l.Runtime
	p.Reviewer, p.Bot = p.Author, p.Sender
	return p
}

type RunRecord struct {
	Execution, Owner, Runtime, Head, Outcome string
	Started, Ended                           time.Time
	CostUSD                                  *float64
}

func (j *Journal) record(job Job, owner, runtime, outcome string, now time.Time) {
	j.History = append(j.History, RunRecord{Execution: job.Execution, Owner: owner, Runtime: runtime, Head: job.Head, Outcome: outcome, Started: job.Started, Ended: now.UTC()})
}

type Delivery struct {
	ID, Branch, Phase, Reason                                           string
	Issue, PR, Round, Attempts                                          int
	Authorization                                                       int64
	ContextKey, FeedbackKey                                             string
	CorrectionClaim                                                     bool
	Requested, Updated                                                  time.Time
	Base, Input, Head, Tree, Checked, Previous, Merge, Feedback, Thread string
}

func (d *Delivery) parent() Job {
	return Job{Bead: "review-" + d.ID, Execution: d.ID, Pull: Pull{Head: fmt.Sprintf("issue #%d", d.Issue)}}
}
func (d *Delivery) task(kind string) Job {
	id := key(d.ID, kind, d.Round)
	return Job{Pull: Pull{Head: d.Input, Base: d.Base}, Bead: "review-" + id, Parent: d.parent().Bead, Depends: d.Previous, Execution: id, Generation: d.Round}
}

func (j *Journal) delivery(pr int) *Delivery {
	for _, d := range j.Issues {
		if d.PR == pr && pr != 0 {
			return d
		}
	}
	return nil
}

type coordinator struct {
	*engine
	api       service
	git       repository
	author    bridge
	graph     tasks
	available func(context.Context) error
	stopped   func() bool
}

func (c *coordinator) transition(d *Delivery, phase string) error {
	d.Phase = phase
	d.Updated = c.now().UTC()
	d.Reason = ""
	return c.save()
}

func (c *coordinator) notice(ctx context.Context, d *Delivery, kind, body string) error {
	id := key(d.ID, kind)
	if c.Writes[id] == "sent" {
		return nil
	}
	if c.Writes[id] != "" {
		snap := Snapshot{Requests: map[string]Receipt{}, Posts: map[string]bool{}}
		scan := messageScan{authorMarker: id}
		if err := c.api.readMessages(ctx, snap, d.Thread, &scan); err != nil {
			return err
		}
		if scan.root == "" {
			return uncertain
		}
		if kind == "request" {
			d.Thread = scan.root
		}
	} else {
		c.Writes[id] = "posting"
		if err := c.save(); err != nil {
			return err
		}
		var root *string
		if kind == "request" {
			root = &d.Thread
		}
		if err := c.api.send(ctx, id, d.Thread, body, root); err != nil {
			return err
		}
	}
	c.Writes[id] = "sent"
	return c.save()
}
func (c *coordinator) decision(ctx context.Context, d *Delivery, phase, reason string) error {
	d.Phase, d.Reason, d.Updated = phase, reason, c.now().UTC()
	if err := c.save(); err != nil {
		return err
	}
	link := c.api.issueURL(d.Issue)
	if d.PR != 0 {
		link = c.Policy.url(d.PR)
	}
	return c.notice(ctx, d, key(phase, reason, d.Head), fmt.Sprintf("<@%s> %s %s %s", c.Policy.Lifecycle.Human, reason, link, d.Head))
}

func (c *coordinator) identity(ctx context.Context) error {
	s := c.api
	s.Policy = s.Policy.writer()
	return s.identity(ctx)
}
func (c *coordinator) cycle(ctx context.Context) error {
	if c.stopped() {
		return nil
	}
	if err := c.identity(ctx); err != nil {
		return err
	}
	if c.Issues == nil {
		c.Issues = map[int]*Delivery{}
	}
	l := c.Policy.Lifecycle
	batch, err := pages[issue](ctx, c.api, c.api.repoURL()+"/issues?state=open&sort=created&direction=asc&labels="+url.QueryEscape(l.Label))
	if err != nil {
		return err
	}
	for _, i := range batch {
		if !c.api.eligible(i) || c.Issues[i.Number] != nil {
			continue
		}
		current, event, err := c.api.authorization(ctx, i.Number, &i)
		if err != nil {
			return err
		}
		if event == 0 {
			continue
		}
		id := key(c.Policy.Team, c.Policy.Repo, i.Number, event)
		c.Issues[i.Number] = &Delivery{ID: id, Issue: i.Number, Authorization: event, ContextKey: key(current.Title, current.Body), Branch: "olympus/" + id, Phase: "queued", Requested: c.now().UTC(), Round: 1}
		if err := c.save(); err != nil {
			return err
		}
	}
	var ids []int
	for n, d := range c.Issues {
		switch d.Phase {
		case "complete", "cancelled":
			continue
		}
		ids = append(ids, n)
	}
	sort.Ints(ids)
	// Keep the active assignment until its graph is closed. Queue additional
	// issues in provider order without waking another worker.
	for _, n := range ids {
		if c.Issues[n].Phase != "queued" {
			return c.advance(ctx, c.Issues[n])
		}
	}
	if len(ids) > 0 {
		return c.advance(ctx, c.Issues[ids[0]])
	}
	return nil
}

func (c *coordinator) advance(ctx context.Context, d *Delivery) error {
	if c.stopped() {
		return nil
	}
	if d.Phase == "blocked" || d.Phase == "failed" {
		return c.decision(ctx, d, d.Phase, d.Reason)
	}
	if d.Phase == "cleanup" || d.Phase == "closing" {
		return c.cleanup(ctx, d)
	}
	if d.Phase == "review" && !c.Policy.Lifecycle.AutoMerge {
		// A manual merge may also close the source issue. Reconcile it before
		// evaluating new authorizations and never call the merge API here.
		p, err := c.api.pull(ctx, d)
		if err != nil {
			return err
		}
		if p.Merged && p.State == "closed" && sha.MatchString(p.MergeSHA) {
			j := c.Jobs[d.PR]
			verdict, err := c.api.feedback(ctx, d)
			if err != nil {
				return err
			}
			if j == nil || j.Head != d.Head || (j.Phase != "complete" && j.Phase != "retired") || j.Verdict != "APPROVED" || d.Checked != d.Head || verdict.State != "APPROVED" || verdict.URL != j.Link || j.Base != d.Base {
				return c.decision(ctx, d, "blocked", "Verify external merge evidence and remove the owned branch manually.")
			}
			task := d.task("merge")
			task.Depends = j.Bead
			if err := c.graph.claim(ctx, task); err != nil {
				return err
			}
			d.Merge = p.MergeSHA
			return c.transition(d, "cleanup")
		}
	}
	if d.Phase == "merging" {
		p, err := c.api.pull(ctx, d)
		if err != nil {
			return err
		}
		if !p.Merged || p.State != "closed" || !sha.MatchString(p.MergeSHA) {
			return c.decision(ctx, d, "blocked", "Verify the pending merge on GitHub before retrying.")
		}
		d.Merge = p.MergeSHA
		return c.transition(d, "cleanup")
	}
	i, event, err := c.api.authorize(ctx, d.Issue)
	if err != nil {
		return err
	}
	if event != d.Authorization {
		if err := c.notice(ctx, d, "cancel", "<@"+c.Policy.Lifecycle.Human+"> Authorization withdrawn. Inspect preserved work "+c.api.issueURL(d.Issue)); err != nil {
			return err
		}
		return c.transition(d, "cancelled")
	}
	if d.ContextKey != key(i.Title, i.Body) {
		return c.decision(ctx, d, "blocked", "Issue text changed. Inspect the new scope and take over.")
	}
	if d.Phase == "queued" {
		if err = c.available(ctx); err != nil {
			return err
		}
		if err = c.ready(ctx); err != nil {
			return err
		}
		d.Base, err = c.git.ref(ctx, c.Policy.Lifecycle.Base)
		if err != nil || d.Base == "" {
			return gitFailure
		}
		existing, err := c.git.ref(ctx, d.Branch)
		if err != nil || existing != "" {
			return gitFailure
		}
		d.Input = d.Base
		if err = c.graph.claim(ctx, d.parent()); err != nil {
			return err
		}
		return c.transition(d, "implement")
	}
	switch d.Phase {
	case "implement", "author-running":
		return c.implement(ctx, d, i)
	case "staged":
		current, err := c.git.ref(ctx, d.Branch)
		if err != nil {
			return err
		}
		expected := ""
		if d.Round > 1 {
			expected = d.Input
		}
		if current != d.Head {
			if current != expected {
				return c.decision(ctx, d, "blocked", "Inspect an unexpected branch change.")
			}
			if err = c.graph.verify(ctx, d.task("author")); err != nil {
				return err
			}
			if d.PR != 0 {
				if _, err = c.correction(ctx, *d); err != nil {
					return c.correctionError(ctx, d, err)
				}
			}
			if c.stopped() {
				return changed
			}
			if err = c.git.push(ctx, d.Branch, expected, d.Head); err != nil {
				return err
			}
			current, err = c.git.ref(ctx, d.Branch)
			if err != nil || current != d.Head {
				return gitFailure
			}
		}
		d.Checked = d.Head
		return c.transition(d, "pushed")
	case "pushed":
		task := d.task("author")
		if err = c.graph.close(ctx, task, c.api.repoURL()+"/commits/"+d.Head+" checked tree "+d.Tree); err != nil {
			return err
		}
		d.Previous = task.Bead
		if d.PR != 0 {
			return c.transition(d, "verification")
		}
		return c.transition(d, "opening")
	case "opening":
		n, err := c.api.findPR(ctx, d)
		if err != nil {
			return err
		}
		if n == 0 {
			if c.Writes[d.ID] != "" {
				return uncertain
			}
			c.Writes[d.ID] = "opening"
			if err = c.save(); err != nil {
				return err
			}
			return c.api.openPR(ctx, d)
		}
		d.PR = n
		c.Writes[d.ID] = "opened"
		return c.transition(d, "request")
	case "verification":
		return c.verification(ctx, d)
	case "request":
		p, err := c.api.pull(ctx, d)
		if err != nil {
			return err
		}
		if p.State != "open" || p.Merged {
			return c.transition(d, "cancelled")
		}
		body := fmt.Sprintf("<@%s> %s %s operator checks passed; verify required GitHub checks", c.Policy.Bot, c.Policy.url(d.PR), d.Head)
		if err = c.notice(ctx, d, "request", body); err != nil {
			return err
		}
		return c.transition(d, "review")
	case "review":
		return c.review(ctx, d)
	default:
		return invalid
	}
}

var supersededCorrection = errors.New("correction evidence changed")

// A staged result has a new local head. Until the push succeeds, GitHub
// must still show the reviewed input and the exact feedback that authorized it.
func (c *coordinator) correction(ctx context.Context, d Delivery) (feedback, error) {
	if d.Phase == "staged" {
		d.Head = d.Input
	}
	p, err := c.api.pull(ctx, &d)
	if err != nil {
		return feedback{}, err
	}
	if p.State != "open" || p.Merged || p.Base.SHA != d.Base {
		return feedback{}, changed
	}
	f, err := c.api.feedback(ctx, &d)
	if err != nil {
		return feedback{}, err
	}
	if f.URL != d.Feedback || f.State != "CHANGES_REQUESTED" || key(f) != d.FeedbackKey {
		return feedback{}, supersededCorrection
	}
	return f, nil
}

func (c *coordinator) correctionError(ctx context.Context, d *Delivery, err error) error {
	if errors.Is(err, supersededCorrection) || errors.Is(err, changed) {
		return c.decision(ctx, d, "blocked", "Correction feedback, assignment, head or base changed. Inspect the author task and preserve any guest or staged work before resuming.")
	}
	return err
}

func (c *coordinator) implement(ctx context.Context, d *Delivery, i issue) error {
	l := c.Policy.Lifecycle
	recovering := d.Phase == "author-running"
	prompt := fmt.Sprintf("Issue %d. Only edit files below %s/.\n%s\n%s", d.Issue, l.Scope, i.Title, i.Body)
	if d.PR != 0 {
		f, err := c.correction(ctx, *d)
		if err != nil {
			if recovering || d.CorrectionClaim || d.FeedbackKey == "" || !errors.Is(err, supersededCorrection) {
				return c.correctionError(ctx, d, err)
			}
			// A correction reserves the next round and depends on the review.
			// Undo only that reservation. The previous author task remains
			// the dependency for re-review, including on the same head.
			if d.Round < 2 {
				return invalid
			}
			d.Round--
			d.Previous = d.task("author").Bead
			d.Feedback, d.FeedbackKey = "", ""
			return c.transition(d, "review")
		}
		prompt += "\nReview feedback:\n" + f.Body
	}
	total := 0
	for _, v := range c.Issues {
		total += v.Attempts
	}
	if !recovering && (total >= l.MaxRuns || d.Round > l.MaxRounds) {
		return c.decision(ctx, d, "blocked", "Author limit reached. Review the remaining work and take over.")
	}
	if err := c.available(ctx); err != nil {
		return err
	}
	if len(prompt) > 100000 {
		return c.decision(ctx, d, "blocked", "Reduce the issue or review context and take over.")
	}
	job := d.task("author")
	job.Phase = "starting"
	if d.PR != 0 && !recovering {
		job.Head = d.Head
		// Journal intent before the graph write. A restart cannot treat a claimed task as unstarted.
		d.CorrectionClaim = true
		if err := c.save(); err != nil {
			return err
		}
	}
	if recovering {
		job.Phase = "running"
	}
	if err := workerOwnership(ctx, c.graph, job); err != nil {
		return err
	}
	work, cancel := context.WithTimeout(ctx, time.Duration(c.Policy.TimeoutSeconds)*time.Second)
	defer cancel()
	job.Started = c.now().UTC()
	verify := func() error {
		if c.stopped() {
			return changed
		}
		if err := c.available(work); err != nil {
			return err
		}
		latest, event, err := c.api.authorize(work, d.Issue)
		if err != nil {
			return err
		}
		if event != d.Authorization || !latest.Updated.Equal(i.Updated) {
			return changed
		}
		if err := c.graph.verify(work, job); err != nil {
			return err
		}
		if d.PR != 0 {
			if _, err := c.correction(work, *d); err != nil {
				if errors.Is(err, changed) {
					return supersededCorrection
				}
				return err
			}
		}
		if c.stopped() {
			return changed
		}
		return nil
	}
	r, err := c.author.exchange(work, c.Policy.writer(), job, prompt, func() error {
		if err := verify(); err != nil {
			return err
		}
		if !recovering {
			d.Input = job.Head
			d.Attempts++
		}
		return c.transition(d, "author-running")
	})
	if err != nil {
		if errors.Is(err, invalid) {
			return err
		}
		if errors.Is(err, supersededCorrection) {
			return c.correctionError(ctx, d, err)
		}
		if d.Phase == "author-running" && recovering {
			c.record(job, l.Writer, l.Runtime, "failed", c.now())
			return c.decision(ctx, d, "failed", "Inspect the author worker and its check output in the guest. Preserve any edits.")
		}
		return err
	}
	if err = verify(); err != nil {
		if errors.Is(err, supersededCorrection) {
			return c.correctionError(ctx, d, err)
		}
		return err
	}
	committed, err := c.git.commit(ctx, d, r, l.Scope)
	if err != nil {
		return err
	}
	d.Head = committed
	d.Tree = r.Verdict
	c.record(job, l.Writer, l.Runtime, "checked", c.now())
	return c.transition(d, "staged")
}

// Keep reconciling provider evidence without sending a decision notification.
func (c *coordinator) reviewGate(d *Delivery, reason string) error {
	if d.Reason == reason {
		return nil
	}
	d.Reason = reason
	d.Updated = c.now().UTC()
	return c.save()
}
func (c *coordinator) review(ctx context.Context, d *Delivery) error {
	p, err := c.api.pull(ctx, d)
	if errors.Is(err, changed) {
		return c.decision(ctx, d, "blocked", "Inspect the changed PR head, author or reviewer assignment before resuming.")
	}
	if err != nil {
		return err
	}
	if p.Base.SHA != d.Base {
		return c.reviewGate(d, "base changed since verification")
	}
	if p.Merged || p.State != "open" {
		return c.decision(ctx, d, "blocked", "Confirm external closure and inspect the owned branch.")
	}
	j := c.Jobs[d.PR]
	if j == nil || j.Phase != "complete" || j.Head != d.Head {
		return nil
	}
	d.Thread = j.Thread
	f, err := c.api.feedback(ctx, d)
	if err != nil {
		return err
	}
	if f.State == "CHANGES_REQUESTED" {
		d.Round++
		d.Feedback = f.URL
		d.FeedbackKey = key(f)
		d.CorrectionClaim = false
		d.Previous = j.Bead
		return c.transition(d, "implement")
	}
	if f.State != "APPROVED" || f.URL != j.Link || j.Verdict != "APPROVED" || j.Base != p.Base.SHA || p.Base.SHA != d.Base {
		return c.reviewGate(d, "current approval does not match verified evidence")
	}
	if !c.Policy.Lifecycle.AutoMerge {
		return c.reviewGate(d, "automatic merge disabled")
	}
	ok, err := c.api.gate(ctx, d, p)
	if err != nil {
		return err
	}
	if !ok {
		d.Reason = "waiting for required checks or branch protection"
		return c.save()
	}
	merge := d.task("merge")
	merge.Depends = j.Bead
	if err = c.graph.claim(ctx, merge); err != nil {
		return err
	}
	if err = c.identity(ctx); err != nil {
		return err
	}
	source, event, err := c.api.authorize(ctx, d.Issue)
	if err != nil {
		return err
	}
	if event != d.Authorization || key(source.Title, source.Body) != d.ContextKey {
		return changed
	}
	current, err := c.api.pull(ctx, d)
	if err != nil {
		return err
	}
	latest, err := c.api.feedback(ctx, d)
	if err != nil {
		return err
	}
	if latest.ID != f.ID || latest.State != "APPROVED" || latest.URL != j.Link {
		return changed
	}
	if reply, err := c.api.discussion(ctx, d.PR, d.Head); err != nil || reply.ID != j.ReplyID || reply.ID != 0 && key(reply.Body) != j.ReplyKey {
		return changed
	}
	if ok, err = c.api.gate(ctx, d, current); err != nil || !ok {
		return changed
	}
	if err = c.graph.verify(ctx, merge); err != nil {
		return err
	}
	if c.stopped() {
		return changed
	}
	if err = c.transition(d, "merging"); err != nil {
		return err
	}
	return c.api.merge(ctx, d)
}

func (c *coordinator) cleanup(ctx context.Context, d *Delivery) error {
	p, err := c.api.pull(ctx, d)
	if err != nil {
		return err
	}
	if !p.Merged || p.State != "closed" || p.MergeSHA != d.Merge || !sha.MatchString(d.Merge) {
		return uncertain
	}
	link := "https://github.com/" + c.Policy.Repo + "/commit/" + d.Merge
	if d.Phase == "cleanup" {
		if err = c.graph.close(ctx, d.task("merge"), link); err != nil {
			return err
		}
		cleanup := d.task("cleanup")
		cleanup.Depends = d.task("merge").Bead
		if err = c.graph.claim(ctx, cleanup); err != nil {
			return err
		}
		current, err := c.git.ref(ctx, d.Branch)
		if err != nil {
			return err
		}
		if current != "" {
			if current != d.Head {
				return c.decision(ctx, d, "blocked", "Inspect unpublished branch changes before cleanup.")
			}
			if err = c.graph.verify(ctx, cleanup); err != nil {
				return err
			}
			if c.stopped() {
				return changed
			}
			if err = c.git.push(ctx, d.Branch, d.Head, ""); err != nil {
				return err
			}
			if current, err = c.git.ref(ctx, d.Branch); err != nil || current != "" {
				return uncertain
			}
		}
		return c.transition(d, "closing")
	}
	if err = c.git.forget(ctx, d); err != nil {
		return err
	}
	if err = c.graph.close(ctx, d.task("cleanup"), link); err != nil {
		return err
	}
	if err = c.graph.close(ctx, d.parent(), link); err != nil {
		return err
	}
	if err = c.notice(ctx, d, "complete", "Merged and cleaned up "+link); err != nil {
		return err
	}
	return c.transition(d, "complete")
}

func (e *engine) authorized(ctx context.Context, pr int) error {
	if !e.Policy.Lifecycle.Enabled {
		return nil
	}
	d := e.delivery(pr)
	svc, ok := e.source.(service)
	if !ok || d == nil {
		return changed
	}
	source, id, err := svc.authorize(ctx, d.Issue)
	if err != nil {
		return err
	}
	if id != d.Authorization || key(source.Title, source.Body) != d.ContextKey {
		return changed
	}
	p, err := svc.pull(ctx, d)
	if err != nil {
		return err
	}
	if p.State != "open" || p.Base.SHA != d.Base || p.Merged {
		return changed
	}
	return nil
}

// A correction gets fresh evidence on GitHub without a second Slack request.
// Read the marker back even after a successful HTTP response.
func (c *coordinator) verification(ctx context.Context, d *Delivery) error {
	p, err := c.api.pull(ctx, d)
	if err != nil {
		return err
	}
	if p.State != "open" || p.Merged || p.Head.SHA != d.Checked {
		return changed
	}
	path := fmt.Sprintf("%s/issues/%d/comments", c.api.repoURL(), d.PR)
	rows, err := pages[feedback](ctx, c.api, path)
	if err != nil {
		return err
	}
	id := key(d.ID, d.Head, "verification")
	body := fmt.Sprintf("Operator check passed for tree %s at %s. Addresses %s.\n\n<!-- olympus:%s -->", d.Tree, d.Head, d.Feedback, id)
	for _, row := range rows {
		if row.User.Login == c.Policy.Author && row.Body == body {
			c.Writes[id] = "sent"
			return c.transition(d, "review")
		}
	}
	if c.Writes[id] != "" {
		return uncertain
	}
	c.Writes[id] = "posting"
	if err = c.save(); err != nil {
		return err
	}
	var res feedback
	return c.api.api(ctx, c.api.github, path, map[string]string{"body": body}, &res)
}

// Use the independent author identity only after verifying it. A provider
// outage must never turn into a second, unauthenticated notification route.
func (c *coordinator) alert(ctx context.Context, problem error) error {
	for _, d := range c.Issues {
		switch d.Phase {
		case "queued", "complete", "cancelled", "failed", "blocked":
			continue
		}
		kind := key("recovery", d.Phase, d.Head, problem.Error())
		if c.Writes[key(d.ID, kind)] == "sent" {
			return nil
		}
		if err := c.identity(ctx); err != nil {
			return err
		}
		link := c.api.issueURL(d.Issue)
		if d.PR != 0 {
			link = c.Policy.url(d.PR)
		}
		return c.notice(ctx, d, kind, fmt.Sprintf("<@%s> %s %s %s. Inspect supervisor status and reconcile the worker and remote evidence before resuming.", c.Policy.Lifecycle.Human, link, d.Head, problem))
	}
	return nil
}
