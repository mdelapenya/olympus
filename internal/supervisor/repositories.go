package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/wake"
)

// PR numbers, receipts and write intents belong to a repository. The member
// still has one inbox, publisher lock, run allowance and durable journal.
type RepositoryReviews struct {
	ReviewSessions map[int]ReviewSession `json:",omitempty"`
	Grant          string
	Receipts       map[string]Receipt
	Jobs           map[int]*Job
	Writes         map[string]string
	LastScan       time.Time
	Problem        string
}

func reviewPolicies(dir string, primary Policy) (map[string]Policy, error) {
	var grants map[string][]Candidate
	err := readPrivate(filepath.Join(dir, "review-repositories.json"), &grants)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil || grants == nil || !primary.GuestAPI || primary.Role != "engineer" || primary.PlansOnly || primary.Lifecycle.Enabled {
		return nil, invalid
	}
	routes := map[string]Policy{}
	seen := map[string]bool{strings.ToLower(primary.Repo): true}
	for repo, authors := range grants {
		if seen[strings.ToLower(repo)] || len(authors) == 0 || len(authors) > 9 || strings.Contains(repo, "..") {
			return nil, invalid
		}
		seen[strings.ToLower(repo)] = true
		p := primary
		p.Repo = repo
		p.secondary = true
		p.Author, p.Sender = authors[0].Login, authors[0].Bot
		p.AdditionalAuthors = [8]Candidate{}
		copy(p.AdditionalAuthors[:], authors[1:])
		p.PlanInbox = ""
		if !p.valid() {
			return nil, invalid
		}
		routes[repo] = p
	}
	return routes, nil
}

func (j *Journal) secondaryReview(m message, thread string, now time.Time) (Policy, Receipt, bool) {
	for repo, p := range j.routes {
		if m.User == "" || !addressed(m, p.Bot) {
			continue
		}
		for _, a := range p.AdditionalAuthors {
			if a.Bot == m.User {
				p.Sender = a.Bot
				break
			}
		}
		r, ok := p.request(m.User, m.Ts, thread, m.Text, now)
		if ok {
			return j.routes[repo], r, true
		}
	}
	return Policy{}, Receipt{}, false
}

func (j *Journal) routeReview(m message, thread string, now time.Time) (bool, error) {
	p, r, ok := j.secondaryReview(m, thread, now)
	if !ok {
		return false, nil
	}
	if j.Repositories == nil {
		j.Repositories = map[string]*RepositoryReviews{}
	}
	state := j.Repositories[p.Repo]
	if state == nil {
		state = newRepositoryReviews(p)
		j.Repositories[p.Repo] = state
	}
	if state.Grant != key(p) || state.Receipts == nil {
		return false, changed
	}
	if _, exists := state.Receipts[r.ID]; !exists {
		state.Receipts[r.ID] = r
	}
	return true, nil
}

func (e *engine) reviewRepositories(ctx context.Context, dir string) error {
	var names []string
	for repo, p := range e.routes {
		if e.Repositories[repo] == nil && len(e.feed.pendingScheduledObjects(repo, wake.PR)) > 0 {
			if e.Repositories == nil {
				e.Repositories = map[string]*RepositoryReviews{}
			}
			e.Repositories[repo] = newRepositoryReviews(p)
		}
	}
	for repo := range e.Repositories {
		if _, ok := e.routes[repo]; ok {
			names = append(names, repo)
		}
	}
	sort.Strings(names)
	var problems error
	for _, repo := range names {
		if e.paused() || ctx.Err() != nil {
			break
		}
		p := e.routes[repo]
		state := e.Repositories[repo]
		if state != nil && state.Grant != key(p) {
			problems = errors.Join(problems, fmt.Errorf("%s: review grant changed", repo))
			continue
		}
		if state == nil || state.Receipts == nil || state.Jobs == nil || state.Writes == nil {
			return invalid
		}
		for n, j := range state.Jobs {
			if j == nil || n != j.Number {
				return invalid
			}
		}
		client := slackwire.Client(&http.Client{Timeout: 30 * time.Second, Transport: providerBridge{path: filepath.Join(dir, "connect-provider"), guest: p.Guest, repo: repo}})
		svc := service{p, "guest", "guest", "guest", client}
		ready := func(ctx context.Context) error {
			if err := e.ready(ctx); err != nil {
				return err
			}
			current, err := reviewPolicies(dir, e.Policy)
			if err != nil || current[repo] != p {
				return changed
			}
			return nil
		}
		err := e.repositoryCycle(ctx, state, svc, ready)
		if errors.Is(err, invalid) {
			return err
		}
		state.Problem = ""
		if err != nil {
			state.Problem = err.Error()
			problems = errors.Join(problems, fmt.Errorf("%s: %w", repo, err))
		}
	}
	return problems
}

func (e *engine) repositoryCycle(ctx context.Context, state *RepositoryReviews, svc service, ready func(context.Context) error) error {
	child := *e
	child.source = svc
	child.ready = ready
	child.Journal = &Journal{feed: e.feed, primaryReviewPolicy: &e.Policy, native: e.native.secondary(svc.Policy), Mentions: e.Mentions, ReviewSessions: state.ReviewSessions, Policy: svc.Policy, Receipts: state.Receipts, Jobs: state.Jobs, Writes: state.Writes, History: e.History, Runs: e.Runs, Providers: e.Providers}
	child.save = func() error {
		state.ReviewSessions = child.ReviewSessions
		state.LastScan = child.LastScan
		e.History, e.Runs = child.History, child.Runs
		return e.save()
	}
	return child.cycle(ctx)
}

func newRepositoryReviews(p Policy) *RepositoryReviews {
	return &RepositoryReviews{Grant: key(p), Receipts: map[string]Receipt{}, Jobs: map[int]*Job{}, Writes: map[string]string{}}
}
