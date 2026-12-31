package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/teamwatch"
)

type issue struct {
	Number             int
	Title, Body, State string
	Pull               json.RawMessage `json:"pull_request"`
	User               struct {
		Login string
		ID    int64
	}
	Labels  []struct{ Name string }
	Created time.Time `json:"created_at"`
	Updated time.Time `json:"updated_at"`
}

type pullState struct {
	Number        int
	State, Body   string
	Draft, Merged bool
	MergeSHA      string `json:"merge_commit_sha"`
	Mergeable     *bool
	Gate          string `json:"mergeable_state"`
	User          struct{ Login string }
	Head, Base    struct {
		Ref, SHA string
		Repo     struct {
			Name string `json:"full_name"`
		}
	}
}

type feedback struct {
	Submitted   time.Time `json:"submitted_at"`
	Created     time.Time `json:"created_at"`
	Updated     time.Time `json:"updated_at"`
	ID          int64
	State, Body string
	URL         string `json:"html_url"`
	Commit      string `json:"commit_id"`
	User        struct {
		Login string
		ID    uint64
	}
}

func (s service) repoURL() string { return github + "/repos/" + s.Repo }
func (s service) issueURL(number int) string {
	return fmt.Sprintf("https://github.com/%s/issues/%d", s.Repo, number)
}

func pages[T any](ctx context.Context, s service, path string) ([]T, error) {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	var all []T
	for n := 1; n <= 100; n++ {
		var batch []T
		if err := s.api(ctx, s.github, fmt.Sprintf("%s%sper_page=100&page=%d", path, separator, n), nil, &batch); err != nil {
			return nil, err
		}
		if batch == nil {
			return nil, unavailable
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			return all, nil
		}
	}
	return nil, unavailable
}

func (s service) eligible(i issue) bool {
	l := s.Lifecycle
	if i.Number <= 0 || i.State != "open" || len(i.Pull) != 0 || i.User.Login != l.Requester || i.User.ID != l.RequesterID || !i.Created.After(s.Since) || i.Updated.Before(i.Created) {
		return false
	}
	for _, label := range i.Labels {
		if label.Name == l.Label {
			return true
		}
	}
	return false
}

// A human must both originate and opt in the issue. Re-reading the latest
// label event prevents a collaborator from reusing a revoked authorization.
func (s service) authorize(ctx context.Context, n int) (issue, int64, error) {
	return s.authorization(ctx, n, nil)
}

func (s service) authorization(ctx context.Context, n int, listed *issue) (issue, int64, error) {
	var i issue
	path := s.repoURL() + "/issues/" + strconv.Itoa(n)
	if err := s.api(ctx, s.github, path, nil, &i); err != nil {
		return i, 0, err
	}
	if i.Number != n || i.State != "open" && i.State != "closed" {
		return i, 0, unavailable
	}
	if !s.eligible(i) {
		return i, 0, nil
	}
	type event struct {
		ID    int64
		Event string
		Actor struct {
			Login string
			ID    int64
		}
		Label struct{ Name string }
		At    time.Time `json:"created_at"`
	}
	events, err := pages[event](ctx, s, path+"/events")
	if err != nil {
		return i, 0, err
	}
	var last event
	for _, v := range events {
		if v.Label.Name == s.Lifecycle.Label && (v.Event == "labeled" || v.Event == "unlabeled") && v.ID > last.ID {
			last = v
		}
	}
	if last.Event != "labeled" || last.Actor.Login != s.Lifecycle.Requester || last.Actor.ID != s.Lifecycle.RequesterID || last.At.Before(i.Created) {
		return i, 0, nil
	}
	// Only initial enrollment lacks a pinned title and body. Reject a
	// newer update and re-read after pagination to catch concurrent edits.
	if listed != nil {
		if i.Updated.After(last.At) || !i.sameSnapshot(*listed) {
			return i, 0, nil
		}
		var current issue
		if err := s.api(ctx, s.github, path, nil, &current); err != nil {
			return i, 0, err
		}
		if !s.eligible(current) || !i.sameSnapshot(current) {
			return i, 0, nil
		}
	}
	return i, last.ID, nil
}

func (i issue) sameSnapshot(other issue) bool {
	return i.Number == other.Number && i.Created.Equal(other.Created) && i.Updated.Equal(other.Updated) && i.Title == other.Title && i.Body == other.Body
}

func (s service) matches(d *Delivery, p pullState) bool {
	return p.Number > 0 && (d.PR == 0 || p.Number == d.PR) && p.User.Login == s.Author && p.Head.Repo.Name == s.Repo && p.Base.Repo.Name == s.Repo && p.Head.Ref == d.Branch && p.Base.Ref == s.Lifecycle.Base && sha.MatchString(p.Head.SHA) && sha.MatchString(p.Base.SHA) && strings.Contains(p.Body, "<!-- olympus:"+d.ID+" -->") && slices.Contains(teamwatch.Reviewers(p.Body), strings.TrimSuffix(strings.ToLower(s.Reviewer), "[bot]"))
}
func (s service) pull(ctx context.Context, d *Delivery) (pullState, error) {
	var p pullState
	if err := s.api(ctx, s.github, s.pulls()+"/"+strconv.Itoa(d.PR), nil, &p); err != nil {
		return p, err
	}
	if !s.matches(d, p) || p.Head.SHA != d.Head {
		return p, changed
	}
	return p, nil
}
func (s service) findPR(ctx context.Context, d *Delivery) (int, error) {
	owner, _, _ := strings.Cut(s.Repo, "/")
	prs, err := pages[pullState](ctx, s, s.pulls()+"?state=all&head="+url.QueryEscape(owner+":"+d.Branch))
	if err != nil {
		return 0, err
	}
	if len(prs) == 0 {
		return 0, nil
	}
	if len(prs) != 1 || !s.matches(d, prs[0]) || prs[0].Head.SHA != d.Head {
		return 0, changed
	}
	return prs[0].Number, nil
}
func (s service) openPR(ctx context.Context, d *Delivery) error {
	body := fmt.Sprintf("Channel: Slack\nIssue: Closes #%d\nReviewers: @%s\n\n<!-- olympus:%s -->\n\n## Verification\n\nOperator check passed for tree %s at %s.\n", d.Issue, strings.TrimSuffix(s.Reviewer, "[bot]"), d.ID, d.Tree, d.Head)
	var p pullState
	if err := s.api(ctx, s.github, s.pulls(), map[string]string{"title": fmt.Sprintf("Address issue #%d", d.Issue), "head": d.Branch, "base": s.Lifecycle.Base, "body": body}, &p); err != nil {
		return err
	}
	if !s.matches(d, p) || p.Head.SHA != d.Head {
		return unavailable
	}
	return nil
}

