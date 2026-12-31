package supervisor

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/wake"
)

type targetThreadKey struct{}
type targetPRKey struct{}
type passKey struct{}
type dispatchKey struct{}

// A successful scan can skip individual sessions without failing other work.
// Share the deferrals across primary and secondary repository cycles.
type githubPass struct {
	deferred  map[githubObject]bool
	confirmed map[githubObject]time.Time
	author    *Journal
}
type githubObject struct {
	repo      string
	pr, issue int
}

func (p *githubPass) hold(repo string, pr, issue int) {
	if p.deferred == nil {
		p.deferred = map[githubObject]bool{}
	}
	if pr > 0 {
		p.deferred[githubObject{repo, pr, 0}] = true
	}
	if issue > 0 {
		p.deferred[githubObject{repo, 0, issue}] = true
	}
}
func (p *githubPass) complete(o githubObject, started time.Time) {
	if p.confirmed == nil {
		p.confirmed = map[githubObject]time.Time{}
	}
	p.confirmed[o] = started
}

func (p *githubPass) positivelyObserved(w githubWork) bool {
	o := githubObject{repo: w.Repository}
	if w.Item.Kind == wake.Issue {
		o.issue = w.Item.Number
	} else {
		o.pr = w.Item.Number
	}
	return p.confirmed[o].After(w.Deferred)
}

func (p *githubPass) held(w githubWork) bool {
	if w.Item.Kind == wake.Issue {
		return p.deferred[githubObject{w.Repository, 0, w.Item.Number}]
	}
	// Issue-only grants may discover their PR after a busy dispatch.
	if j := p.author; j != nil && w.Repository == j.Policy.Repo && (j.AuthorPR < 0 || j.AuthorPR == w.Item.Number) {
		return true
	}
	return p.deferred[githubObject{w.Repository, w.Item.Number, 0}]
}
func trackDispatch(ctx context.Context, hold func(*githubPass)) context.Context {
	if pass, ok := ctx.Value(passKey{}).(*githubPass); ok {
		return context.WithValue(ctx, dispatchKey{}, func() { hold(pass) })
	}
	return ctx
}

func pendingTarget(ctx context.Context) error {
	if hold, ok := ctx.Value(dispatchKey{}).(func()); ok {
		hold()
	}
	if targeted(ctx) {
		return interrupted
	}
	return nil
}

// An in-flight scanner can finish after a hint without having seen it.
// Require a scan begun later and delivered to this member's normal intake.
func (f *subscription) githubDeferred(n int) bool {
	if f == nil || f.github == nil {
		return false
	}
	h := f.github
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.state.Pending {
		if w.Member == f.policy.Handle && w.Repository == f.policy.Repo && w.Item.Kind == wake.PR && w.Item.Number == n && !f.consumed.After(w.Deferred) {
			return true
		}
	}
	return false
}

func (f *subscription) completeScheduled(started time.Time, mentions map[string]*Mention, pass githubPass) {
	h := f.github
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return
	}
	dirty := false
	for id, w := range h.state.Pending {
		if w.Member != f.policy.Handle || !started.After(w.Deferred) || !pass.positivelyObserved(w) || !h.authorized(w) || pass.held(w) {
			continue
		}
		// With optional reads disabled, only a successful baseline can
		// reconcile this generation. Keep failed targeted reads pending.
		r, _ := h.route(w.Item.Key)
		if !w.Scheduled && h.limits[r.Readers[w.Member]] != 0 {
			continue
		}
		delete(h.state.Pending, id)
		dirty = true
	}
	if dirty {
		_ = h.save()
	}
}

