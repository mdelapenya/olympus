package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type selectedSlackCheckpoint struct {
	Backlog SlackBacklog
	Threads map[string]ReplyCursor
}

func (rt *selectedRuntime) slackEngine(f *subscription) *engine {
	return &engine{
		Journal: &Journal{reconciliation: rt.owner, feed: f},
		now:     time.Now, paused: func() bool { return false }, save: func() error { return nil },
	}
}

func (rt *selectedRuntime) slackPass(ctx context.Context, f *subscription) error {
	s, primary, err := rt.currentRepository(f.policy.Handle, f.policy.Repo)
	if err != nil {
		return err
	}
	cfg, err := readMentionConfig(f.dir, primary)
	if err != nil {
		return err
	}
	ctx = context.WithValue(ctx, slackEnrollmentContext{}, cfg)
	if membership, err := s.slackMembership(ctx); err != nil || membership != reconpolicy.Verified {
		return errors.Join(unavailable, err)
	}
	e := rt.slackEngine(f)
	native, nativeErr := reviewConfig(f.dir, primary)
	routes, routeErr := reviewPolicies(f.dir, primary)
	e.native, e.routes = native, routes
	historyErr := rt.slackHistory(ctx, e, s, cfg)
	pendingErr := rt.slackPending(ctx, e, s, f)
	return errors.Join(nativeErr, routeErr, historyErr, pendingErr)
}

func (rt *selectedRuntime) slackHistory(ctx context.Context, e *engine, s service, cfg mentionConfig) error {
	scope := reconstore.ScanScope{Provider: "slack", Identity: key(rt.owner.installation, s.Handle, s.Bot),
		Workspace: s.Workspace, Channel: s.Channel, Endpoint: "channel-history", Filters: key(cfg.Since, cfg.Senders)}
	token, err := rt.owner.writer.AllocateRead(ctx, scope)
	if err != nil {
		return err
	}
	state, versions, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{scope.Key()}})
	if err != nil {
		return err
	}
	row := state.Records[scope.Key()]
	cursor, ok := row.Value.(reconstore.ScanCursor)
	if !ok || cursor.Allocated != token.Sequence {
		return reconstore.ErrConflict
	}
	if cursor.Continuation != "" {
		var before selectedSlackCheckpoint
		if json.Unmarshal([]byte(cursor.Continuation), &before) != nil {
			return reconstore.ErrInvalid
		}
		e.MentionBacklog, e.ReplyCursors = before.Backlog, before.Threads
	}
	batches := map[reconstore.RecordKey]reconstore.Fanout{}
	passErr := e.scanMentions(ctx, s, cfg.Since, func(m message, _ string) {
		if !addressed(m, s.Bot) || !slackTime(m.Ts).After(slackTime(cfg.Since)) || !slackRosterID.MatchString(m.User) {
			return
		}
		batch, _, err := e.slackFanout(s, m)
		if err == nil {
			batches[batch.Delivery.Key()] = batch
		}
	})
	change := reconstore.Delta{Reads: []reconstore.ReadToken{token}}
	for _, batch := range batches {
		change.Fanout = append(change.Fanout, batch)
	}
	// The backlog and thread projection are recovery continuations. Each
	// stable thread keeps its own coverage when an independent read fails.
	// An incomplete channel page must retain its old coverage watermark.
	checkpoint, err := json.Marshal(selectedSlackCheckpoint{e.MentionBacklog, e.ReplyCursors})
	if err != nil {
		return err
	}
	cursor.Continuation = string(checkpoint)
	if passErr == nil && !e.MentionBacklog.pending() && !e.slackHistoryIncomplete {
		cursor.Covered = token.Sequence
		cursor.Checkpoint = cursor.Continuation
		cursor.Proof = reconciliationDigest("slack-history-covered", scope.Identity, fmt.Sprint(token.Sequence), cursor.Checkpoint)
	}
	change.Records = append(change.Records, reconstore.Row{Value: cursor, Version: row.Version + 1})
	id := reconciliationDigest("slack-history-checkpoint", scope.Identity, fmt.Sprint(token.Sequence))
	err = rt.owner.writeSlackBatch(ctx, id, reconstore.Expect{VersionSet: versions}, change, nil)
	return errors.Join(passErr, err)
}

