package supervisor

import (
	"context"
	"maps"
	"slices"
)

// SlackBacklog contains only references for a bounded recovery pass. A
// timestamp survives longer than a provider pagination cursor.
type SlackBacklog struct {
	Latest  string
	Threads []string
	Retry   []string `json:",omitempty"`
}

type messageScan struct {
	singlePage      bool
	oldest          string
	observe         func(message)
	backlog         *SlackBacklog
	recent          bool
	satisfied       func() bool
	authorMarker    string
	root, timestamp string
}

func (b SlackBacklog) pending() bool { return b.Latest != "" || len(b.Threads) > 0 || len(b.Retry) > 0 }

// Once accepted, GitHub owns changes to a review. Revalidate only this
// assignment and its exact thread inside the worker's execution deadline.
func (s service) confirm(ctx context.Context, j *Job) (Snapshot, error) {
	snap := newSnapshot()
	if err := s.identity(ctx); err != nil {
		return snap, err
	}
	if err := s.detail(ctx, j.Number, snap); err != nil {
		return snap, err
	}
	if j.Thread == "" {
		return snap, changed
	}
	return snap, s.messages(ctx, snap, j.Thread)
}

func (s service) routeSlack(ctx context.Context, state *Journal, snap Snapshot) error {
	waiting := map[int]string{}
	// Never merge partial pages. Cache failures too, since one thread
	// can contain requests for several PRs or reappear in the backlog.
	threads := map[string]error{}
	readKnown := func(n int, thread string) {
		err, seen := threads[thread]
		if !seen {
			part := newSnapshot()
			part.Pulls = snap.Pulls
			err = s.messages(ctx, part, thread)
			threads[thread] = err
			if err == nil {
				if s.secondary {
					// A thread read revalidates existing admissions. Only the
					// direct mention handler may admit a secondary request.
					maps.DeleteFunc(part.Requests, func(id string, live Receipt) bool {
						r, ok := state.Receipts[id]
						return !ok || r.Actor != live.Actor || r.PR != live.PR || r.Thread != live.Thread || r.Head != "" && r.Head != live.Head
					})
				}
				maps.Copy(snap.Requests, part.Requests)
				maps.Copy(snap.Posts, part.Posts)
				maps.Copy(snap.Announcements, part.Announcements)
			}
		}
		if err != nil {
			snap.blocked[n] = err
		}
	}
	for n, p := range snap.Pulls {
		if state.native != nil && state.nativePR(n) {
			continue
		}
		if snap.blocked[n] != nil {
			continue
		}
		j := state.Jobs[n]
		if j != nil && j.Phase == "retired" {
			if s.Lifecycle.Enabled || j.RetiredAt.IsZero() {
				continue
			}
			j = nil // Never follow the previous assignment’s thread.
		}
		if j != nil && j.Thread != "" && (j.Phase != "waiting" || j.Inherited) {
			if j.Phase != "complete" || j.Pull != p {
				readKnown(n, j.Thread)
			}
			continue
		}
		if !p.Open || !p.Assigned || s.senderFor(p.Author) == "" || p.Empty {
			continue
		}
		if s.Lifecycle.Enabled {
			if d := state.delivery(n); d != nil && d.Thread != "" && d.Phase == "review" {
				readKnown(n, d.Thread)
			}
			continue
		}
		waiting[n] = p.Head
	}
	if len(waiting) == 0 {
		state.Backlog = SlackBacklog{}
		return nil
	}
	// A failed candidate is only blocking if no complete replacement exists.

	for _, r := range state.Receipts {
		if waiting[r.PR] != "" && state.Jobs[r.PR].freshRequest(r) && (r.Head == "" || waiting[r.PR] == r.Head) && r.Thread != "" {
			readKnown(r.PR, r.Thread)
			if live, ok := snap.Requests[r.ID]; ok && live.PR == r.PR && live.Head == waiting[r.PR] {
				delete(snap.blocked, r.PR)
				delete(waiting, r.PR)
			}
		}
	}
	outstanding := func() bool {
		for _, r := range snap.Requests {
			if waiting[r.PR] == r.Head && state.Jobs[r.PR].freshRequest(r) {
				delete(snap.blocked, r.PR)
				delete(waiting, r.PR)
			}
		}
		return len(waiting) > 0
	}
	if !outstanding() || state.feed != nil || s.secondary {
		state.Backlog = SlackBacklog{}
		return nil
	}
	batch := state.Backlog

	batch.Threads = slices.Clone(batch.Threads)
	if len(batch.Threads) > 0 {
		// A new top-level request must not wait behind historical threads.
		if err := s.readMessages(ctx, snap, "", &messageScan{recent: true}); err != nil {
			return err
		}
	} else {
		if err := s.readMessages(ctx, snap, "", &messageScan{backlog: &batch, satisfied: func() bool { return !outstanding() }}); err != nil {
			return err
		}
	}
	// Retry at most one failed parent per pass without pinning history pagination.
	batch.Retry = slices.Clone(batch.Retry)
	if len(batch.Retry) > 0 {
		batch.Threads = append([]string{batch.Retry[0]}, batch.Threads...)
		batch.Retry = batch.Retry[1:]
	}
	for count := 0; count < 4 && len(batch.Threads) > 0 && outstanding(); count++ {
		root := batch.Threads[0]
		if prior, read := threads[root]; read && prior != nil {
			if !slices.Contains(batch.Retry, root) {
				batch.Retry = append(batch.Retry, root)
			}
		} else if !read {
			part := newSnapshot()
			part.Pulls = snap.Pulls
			err := s.messages(ctx, part, root)
			threads[root] = err
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if !slices.Contains(batch.Retry, root) {
					batch.Retry = append(batch.Retry, root)
				}
			} else {
				maps.Copy(snap.Requests, part.Requests)
				maps.Copy(snap.Posts, part.Posts)
				maps.Copy(snap.Announcements, part.Announcements)
			}
		}
		batch.Threads = batch.Threads[1:]
	}
	if !outstanding() {
		batch = SlackBacklog{}
	}

	state.Backlog = batch
	return nil
}
