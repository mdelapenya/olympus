package supervisor

import (
	"context"
	"errors"
	"fmt"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

var errReviewBeforeRetirementCutoff = errors.New("before-retirement-cutoff")

// A migrated receipt proves its head. Learn the first base with the same
// exact head and live authority, and pin that coverage in the same commit
// as the revision update. The original historical receipt is immutable.
func (r *reconciliationOwner) migrationReviewCoverage(ctx context.Context, row assignment.Assignment, rev assignment.Revision,
	proof assignment.Digest, token reconstore.ReadToken) (assignment.Event, error) {
	event := row.Events[row.Authority]
	if event.State != assignment.EventDelivered || event.SourceHeld || event.Generation != row.Generation ||
		event.Revision != (assignment.Revision{Head: rev.Head}) || event.Receipt == (assignment.Digest{}) || rev.Base == "" ||
		row.Revision != rev && row.Revision != event.Revision {
		return assignment.Event{}, nil
	}
	legacy := reconmigration.ReviewReceiptAudit(row.Authority, event.Receipt)
	const action = "legacy-review-base-verified"
	coverage := reconstore.Audit{Member: row.Key.Member, Action: action, Assignment: row.Key, Generation: row.Generation,
		ID:       reconciliationDigest(action, fmt.Sprintf("%x", row.Key.ID()), fmt.Sprint(row.Generation), fmt.Sprintf("%x", event.Ref.ID())),
		Evidence: reconciliationDigest(action, rev.Head, rev.Base, fmt.Sprintf("%x", event.Receipt))}
	scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{row.Key}, Records: []reconstore.RecordKey{legacy.Key(), coverage.Key()}}
	if row.Revision != rev && r.memberDirectory != nil {
		bounded, cancel := context.WithTimeout(ctx, launchWindow)
		defer cancel()
		ctx = bounded
		dir := r.memberDirectory(row.Key.Member)
		if dir == "" {
			return assignment.Event{}, badHandoff
		}
		gate, err := authorizationGate(ctx, dir)
		if err != nil {
			return assignment.Event{}, err
		}
		defer gate.Close()
	}
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return assignment.Event{}, err
	}
	if state.Records[legacy.Key()].Value != legacy {
		return assignment.Event{}, nil
	}
	if state.Assignments[row.Key].Version != row.Version {
		return assignment.Event{}, reconstore.ErrConflict
	}
	if row.Revision == rev {
		if state.Records[coverage.Key()].Value != coverage {
			return assignment.Event{}, nil
		}
	} else {
		delta, err := assignment.Reduce(state.State, assignment.RevisionUpdate{Assignment: row.Key, Generation: row.Generation,
			Sequence: token.Sequence, Grant: row.Grant, Revision: rev, Proof: proof})
		if err != nil {
			return assignment.Event{}, err
		}
		if len(delta.Assignments) != 1 || state.Records[coverage.Key()].Value != nil {
			return assignment.Event{}, reconstore.ErrConflict
		}
		id := reconciliationDigest(action, fmt.Sprintf("%x", coverage.ID), fmt.Sprint(token.Sequence), fmt.Sprint(row.Version))
		err = r.write(ctx, id, reconstore.Expect{VersionSet: versions}, reconstore.Delta{
			Delta: delta, Reads: []reconstore.ReadToken{token}, Records: []reconstore.Row{{Value: coverage, Version: 1}},
		})
		if err != nil {
			return assignment.Event{}, err
		}
	}
	event.Revision = rev
	return event, nil
}

func (r *reconciliationOwner) reconcileLegacyReviewRetirement(ctx context.Context, fact *assignment.Observation, source assignment.SlackKey) error {
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Fences: []assignment.FenceKey{fact.Scope}})
	if err != nil {
		return err
	}
	fact.Reconciles = state.Fences[fact.Scope].LegacyRetirementsFor(source)
	return nil
}