// Only the most recent decisive verdict by the independent reviewer counts.
// A newer dismissal, comment requesting work, or head invalidates the gate.
func (s service) feedback(ctx context.Context, d *Delivery) (feedback, error) {
	rows, err := pages[feedback](ctx, s, fmt.Sprintf("%s/%d/reviews", s.pulls(), d.PR))
	if err != nil {
		return feedback{}, err
	}
	var latest feedback
	// Review and issue comment IDs belong to different sequences. Only
	// provider timestamps can order them. Never guess at a tied verdict.
	var latestAt time.Time
	var tied bool
	consider := func(candidate feedback, at time.Time) {
		if at.After(latestAt) {
			latest, latestAt, tied = candidate, at, false
		} else if at.Equal(latestAt) {
			tied = true
		}
	}
	for _, r := range rows {
		if r.User.Login != s.Reviewer || r.Commit != d.Head || r.State == "COMMENTED" || r.State == "PENDING" {
			continue
		}
		if r.Submitted.IsZero() || r.ID <= 0 || r.URL != s.url(d.PR)+"#pullrequestreview-"+strconv.FormatInt(r.ID, 10) {
			return feedback{}, unavailable
		}
		consider(r, r.Submitted)
	}
	comments, err := pages[feedback](ctx, s, fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), d.PR))
	if err != nil {
		return feedback{}, err
	}
	for _, c := range comments {
		if c.User.Login != s.Reviewer || !strings.HasPrefix(c.Body, "/olympus fix "+d.Head+"\n") {
			continue
		}
		if c.ID <= 0 || c.URL != s.url(d.PR)+"#issuecomment-"+strconv.FormatInt(c.ID, 10) || c.Created.IsZero() || !c.Updated.IsZero() && c.Updated.Before(c.Created) {
			return feedback{}, unavailable
		}
		at := c.Created
		if !c.Updated.IsZero() {
			at = c.Updated
		}
		c.State = "CHANGES_REQUESTED"
		c.Commit = d.Head
		consider(c, at)
	}
	if tied {
		return feedback{}, unavailable
	}
	return latest, nil
}
func (s service) gate(ctx context.Context, d *Delivery, p pullState) (bool, error) {
	if d.Head != d.Checked || !sha.MatchString(d.Head) || !sha.MatchString(d.Base) || !s.Lifecycle.AutoMerge || p.State != "open" || p.Draft || p.Merged || p.Head.SHA != d.Checked || p.Base.SHA != d.Base || p.Mergeable == nil || !*p.Mergeable || p.Gate != "clean" {
		return false, nil
	}
	if s.Lifecycle.CheckName != "" {
		var checks struct {
			Total int `json:"total_count"`
			Runs  []struct {
				Name, Status, Conclusion string
				Head                     string `json:"head_sha"`
				App                      struct{ ID int64 }
			} `json:"check_runs"`
		}
		if err := s.api(ctx, s.github, s.repoURL()+"/commits/"+d.Head+"/check-runs?per_page=100&filter=latest", nil, &checks); err != nil {
			return false, err
		}
		if checks.Total != len(checks.Runs) {
			return false, unavailable
		}
		found := 0
		for _, r := range checks.Runs {
			if r.Name == s.Lifecycle.CheckName && r.App.ID == s.Lifecycle.CheckAppID {
				if r.Head != d.Head || r.Status != "completed" || r.Conclusion != "success" {
					return false, nil
				}
				found++
			}
		}
		if found != 1 {
			return false, nil
		}
	}
	return true, nil
}
func (s service) merge(ctx context.Context, d *Delivery) error {
	var result struct {
		Merged bool
		SHA    string
	}
	err := s.call(ctx, s.github, "PUT", fmt.Sprintf("%s/%d/merge", s.pulls(), d.PR), map[string]string{"sha": d.Head, "merge_method": "squash"}, &result)
	if err != nil {
		return err
	}
	if !result.Merged || !sha.MatchString(result.SHA) {
		return uncertain
	}
	return nil
}

// An author can request another look at the same head in the PR discussion.
// Never interpret arbitrary comments, bots or an older head as a new request.
func (s service) discussion(ctx context.Context, n int, head string) (feedback, error) {
	rows, err := pages[feedback](ctx, s, fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), n))
	if err != nil {
		return feedback{}, err
	}
	var last feedback
	for _, c := range rows {
		if c.User.Login == s.Author && c.ID > last.ID && c.URL == s.url(n)+"#issuecomment-"+strconv.FormatInt(c.ID, 10) && strings.HasPrefix(c.Body, "/olympus review "+head+"\n") {
			last = c
		}
	}
	return last, nil
}
