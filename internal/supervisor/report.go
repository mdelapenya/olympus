package supervisor

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

// Report is the only supervisor data exposed to Observatory. Never serialize
// the private journal, provider payloads, worker output or transport paths.
type Report struct {
	Reconciliation *ReconciliationSummary `json:"reconciliation,omitempty"`
	At             time.Time              `json:"at"`
	LastScan       time.Time              `json:"lastScan"`
	NextScan       time.Time              `json:"nextScan"`
	Paused         bool                   `json:"paused"`
	Degraded       bool                   `json:"degraded"`
	Providers      retryBook              `json:"providers,omitempty"`
	Requests       []RequestStatus        `json:"requests,omitempty"`
	Work           []Summary              `json:"work"`
}
type Summary struct {
	Role     string `json:"role,omitempty"`
	Stage    string `json:"stage,omitempty"`
	Repo     string `json:"repo,omitempty"`
	Owner    string `json:"owner"`
	Phase    string `json:"phase"`
	Head     string `json:"head,omitempty"`
	Issue    int    `json:"issue,omitempty"`
	PR       int    `json:"pr,omitempty"`
	Attempts int    `json:"attempts"`
}

func (j *Journal) report(path string, paused bool) error {
	r := Report{At: time.Now().UTC(), LastScan: j.LastScan, NextScan: j.NextScan, Paused: paused, Degraded: j.Problem != ""}
	r.Providers = j.Providers
	j.refreshReviews(filepath.Dir(path))
	r.Requests = j.requests(r.At)
	if len(r.Requests) > 100 {
		r.Requests = r.Requests[:100]
	}
	sessionIssue := 0
	dir := filepath.Dir(path)
	if g, err := sessionConfig(dir, j.Policy); err == nil && g != nil {
		st, err := readSession(dir, j.Policy, *g)
		if err == nil && st.State != "" {
			phase := st.State
			if phase == "interrupted" || phase == "launch-failed" {
				phase = "blocked"
			}
			sessionIssue = g.Issue
			r.Work = append(r.Work, Summary{Repo: g.Repo, Owner: g.Member, Phase: phase, Issue: g.Issue, PR: j.linkedPR(*g), Attempts: st.Turns})
		}
	}
	for _, d := range j.Issues {
		r.Work = append(r.Work, Summary{Repo: j.Policy.Repo, Owner: j.Policy.Lifecycle.Writer, Phase: d.Phase, Head: d.Head, Issue: d.Issue, PR: d.PR, Attempts: d.Attempts})
	}
	for _, m := range j.Mentions {
		if m != nil && m.Phase != "complete" && m.Phase != "retired" && m.Phase != "dispatched" {
			r.Work = append(r.Work, Summary{Owner: j.Policy.Handle, Phase: m.Phase, Attempts: m.Attempts})
		}
	}
	for _, plan := range j.Plans {
		r.Work = append(r.Work, Summary{Repo: j.Policy.Repo, Owner: j.Policy.Handle, Phase: plan.Phase, Head: plan.Head, Issue: plan.Issue, Attempts: plan.Attempts})
	}
	add := func(repo string, jobs map[int]*Job) {
		for _, job := range jobs {
			if job == nil {
				continue
			}
			phase := job.Phase
			if phase == "running" && job.ReviewInterrupted {
				phase = "blocked"
			}
			r.Work = append(r.Work, Summary{Repo: repo, Owner: j.Policy.Handle, Phase: phase, Head: job.Head, PR: job.Number, Attempts: job.Attempts})
		}
	}
	add(j.Policy.Repo, j.Jobs)
	addSessions := func(repo string, sessions map[int]ReviewSession) {
		for n, v := range sessions {
			phase := v.Status.State
			switch phase {
			case "":
				phase = "starting"
			case "interrupted", "launch-failed":
				phase = "blocked"
			}
			r.Work = append(r.Work, Summary{Owner: j.Policy.Handle, Repo: repo, PR: n, Head: v.Head, Phase: phase, Attempts: v.Status.Turns})
		}
	}
	addSessions(j.Policy.Repo, j.ReviewSessions)
	for _, st := range j.ThreadSessions {
		phase := st.State
		if phase == "" {
			phase = "starting"
		}
		if phase == "interrupted" || phase == "launch-failed" {
			phase = "blocked"
		}
		r.Work = append(r.Work, Summary{Owner: j.Policy.Handle, Repo: j.Policy.Repo, Phase: phase, Attempts: st.Turns})
	}
	for n, job := range j.Implementations {
		if n == sessionIssue {
			continue
		}
		if job == nil {
			continue
		}
		phase := job.Phase
		if phase == "running" && job.ReviewInterrupted {
			phase = "blocked"
		}
		r.Work = append(r.Work, Summary{Repo: j.Policy.Repo, Owner: j.Policy.Handle, Issue: n, Phase: phase, Head: job.Head, Attempts: job.Attempts})
	}
	for repo, st := range j.Repositories {
		if st != nil {
			add(repo, st.Jobs)
			addSessions(repo, st.ReviewSessions)
		}
	}
	sort.Slice(r.Work, func(i, k int) bool {
		a, b := r.Work[i], r.Work[k]
		if a.Issue != b.Issue {
			return a.Issue > b.Issue
		}
		if a.PR == b.PR {
			return a.Repo < b.Repo
		}
		return a.PR > b.PR
	})
	if len(r.Work) > 100 {
		r.Work = r.Work[:100]
	}
	return privatejson.Write(path, r, 0600)
}