func (rt *selectedRuntime) slackSocketPass(ctx context.Context, f *subscription) error {
	if rt.selector.Mode == "shadow" {
		return nil
	}
	s, primary, err := rt.currentRepository(f.policy.Handle, f.policy.Repo)
	if err != nil {
		return err
	}
	cfg, err := readMentionConfig(f.dir, primary)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(f.dir, "connect-inbox")); os.IsNotExist(err) {
		return nil
	}
	if err := s.slackIdentity(ctx); err != nil {
		return err
	}
	if err := rt.slackSocket(ctx, rt.slackEngine(f), s, cfg, f.dir); err != nil {
		return err
	}
	return nil
}

func (rt *selectedRuntime) socketScope(s service, cfg mentionConfig) reconstore.ScanScope {
	return reconstore.ScanScope{Provider: "slack", Identity: key(rt.owner.installation, s.Handle, s.Bot), Workspace: s.Workspace,
		Channel: s.Channel, Endpoint: "socket-snapshot", Filters: key(cfg.Since)}
}

func (rt *selectedRuntime) slackSocket(ctx context.Context, e *engine, s service, cfg mentionConfig, dir string) error {
	path := filepath.Join(dir, "connect-inbox")
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := transport(check, path, s.Guest).Output()
	if err != nil {
		return unavailable
	}
	return rt.acceptSocket(ctx, e, s, cfg, raw)
}

// Socket Mode's guest reader exposes an immutable snapshot. The supervisor
// stores the exact revision only after matching every eligible reference and
// committing its typed delivery. Re-reading a snapshot is idempotent.
func (rt *selectedRuntime) acceptSocket(ctx context.Context, e *engine, s service, cfg mentionConfig, raw []byte) error {
	if rt.selector.Mode == "shadow" {
		return errSelected
	}
	var box inbox
	if len(raw) > 1<<20 || json.Unmarshal(raw, &box) != nil {
		return unavailable
	}
	scope := rt.socketScope(s, cfg)
	state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{scope.Key()}})
	if err != nil {
		return err
	}
	if cursor, ok := state.Records[scope.Key()].Value.(reconstore.ScanCursor); ok && box.Revision != "" && cursor.Checkpoint == box.Revision {
		return nil
	}
	var problems error
	batches := map[reconstore.RecordKey]reconstore.Fanout{}
	for _, ref := range box.Refs {
		if ref.Channel != s.Channel || !slackTime(ref.Ts).After(slackTime(cfg.Since)) {
			continue
		}
		m, found, err := exactSlackInput(ctx, s, ref.Thread, ref.Ts)
		if err != nil || !found || ref.User != m.User {
			problems = errors.Join(problems, unavailable, err)
			continue
		}
		batch, _, err := e.slackFanout(s, m)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		batches[batch.Delivery.Key()] = batch
	}
	if len(batches) == 0 && (problems != nil || box.Revision == "") {
		return problems
	}
	token, err := rt.owner.writer.AllocateRead(ctx, scope)
	if err != nil {
		return errors.Join(problems, err)
	}
	state, versions, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{scope.Key()}})
	if err != nil {
		return errors.Join(problems, err)
	}
	row := state.Records[scope.Key()]
	cursor, ok := row.Value.(reconstore.ScanCursor)
	if !ok || cursor.Allocated != token.Sequence {
		return errors.Join(problems, reconstore.ErrConflict)
	}
	delta := reconstore.Delta{Reads: []reconstore.ReadToken{token}}
	for _, batch := range batches {
		delta.Fanout = append(delta.Fanout, batch)
	}
	if problems == nil && len(box.Revision) == 64 && cursor.Checkpoint != box.Revision {
		cursor.Checkpoint, cursor.Covered = box.Revision, token.Sequence
		cursor.Proof = reconciliationDigest("slack-socket-covered", scope.Identity, box.Revision)
		delta.Records = append(delta.Records, reconstore.Row{Value: cursor, Version: row.Version + 1})
	}
	id := reconciliationDigest("slack-socket-snapshot", scope.Identity, fmt.Sprint(token.Sequence))
	commitErr := rt.owner.writeSlackBatch(ctx, id, reconstore.Expect{VersionSet: versions}, delta, nil)
	if commitErr == nil && len(batches) > 0 && e.feed != nil {
		signalMember(e.feed.wake)
	}
	return errors.Join(problems, commitErr)
}

