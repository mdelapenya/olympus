package supervisor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

type engine struct {
	ready func(context.Context) error
	*Journal
	source provider
	store  tasks
	worker runner
	save   func() error
	now    func() time.Time
	paused func() bool
}

var uncertain = errors.New("inspect external write intent and remote evidence before retry")
var interrupted = errors.New("inspect interrupted guest and claim before replacement")
var changed = errors.New("source changed or execution paused; reconcile before continuing")

func (e *engine) notify(ctx context.Context, s Snapshot, j *Job, kind, body string) error {
	id := key(j.Execution, kind)
	if e.Writes[id] == "sent" {
		return nil
	}
	if !s.Posts[id] {
		if err := retries(ctx).gate("slack"); err != nil {
			return err
		}
		if e.Writes[id] != "" {
			return uncertain
		}
		post := func(work context.Context) error {
			e.Writes[id] = "posting"
			if err := e.save(); err != nil {
				return err
			}
			return e.source.post(work, id, j.Thread, body)
		}
		// The scanner can set a cooldown between the preliminary gate and the
		// write. Keep the durable gate through intent and send, without reentry.
		if err := gatedSlack(ctx, post); err != nil {
			return err
		}
	}
	e.Writes[id] = "sent"
	return e.save()
}

func (e *engine) cycle(ctx context.Context) error {
	if e.paused() {
		return nil
	}
	if e.reconciliation != nil {
		svc, ok := e.source.(service)
		if !ok {
			return invalid
		}
		return e.reconciliation.scanPulls(ctx, svc)
	}
	started := time.Now().UTC()
	s, err := e.source.scan(ctx, e.Journal)
	authorNumber := 0
	if e.session != nil && e.session.PR > 0 {
		if s.wakeReady[e.session.PR] {
			authorNumber = e.session.PR
			delete(s.wakeReady, authorNumber)
		}
		delete(s.Pulls, e.session.PR)
		delete(s.excluded, e.session.PR)
	}
	now := e.now().UTC()
	if applyErr := e.reconcilePulls(s); applyErr != nil || err != nil {
		return errors.Join(err, applyErr)
	}
	if e.session != nil && e.session.Role == "author" && e.session.Scope == "team" {
		e.AuthorAssignment = e.session.id(e.Policy)
		e.AuthorPR = s.authorPR
	}
	for id, r := range s.Requests {
		if old, ok := e.Receipts[id]; !ok || old.Head != r.Head || old.PR != r.PR {
			if ok {
				r.Seen = old.Seen
			}
			e.Receipts[id] = r
		}
	}
	e.classify(s)
	var nativeErr error
	if e.native != nil {
		svc, ok := e.source.(service)
		if !ok {
			return invalid
		}
		nativeErr = e.nativeReviews(ctx, svc, s)
		if errors.Is(nativeErr, invalid) {
			return nativeErr
		}
	}
	e.LastScan = now
	if err = e.save(); err != nil {
		return err
	}
	if authorNumber > 0 {
		if pass, ok := ctx.Value(passKey{}).(*githubPass); ok {
			pass.complete(githubObject{repo: e.Policy.Repo, pr: authorNumber}, started)
		}
	}
	defer e.recordScheduledPulls(ctx, s, started)
	ids := make([]int, 0, len(s.Pulls))
	for n := range s.Pulls {
		if e.nativePR(n) && !e.Jobs[n].pendingPublication() {
			continue
		}
		ids = append(ids, n)
	}
	sort.Ints(ids)
	first := nativeErr
	// Record all isolated read failures even if an earlier PR uses this pass's worker.
	for n, problem := range s.blocked {
		if problem != nil {
			first = errors.Join(first, fmt.Errorf("PR #%d: %w", n, problem))
		}
	}
	for _, n := range ids {
		if e.paused() || ctx.Err() != nil {
			break
		}
		if s.blocked[n] != nil {
			continue
		}
		runs := e.Runs
		if err := e.step(ctx, s, s.Pulls[n], now); err != nil {
			if j := e.Jobs[n]; j != nil && j.Phase == "running" && !j.ReviewInterrupted && !errors.Is(err, invalid) {
				j.ReviewInterrupted = true
				if saveErr := e.save(); saveErr != nil {
					return errors.Join(err, saveErr)
				}
			}
			// A broken journal stops the whole pass. Interrupted workers and
			// uncertain writes stay fenced by their own PR checkpoints.
			if errors.Is(err, invalid) {
				return err
			}
			if first == nil {
				first = fmt.Errorf("PR #%d: %w", n, err)
			}
		}
		if runs != e.Runs {
			break
		}
	}
	return first
}

