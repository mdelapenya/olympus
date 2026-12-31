package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/mdelapenya/olympus/internal/teamlan"
)

func (rt *selectedRuntime) runLoops(ctx context.Context, hub *githubInbox, diag io.Writer) error {
	var wg sync.WaitGroup
	var logs sync.Mutex
	report := func(scope string, err error) {
		if err == nil || ctx.Err() != nil {
			return
		}
		logs.Lock()
		defer logs.Unlock()
		code := "scope-held"
		if errors.Is(err, errExecutionProfile) {
			code = "native-execution-profile-unavailable"
		}
		if errors.Is(err, reconstore.ErrUnavailable) || errors.Is(err, reconstore.ErrUnknownCommit) {
			code = "store-unavailable"
		}
		fmt.Fprintln(diag, scope, code)
	}
	if rt.selector.Mode != "shadow" {
		group := &channelGroup{}
		for _, f := range rt.members {
			group.members = append(group.members, f)
		}
		wg.Go(func() { teamlan.Run(ctx, rt.root, lanMembers(map[string]*channelGroup{"selected": group})) })
	}
	if hub != nil {
		wg.Go(func() { hub.run(ctx, func(err error) { report("github-relay", err) }) })
	}
	loop := func(scope string, every time.Duration, wake <-chan struct{}, pass func(context.Context) error) {
		wg.Go(func() {
			runScopedRetry(ctx, every, wake, func() error {
				err := pass(ctx)
				report(scope, err)
				return err
			})
		})
	}
	for handle, member := range rt.members {
		scope := key(rt.owner.installation, handle)
		slackRetry := retryBook{}
		loop("slack/"+scope, time.Minute, member.wake, func(ctx context.Context) error {
			return rt.slackPass(withRetries(ctx, slackRetry), member)
		})
		if rt.selector.Mode != "shadow" {
			socketRetry := retryBook{}
			loop("slack-socket/"+scope, 5*time.Second, nil, func(ctx context.Context) error {
				return rt.slackSocketPass(withRetries(ctx, socketRetry), member)
			})
		}
		for repo := range rt.config.Members[handle].Readers {
			retry := retryBook{}
			loop("github/"+key(scope, repo), time.Minute, nil, func(ctx context.Context) error {
				s, _, err := rt.currentRepository(handle, repo)
				if err != nil {
					return err
				}
				err = rt.owner.scanPulls(withRetries(ctx, retry), s)
				if member.github != nil {
					return errors.Join(err, member.github.completeSelected(ctx, handle, repo))
				}
				return err
			})
		}
		if member.github != nil {
			loop("github-wake/"+scope, 5*time.Second, member.githubWake, func(ctx context.Context) error {
				s, _, err := rt.currentRepository(handle, member.policy.Repo)
				if err != nil {
					return err
				}
				e := engine{Journal: &Journal{reconciliation: rt.owner}, paused: func() bool { return false }}
				return e.consumeGithub(ctx, s, member)
			})
		}
		if rt.selector.Mode == "active" {
			loop("execution/"+scope, 2*time.Second, nil, func(ctx context.Context) error {
				return rt.executeMember(ctx, member)
			})
		}
	}
	wg.Wait()
	return nil
}

type selectedWork struct {
	assignment assignment.AssignmentKey
	event      assignment.Event
}

func (rt *selectedRuntime) executeMember(ctx context.Context, f *subscription) error {
	if rt.selector.Mode != "active" || !rt.selector.Dirty {
		return errSelected
	}
	member := rt.owner.member(f.policy.Handle)
	if err := rt.owner.drainRetirements(ctx, member); err != nil {
		return err
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return err
	}
	for _, row := range state.Records {
		if effect, ok := row.Value.(reconstore.ThreadEffect); ok &&
			(effect.Effect.State == assignment.EffectDispatched || effect.Effect.State == assignment.EffectAmbiguous) {
			return errors.Join(assignment.ErrHeld, rt.executeSlackOnly(ctx, f, state))
		}
	}
	var queued []selectedWork
	var problems error
	for k, row := range state.Assignments {
		if k.Member != member {
			continue
		}
		for _, attempt := range row.Attempts {
			switch attempt.State {
			case assignment.AttemptReserved, assignment.AttemptStarting, assignment.AttemptRunning, assignment.AttemptLocalStarted, assignment.AttemptAmbiguous:
				return rt.owner.recoverSelected(ctx, f.dir, attempt.Reservation, unsupportedGuestReceipt)
			}
		}
		if err := rt.retryReviewVerifications(ctx, row); err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if row.Retired {
			continue
		}
		for _, event := range row.Events {
			if event.State == assignment.EventQueued && event.Revision == row.Revision && event.Generation == row.Generation {
				queued = append(queued, selectedWork{k, event})
			}
		}
	}
	control := reconstore.Member{Member: member}
	if row, ok := state.Records[control.Key()].Value.(reconstore.Member); ok && row.Paused {
		return nil
	}
	slices.SortFunc(queued, func(a, b selectedWork) int {
		switch {
		case a.event.Sequence < b.event.Sequence:
			return -1
		case a.event.Sequence > b.event.Sequence:
			return 1
		default:
			return 0
		}
	})
	for _, work := range queued {
		if ctx.Err() != nil {
			return errors.Join(problems, ctx.Err())
		}
		row := state.Assignments[work.assignment]
		execute := rt.executeAdditional
		if work.assignment.Role == assignment.Reviewer && work.assignment.Phase == assignment.Implementation && work.assignment.Target.Kind == assignment.PR {
			execute = rt.executeReview
		}
		if stop, err := execute(ctx, f, row, work.event.Ref); stop {
			return err
		} else {
			problems = errors.Join(problems, err)
		}
	}
	return errors.Join(problems, rt.executeSlackOnly(ctx, f, state))
}