func exactSlackInput(ctx context.Context, s service, root, ts string) (message, bool, error) {
	if slackTime(root).IsZero() || slackTime(ts).Before(slackTime(root)) {
		return message{}, false, unavailable
	}
	var found message
	rootSeen := false
	err := s.readMessages(ctx, newSnapshot(), root, &messageScan{oldest: "0", observe: func(m message) {
		rootSeen = rootSeen || m.Ts == root
		if m.Ts == ts {
			found = m
			if ts != root {
				found.Thread = root
			}
		}
	}})
	if err != nil || !rootSeen {
		return message{}, false, errors.Join(err, unavailable)
	}
	return found, found.Ts != "", nil
}

func (rt *selectedRuntime) slackPending(ctx context.Context, e *engine, s service, f *subscription) error {
	member := rt.owner.member(s.Handle)
	state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return err
	}
	// Only exact pins can turn an unbound, ordinary input into a work request.
	pin, pinErr := readSlackWorkPin(f.dir, s.Policy)
	var pending []reconstore.Recipient
	for _, row := range state.Records {
		rec, ok := row.Value.(reconstore.Recipient)
		if ok && rec.Member == member && rec.Delivery.Source.Slack.Valid() && rec.State == assignment.EventPending && (!provisionalSlackRoute(rec.Reason) || reclassifyGenericThread(state, rec, pin)) {
			pending = append(pending, rec)
		}
	}
	slices.SortFunc(pending, func(a, b reconstore.Recipient) int {
		x, y := a.Key().ID, b.Key().ID
		return bytes.Compare(x[:], y[:])
	})
	first, found := slices.BinarySearchFunc(pending, f.slackRecipientCursor, func(a reconstore.Recipient, target assignment.Digest) int {
		x := a.Key().ID
		return bytes.Compare(x[:], target[:])
	})
	if found {
		first++
	}
	problems := pinErr
	for n := 0; n < min(8, len(pending)); n++ {
		rec := pending[(first+n)%len(pending)]
		f.slackRecipientCursor = rec.Key().ID
		source := rec.Delivery.Source.Slack
		m, found, err := exactSlackInput(ctx, s, source.RootTS, source.MessageTS)
		if err != nil {
			problems = errors.Join(problems, err)
			continue
		}
		if !found || slackReviewEvent(member, slackSource(s.Policy, m)).Revision != rec.Delivery.Revision || !addressed(m, s.Bot) {
			err = rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "slack-evidence-changed")
		} else if len(m.Text) > 8000 || sensitive.MatchString(m.Text) {
			err = rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "slack-evidence-ineligible")
		} else if !provisionalSlackRoute(rec.Reason) || pin.matches(m.User, m.Ts) || threadBoundToIssue(state, recipientThread(rec)) {
			ref := &Mention{Job: Job{Request: m.Ts, Thread: rootOf(m), Phase: "waiting"}, Actor: m.User}
			handled, roleErr := rt.admitSelectedRole(ctx, f, s, m, rec)
			if handled || roleErr != nil {
				err = roleErr
			} else {
				err = e.reconcileSlackMessage(ctx, s, ref, m)
			}
		}
		problems = errors.Join(problems, err)
	}
	return problems
}