func (e *engine) step(ctx context.Context, s Snapshot, p Pull, now time.Time) error {
	cfg := e.Policy
	j := e.Jobs[p.Number]
	reassign := j != nil && j.Phase == "retired"
	if reassign {
		if cfg.Lifecycle.Enabled || !p.Open || !p.Assigned || p.Empty || cfg.senderFor(p.Author) == "" {
			return nil
		}
		if j.RetiredAt.IsZero() {
			// Legacy journals have no reliable retirement boundary.
			j.RetiredAt = now
			return e.save()
		}
		fresh := false
		for _, r := range s.Requests {
			if r.PR == p.Number && r.Head == p.Head && r.Actor == cfg.senderFor(p.Author) && e.freshReviewRequest(r) {
				fresh = true
				break
			}
		}
		if !fresh {
			return nil
		}
	}
	if cfg.Lifecycle.Enabled && p.Open {
		d := e.delivery(p.Number)
		if d == nil || d.Phase != "review" || p.Head != d.Head || p.Base != d.Base {
			return nil
		}
	}
	sender := cfg.senderFor(p.Author)
	active := p.Open && p.Assigned && sender != "" && (j == nil || !j.Revoked || reassign)
	if sender != "" {
		cfg.Sender = sender
		cfg.Author = p.Author
	}
	// Preserve revocation while reconciling an already submitted write.
	if j != nil && !active && (j.Phase == "publishing" || j.Phase == "verified" || j.Phase == "superseded") && !j.Revoked {
		j.Revoked = true
		j.RetiredAt = now
		if err := e.save(); err != nil {
			return err
		}
	}
	if j != nil && j.Phase == "publishing" {
		r, ok := s.Reviews[evidenceKey(j.Number, j.Execution)]
		if !ok || r.Head != j.Head || r.Link == "" || j.ExpectedVerdict == "" || normalizedVerdict(r.Verdict) != j.ExpectedVerdict || j.PublicationDigest == "" || r.Digest != j.PublicationDigest {
			return uncertain
		}
		j.Link, j.Verdict, j.Phase, j.Ended = r.Link, r.Verdict, "verified", now
		if err := e.save(); err != nil {
			return err
		}
	}
	if j != nil && j.Phase == "verified" {
		if err := e.store.close(ctx, *j, j.Link); err != nil {
			return err
		}
		if err := e.notify(ctx, s, j, "verdict", "<@"+cfg.Sender+"> "+j.Link+" "+j.Head+" "+j.Verdict); err != nil {
			return err
		}
		j.Phase = "complete"
		if j.Revoked {
			j.Phase = "retired"
		}
		return e.save()
	}
	if j != nil && j.Phase == "superseded" {
		if err := e.store.close(ctx, *j, "head changed after worker exit"); err != nil {
			return err
		}
		if j.Revoked {
			j.Phase = "retired"
			return e.save()
		}
		j.Phase = "covered"
		if err := e.save(); err != nil {
			return err
		}
	}
	recovering := j != nil && j.Phase == "running"
	if recovering {
		if _, ok := e.worker.(bridge); !ok || j.Pull != p || !active {
			return interrupted
		}
	}
	// Before release the guest can only wait for a matching execution ID.
	// A broken control pipe or timeout leaves no permission to infer or publish.
	if j != nil && j.Phase == "starting" {
		id := key(j.Execution, "accept")
		if e.Writes[id] == "posting" && !s.Posts[id] {
			return uncertain
		}
		if !active || p.Head != j.Head || p.Base != j.Base {
			if err := e.store.close(ctx, *j, "superseded before release"); err != nil {
				return err
			}
			j.Phase = "waiting"
			j.Thread = ""
			j.Request = ""
		} else if r := s.Requests[j.Request]; !j.Inherited && (r.Head != p.Head || r.PR != p.Number || r.Thread != j.Thread || r.Actor != sender) {
			// The complete thread was read successfully. Retire this generation
			// without invalidating a newer replacement that already arrived.
			if err := e.store.close(ctx, *j, "request withdrawn before release"); err != nil {
				return err
			}
			j.Phase = "retired"
			j.RetiredAt = j.Started
			if j.RetiredAt.IsZero() {
				j.RetiredAt = now
			}
			return e.save()
		}
	}
	if !active {
		if j == nil {
			return nil
		}
		j.Phase = "retired"
		if j.RetiredAt.IsZero() {
			j.RetiredAt = now
		}
		if err := e.save(); err != nil {
			return err
		}
		return e.notify(ctx, s, j, "retired", "Coverage ended "+cfg.url(p.Number)+" "+j.Head)
	}
	if p.Empty {
		return nil
	}
	newReply := j != nil && j.Phase == "complete" && p.ReplyID != 0 && (p.ReplyID > j.ReplyID || p.ReplyID == j.ReplyID && p.ReplyKey != j.ReplyKey)
	if j == nil || reassign || newReply || j.Head != p.Head || j.Phase == "covered" || (j.Phase != "complete" && j.Base != p.Base) {
		next := &Job{Pull: p, Generation: 1, Phase: "waiting", Deadline: business(now, cfg.ReminderHours, cfg.Zone), Escalate: now.Add(time.Duration(cfg.EscalationHours) * time.Hour)}
		if j != nil {
			next.Generation = j.Generation + 1
			next.RetiredAt = j.RetiredAt
			if j.Phase == "complete" || j.Phase == "covered" {
				next.Thread, next.Request = j.Thread, j.Request
				next.Inherited = true
			}
		}
		next.Execution = key(cfg.Team, cfg.Repo, p.Number, cfg.Reviewer, p.Head, p.Base, next.Generation)
		next.Bead = "review-" + next.Execution
		if d := e.delivery(p.Number); d != nil {
			next.Parent = d.parent().Bead
			next.Depends = d.Previous
		}
		j = next
		e.Jobs[p.Number] = j
		if err := e.save(); err != nil {
			return err
		}
	}
	if j.Phase == "complete" {
		return nil
	}
	if j.Phase == "waiting" && !j.Inherited {
		j.Thread, j.Request = "", ""
	}
	if j.Thread == "" {
		for id, r := range s.Requests {
			if r.PR == p.Number && r.Head == p.Head && r.Actor == cfg.Sender && e.freshReviewRequest(r) && (j.Request == "" || id < j.Request) {
				j.Request, j.Thread = id, r.Thread
			}
		}
		if j.Thread == "" {
			if cfg.secondary {
				return nil
			}
			if e.Backlog.pending() || e.feed.discoveryPending(e.Mentions) || e.feed.githubDeferred(p.Number) {
				return nil
			}
			if !now.Before(j.Escalate) {
				return e.notify(ctx, s, j, "escalate", fmt.Sprintf("<@%s> Resolve missing review request %s %s", cfg.Chief, cfg.url(p.Number), p.Head))
			}
			if !now.Before(j.Deadline) {
				return e.notify(ctx, s, j, "reminder", fmt.Sprintf("<@%s> Send review request %s %s", cfg.Sender, cfg.url(p.Number), p.Head))
			}
			return nil
		}
	}
	// Only associate requests revalidated for this exact generation.
	for id, r := range s.Requests {
		if r.PR == p.Number && r.Head == p.Head && r.Actor == sender && e.freshReviewRequest(r) {
			saved := e.Receipts[id]
			if saved.ID != "" && saved.Coverage == "" {
				saved.Coverage = j.Execution
				e.Receipts[id] = saved
			}
		}
	}
	if !now.Before(j.Escalate) {
		if err := e.notify(ctx, s, j, "escalate", fmt.Sprintf("<@%s> Resolve overdue review %s %s", cfg.Chief, cfg.url(p.Number), p.Head)); err != nil {
			return err
		}
	} else if !now.Before(j.Deadline) {
		if err := e.notify(ctx, s, j, "review-due", fmt.Sprintf("<@%s> Review overdue %s %s", cfg.Bot, cfg.url(p.Number), p.Head)); err != nil {
			return err
		}
	}
	if !recovering && j.Preparations >= 3 {
		return errors.New("preparation limit reached; inspect worker before retry")
	}
	if !recovering && (e.Runs >= cfg.MaxRuns || j.Attempts >= 3) {
		return errors.New("run limit reached; operator decision required")
	}
	if err := e.save(); err != nil {
		return err
	}
	if err := e.authorized(ctx, p.Number); err != nil {
		if errors.Is(err, changed) {
			return nil
		}
		return err
	}
	if err := e.ready(ctx); err != nil {
		return err
	}
	if !recovering {
		// The discussion may have changed while waiting for Slack. Persist
		// the exact snapshot this attempt revalidates before release.
		j.Pull = p
		j.Phase = "starting"
		j.Started = now
		j.PreparationFailure = ""
	}
	if err := e.save(); err != nil {
		return err
	}
	// Starting is the durable claim intent. Reclaim by the deterministic
	// bead ID on restart, or reconcile it before superseding this job.
	if err := workerOwnership(ctx, e.store, *j); err != nil {
		return err
	}
	work, cancel := context.WithTimeout(ctx, time.Duration(cfg.TimeoutSeconds)*time.Second)
	defer cancel()
	check := func() (Snapshot, error) {
		snap, err := e.source.confirm(work, j)
		if observed, ok := snap.Pulls[p.Number]; ok && (!observed.Open || !observed.Assigned || observed.Author != p.Author) {
			j.Revoked = true
			j.RetiredAt = e.now().UTC()
			if saveErr := e.save(); saveErr != nil {
				return snap, saveErr
			}
			return snap, changed
		}
		if err != nil {
			return snap, err
		}
		if err := e.authorized(work, p.Number); err != nil {
			return snap, err
		}
		if snap.Pulls[p.Number] != p || e.paused() {
			return snap, changed
		}
		if !j.Inherited {
			if r := snap.Requests[j.Request]; r.Head != p.Head || r.PR != p.Number || r.Thread != j.Thread || r.Actor != cfg.Sender {
				return snap, changed
			}
		}
		if err := e.ready(work); err != nil {
			return snap, err
		}
		return snap, e.store.verify(work, *j)
	}
	input := *j
	if svc, ok := e.source.(service); ok {
		svc.Author = cfg.Author
		if p.ReplyID > 0 {
			reply, err := svc.discussion(work, p.Number, p.Head)
			if err != nil {
				return err
			}
			if reply.ID != p.ReplyID || key(reply.Body) != p.ReplyKey {
				return changed
			}
			input.discussion = reply.Body
		}
		if d := e.delivery(p.Number); d != nil {
			issue, auth, err := svc.authorize(work, d.Issue)
			if err != nil {
				return err
			}
			if auth != d.Authorization {
				return changed
			}
			input.discussion += "\n" + issue.Title + "\n" + issue.Body
		}
		if len(input.discussion) > 100000 {
			return changed
		}
	}
	if !recovering {
		j.Preparations++
		if err := e.save(); err != nil {
			return err
		}
		input.Preparations = j.Preparations
	}
	r, err := e.worker.run(work, cfg, input, func() error {
		snap, err := check()
		if err != nil {
			return err
		}
		notice := "Accepted, watching " + cfg.url(p.Number) + " " + p.Head
		if j.Inherited {
			notice = "kind: status expects: none " + cfg.url(p.Number) + " " + p.Head
		}
		if !j.Inherited || !snap.Announcements[key(j.Thread, cfg.url(p.Number), p.Head)] {
			if err = e.notify(work, snap, j, "accept", notice); err != nil {
				return err
			}
		}
		return e.releaseReview(work, j)
	})
	if err != nil {
		if j.Phase == "starting" {
			j.PreparationFailure = "pre-release"
			var reason preparationError
			if errors.As(err, &reason) {
				j.PreparationFailure = string(reason)
			}
			if saveErr := e.save(); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	e.record(*j, cfg.Handle, cfg.Runtime, "reviewed", e.now())
	if j.Phase != "running" || !r.valid() {
		return interrupted
	}
	latest, err := check()
	if err != nil {
		if errors.Is(err, changed) && latest.Pulls[p.Number] != p {

			j.Phase = "superseded"
			j.Ended = e.now().UTC()
			if saveErr := e.save(); saveErr != nil {
				return saveErr
			}
		}
		return err
	}
	j.ExpectedVerdict = normalizedVerdict(r.Verdict)
	j.PublicationDigest = reviewDigest(reviewBody(*j, r))
	if err = e.beginPublication(work, j); err != nil {
		return err
	}
	return e.source.publish(work, *j, r)
}

// Both GitHub review loops release only after acceptance and a final
// ownership check. Recovery can read a checkpoint without charging again.
func (e *engine) releaseReview(ctx context.Context, j *Job) error {
	if j.Phase != "starting" && j.Phase != "running" {
		return invalid
	}
	if err := e.store.verify(ctx, *j); err != nil {
		return err
	}
	if e.paused() {
		return changed
	}
	if j.Phase == "starting" {
		// Older plan journals already counted the attempt during preparation.
		if j.Attempts == 0 {
			j.Attempts++
			e.Runs++
		}
		j.PreparationFailure = ""
		j.Phase = "running"
	}
	return e.save()
}

// The caller supplies the provider-specific digest before committing intent.
// A restart from publishing can only reconcile the remote write.
func (e *engine) beginPublication(ctx context.Context, j *Job) error {
	if j.Phase != "running" {
		return invalid
	}
	if err := retries(ctx).gate("github"); err != nil {
		return err
	}
	if e.paused() {
		return changed
	}
	j.Phase = "publishing"
	return e.save()
}