// Round-robin across objects, even when one route has no reading quota.
// Never hold the checkpoint mutex across provider or member calls.
func (f *subscription) nextGithub() (string, githubWork) {
	h := f.github
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return "", githubWork{}
	}
	var ids []string
	for id, w := range h.state.Pending {
		if w.Member == f.policy.Handle && !w.Scheduled && h.authorized(w) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return "", githubWork{}
	}
	slices.Sort(ids)
	i, found := slices.BinarySearch(ids, f.cursor)
	if found {
		i++
	}
	f.cursor = ids[i%len(ids)]
	return f.cursor, h.state.Pending[f.cursor]
}
func (e *engine) consumeGithub(ctx context.Context, s service, f *subscription) error {
	id, w := f.nextGithub()
	if id == "" {
		return nil
	}
	h := f.github
	if e.reconciliation != nil {
		return e.consumeReconciledGithub(ctx, s, f, id, w)
	}
	r, _ := h.route(w.Item.Key)
	p, err := f.repositoryPolicy(w.Repository)
	if err != nil || e.paused() || disabled(f.dir) {
		return changed
	}
	meter := githubMeter{h, r.Readers[w.Member]}
	if h.limits[meter.installation] == 0 {
		return inboxUnavailable
	}
	ctx = context.WithValue(ctx, meterKey{}, meter)
	// Optional failures must not change the baseline GitHub retry schedule.
	ctx = withRetries(ctx, retryBook{"github": retries(ctx)["github"]})
	scheduled := false
	err = e.withReviewConfig(ctx, f.dir, func() error {
		child := e
		if p.secondary {
			state := e.Repositories[p.Repo]
			if state == nil {
				if e.Repositories == nil {
					e.Repositories = map[string]*RepositoryReviews{}
				}
				state = newRepositoryReviews(p)
				e.Repositories[p.Repo] = state
			}
			if e.routes[p.Repo] != p || state.Grant != key(p) || state.Receipts == nil || state.Jobs == nil || state.Writes == nil {
				return changed
			}
			if w.Item.Kind != wake.PR {
				return nil
			}
			s = service{p, "guest", "guest", "guest", slackwire.Client(&http.Client{Timeout: 30 * time.Second, Transport: providerBridge{path: filepath.Join(f.dir, "connect-provider"), guest: p.Guest, repo: p.Repo}})}
			copy := *e
			child = &copy
			child.Journal = &Journal{Policy: p, primaryReviewPolicy: &e.Policy, native: e.native.secondary(p), Mentions: e.Mentions, ReviewSessions: state.ReviewSessions, Receipts: state.Receipts, Jobs: state.Jobs, Writes: state.Writes, launch: e.launch}
			child.save = func() error { state.ReviewSessions = child.ReviewSessions; return e.save() }
		}
		if err := s.verifyWakeRepository(ctx, w); err != nil {
			return err
		}
		if err := s.githubIdentity(ctx); err != nil {
			return err
		}
		var err error
		scheduled, err = child.targetGithub(ctx, s, f.dir, w.Item)
		return err
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil || e.paused() || disabled(f.dir) {
		return changed
	}
	if err = e.save(); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || h.state.Pending[id] != w {
		return nil
	}
	if scheduled {
		w.Scheduled = true
		w.Deferred = time.Now().UTC()
		h.state.Pending[id] = w
	} else {
		delete(h.state.Pending, id)
	}
	return h.save()
}

// The boolean identifies work reserved for ordinary reconciliation. No
// classification, model job, plan action or notice is run on a partial view.
func (e *engine) targetGithub(ctx context.Context, s service, dir string, item wake.Item) (bool, error) {
	n := item.Number
	pull := item.Kind == wake.PR
	g := e.session
	configured := g != nil && g.Scope == "team" && (!pull && g.Issue == n || pull && g.PR == n)
	scheduled := !pull && s.PlanInbox != ""
	if !pull {
		var row issue
		if err := s.api(ctx, s.github, s.issueURLPath(uint64(n)), nil, &row); err != nil {
			return false, err
		}
		if row.Number != n || row.State != "open" && row.State != "closed" || len(row.Pull) != 0 {
			return false, unavailable
		}
	}
	if pull && !s.PlansOnly {
		snap := newSnapshot()
		pr, err := s.pullFact(ctx, n, snap)
		if err != nil {
			return false, err
		}
		p := snap.Pulls[n]
		if err = e.reconcilePulls(snap); err != nil {
			return false, err
		}
		if g != nil && g.Scope == "team" && g.Role == "author" && g.PR == 0 && (g.ownsPull(s.Policy, pr) || e.linkedPR(*g) == n) {
			configured = true
			ctx = context.WithValue(ctx, targetPRKey{}, n)
		}
		if e.native != nil && e.nativePR(n) {
			if p.Open && p.Assigned && s.senderFor(p.Author) != "" && e.nativeDetailInterest(n) {
				if err = s.slackIdentity(ctx); err != nil {
					return false, err
				}
			}
			if err = e.nativeReviews(ctx, s, snap); err != nil {
				return false, err
			}
			v := e.ReviewSessions[n]
			if p.Open && p.Assigned && s.senderFor(p.Author) != "" && e.nativeDetailInterest(n) && (v.Request == "" || v.Head != p.Head || v.Status.Session == "") {
				return false, interrupted
			}
		} else if !configured && p.Open && p.Assigned && s.senderFor(p.Author) != "" && (!s.NewPRsOnly || !pr.Created.Before(s.Since)) {
			scheduled = true
		}
	}
	if configured {
		if err := s.slackIdentity(ctx); err != nil {
			return false, err
		}
		if err := e.dispatchSession(ctx, s, dir); err != nil {
			return false, err
		}
	}
	if e.native != nil && e.native.EventsSince != "" && len(e.ThreadSessions) > 0 {
		lock, err := sessionLock(dir)
		if err != nil {
			return false, interrupted
		}
		defer lock.Close()
		e.refreshReviews(dir)
		for thread, st := range e.ThreadSessions {
			if pull && st.PR == n || !pull && st.Issue == n {
				if err = e.threadFeedback(context.WithValue(ctx, targetThreadKey{}, thread), s, dir, lock); err != nil {
					return false, err
				}
			}
		}
	}
	return scheduled, nil
}

func (f *subscription) pendingScheduledObjects(repo, kind string) []githubWork {
	if f == nil || f.github == nil {
		return nil
	}
	h := f.github
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []githubWork
	for _, w := range h.state.Pending {
		if w.Member != f.policy.Handle || w.Repository != repo || w.Item.Kind != kind || !h.authorized(w) {
			continue
		}
		route, _ := h.route(w.Item.Key)
		if w.Scheduled || h.limits[route.Readers[w.Member]] == 0 {
			out = append(out, w)
		}
	}
	return out
}

func (s service) verifyWakeRepository(ctx context.Context, w githubWork) error {
	var meta struct {
		ID   int64
		Name string `json:"full_name"`
	}
	if err := s.api(ctx, s.github, s.repoURL(), nil, &meta); err != nil {
		return err
	}
	if meta.ID != w.Item.RepositoryID || meta.Name != s.Repo || s.Repo != w.Repository {
		return changed
	}
	return nil
}
