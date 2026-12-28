package supervisor

import (
	"context"
	"slices"
)

// SlackBacklog contains only references for a bounded recovery pass. A
// timestamp survives longer than a provider pagination cursor.
type SlackBacklog struct {
	Latest  string
	Threads []string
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

func (b SlackBacklog) pending() bool { return b.Latest != "" || len(b.Threads) > 0 }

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
	threads := map[string]bool{}
	for n, p := range snap.Pulls {
		j := state.Jobs[n]
		if j != nil && j.Phase == "retired" {
			if s.Lifecycle.Enabled || j.RetiredAt.IsZero() {
				continue
			}
			j = nil // Never follow the previous assignment’s thread.
		}
		if j != nil && j.Thread != "" {
			if j.Phase != "complete" || j.Pull != p {
				threads[j.Thread] = true
			}
			continue
		}
		if !p.Open || !p.Assigned || s.senderFor(p.Author) == "" || p.Empty {
			continue
		}
		if s.Lifecycle.Enabled {
			if d := state.delivery(n); d != nil && d.Thread != "" && d.Phase == "review" {
				threads[d.Thread] = true
			}
			continue
		}
		waiting[n] = p.Head
	}
	for thread := range threads {
		if err := s.messages(ctx, snap, thread); err != nil {
			return err
		}
	}
	if len(waiting) == 0 {
		state.Backlog = SlackBacklog{}
		return nil
	}
	// Revalidate known matches before searching unrelated threads.
	for _, r := range state.Receipts {
		if waiting[r.PR] != "" && state.Jobs[r.PR].freshRequest(r) && (r.Head == "" || waiting[r.PR] == r.Head) && !threads[r.Thread] && r.Thread != "" {
			if err := s.messages(ctx, snap, r.Thread); err != nil {
				return err
			}
			threads[r.Thread] = true
			if live, ok := snap.Requests[r.ID]; ok && live.PR == r.PR && live.Head == waiting[r.PR] {
				delete(waiting, r.PR)
			}
		}
	}
	outstanding := func() bool {
		for _, r := range snap.Requests {
			if waiting[r.PR] == r.Head && state.Jobs[r.PR].freshRequest(r) {
				delete(waiting, r.PR)
			}
		}
		return len(waiting) > 0
	}
	if !outstanding() || state.feed != nil {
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
	for count := 0; count < 4 && len(batch.Threads) > 0 && outstanding(); count++ {
		if err := s.messages(ctx, snap, batch.Threads[0]); err != nil {
			return err
		}
		batch.Threads = batch.Threads[1:]
	}
	if !outstanding() {
		batch = SlackBacklog{}
	}

	state.Backlog = batch
	return nil
}