func ReadReport(path string) *Report {
	if !filepath.IsAbs(path) {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 128<<10 {
		return nil
	}
	data, err := os.ReadFile(path)
	var r Report
	if err != nil || json.Unmarshal(data, &r) != nil || r.At.IsZero() || len(r.Work) > 100 {
		return nil
	}
	if x := r.Reconciliation; x != nil && x.Mode != "active" && x.Mode != "shadow" && x.Mode != "delivery-only" {
		return nil
	}
	for provider, h := range r.Providers {
		if provider != "slack" && provider != "github" {
			return nil
		}
		switch h.Reason {
		case "authentication", "identity-mismatch", "outage", "unreachable", "rate-limited":
		default:
			return nil
		}
	}
	if len(r.Requests) > 100 {
		return nil
	}
	validRepo := func(s string) bool {
		owner, repo, _ := strings.Cut(s, "/")
		return s == "" || name.MatchString(owner) && name.MatchString(repo) && !strings.Contains(s, "..")
	}
	for _, q := range r.Requests {
		if !validRepo(q.Repo) {
			return nil
		}
		if !name.MatchString(q.Reference) || q.PR <= 0 || actions[q.State] != q.Action || q.Action == "" || q.Execution != "" && !name.MatchString(q.Execution) {
			return nil
		}
	}
	for _, item := range r.Work {
		if !validRepo(item.Repo) || !name.MatchString(item.Owner) || item.Head != "" && !sha.MatchString(item.Head) || item.Issue < 0 || item.PR < 0 {
			return nil
		}
		if item.Role != "" && item.Role != "author" && item.Role != "reviewer" ||
			item.Stage != "" && item.Stage != "implementation" && item.Stage != "plan" {
			return nil
		}
		switch item.Phase {
		case "finished", "event", "dispatched", "queued", "implement", "author-running", "staged", "pushed", "opening", "verification", "request", "review", "merging", "cleanup", "closing", "complete", "blocked", "failed", "cancelled", "waiting", "starting", "running", "publishing", "verified", "superseded", "covered", "retired":
		default:
			return nil
		}
	}
	return &r
}

// A single subscriber reads atomic journal snapshots. Slow exports coalesce
// and cannot block a checkpoint or turn a committed write into a failure.
type reportStream struct {
	updates chan struct{}
	done    chan struct{}
}

func startReports(journal, path string, paused func() bool) *reportStream {
	r := &reportStream{make(chan struct{}, 1), make(chan struct{})}
	go func() {
		defer close(r.done)
		failed := false
		for {
			_, open := <-r.updates
			var snapshot Journal
			err := readPrivate(journal, &snapshot)
			if err == nil {
				err = snapshot.report(path, !open || paused())
			}
			if err != nil && !failed && !os.IsNotExist(err) {
				log.Print("supervisor could not refresh Observatory report")
			}
			failed = err != nil
			if !open {
				return
			}
		}
	}()
	return r
}
func (r *reportStream) refresh() {
	select {
	case r.updates <- struct{}{}:
	default:
	}
}
func (r *reportStream) stop() {
	close(r.updates)
	<-r.done
}
