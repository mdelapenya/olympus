package supervisor

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

// A full paginated snapshot detects edits and removals too. Do not retain
// comment text or compare a partial read with the last accepted snapshot.
type discussion struct {
	Digest  string
	Reviews []feedback
	Latest  time.Time
}

func (s service) discussionSnapshot(ctx context.Context, n int, pull bool, owner string) (discussion, error) {
	var d discussion
	paths := []string{fmt.Sprintf("%s/issues/%d/comments", s.repoURL(), n)}
	if pull {
		paths = append(paths, fmt.Sprintf("%s/%d/reviews", s.pulls(), n), fmt.Sprintf("%s/%d/comments", s.pulls(), n))
	}
	var items []string
	for _, path := range paths {
		rows, err := pages[feedback](ctx, s, path)
		if err != nil {
			return discussion{}, err
		}
		if strings.HasSuffix(path, "/reviews") {
			d.Reviews = rows
		}
		for _, r := range rows {
			login := r.User.Login
			if login == "" || login == s.Reviewer || login != owner && s.senderFor(login) == "" || r.State == "PENDING" {
				continue
			}
			if r.ID <= 0 {
				return discussion{}, unavailable
			}
			items = append(items, key(path, r.ID, login, r.Commit, r.State, r.Created, r.Submitted, r.Updated, r.Body))
			for _, at := range []time.Time{r.Created, r.Submitted, r.Updated} {
				if at.After(d.Latest) {
					d.Latest = at
				}
			}
		}
	}
	sort.Strings(items)
	d.Digest = key(s.Repo, n, pull, items)
	return d, nil
}

// The member lock excludes the native runner. An existing session without
// a baseline must see replies received while its last turn was running.
func observeDiscussion(dir string, st *SessionStatus, t *sessionTicket, d discussion) error {
	t.Discussion = d.Digest
	if st.State == "" || st.Discussion != "" || st.Started.IsZero() || d.Digest == "" {
		return nil
	}
	since := st.DiscussionSince
	if since.IsZero() {
		since = st.Started
	}
	if !d.Latest.Before(since.Truncate(time.Second)) {
		t.NewDiscussion = true
		return nil
	}
	st.Discussion = d.Digest
	return privatejson.WriteDurable(filepath.Join(dir, "sessions", st.Assignment+".json"), st, 0600)
}
func (t sessionTicket) discussionChanged(st SessionStatus) bool {
	return t.Discussion != "" && (t.NewDiscussion && st.Discussion == "" || st.Discussion != "" && t.Discussion != st.Discussion)
}
func (s service) issueDiscussion(ctx context.Context, n int) (discussion, error) {
	var i issue
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/issues/%d", s.repoURL(), n), nil, &i); err != nil {
		return discussion{}, err
	}
	if i.Number != n || len(i.Pull) > 0 || i.State != "open" {
		return discussion{}, nil
	}
	owned := i.User.Login == s.Reviewer || hasReviewer(i.Body, s.Reviewer)
	for _, l := range i.Labels {
		if strings.HasPrefix(l.Name, "owner:") && l.Name == "owner:"+s.Handle {
			owned = true
		}
	}
	if !owned {
		return discussion{}, nil
	}
	return s.discussionSnapshot(ctx, n, false, i.User.Login)
}
