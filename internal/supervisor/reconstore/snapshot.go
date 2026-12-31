package reconstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

const rowColumns = "kind,id,member_id,version,payload"

type scanner interface{ Scan(...any) error }

func readRow(s scanner) (storedRow, error) {
	var row storedRow
	var id, member []byte
	err := s.Scan(&row.Key.Kind, &id, &member, &row.Version, &row.Payload)
	if err != nil {
		return row, err
	}
	if len(id) != len(row.Key.ID) || len(member) != len(row.Member) {
		return row, ErrInvalid
	}
	copy(row.Key.ID[:], id)
	copy(row.Member[:], member)
	return row, nil
}

func findRow(ctx context.Context, q querier, key RecordKey) (storedRow, bool, error) {
	row, err := readRow(q.QueryRowContext(ctx, "SELECT "+rowColumns+" FROM recon_rows WHERE kind=? AND id=?", key.Kind, key.ID[:]))
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	if errors.Is(err, ErrInvalid) {
		return row, false, err
	}
	return row, err == nil, unavailable(err)
}

func scanRows(ctx context.Context, q querier, where string, args []any, accept func(storedRow) error) error {
	rows, err := q.QueryContext(ctx, "SELECT "+rowColumns+" FROM recon_rows "+where+" ORDER BY kind,id", args...)
	if err != nil {
		return unavailable(err)
	}
	defer rows.Close()
	for rows.Next() {
		row, err := readRow(rows)
		if errors.Is(err, ErrInvalid) {
			return err
		}
		if err != nil {
			return unavailable(err)
		}
		if err := accept(row); err != nil {
			return err
		}
	}
	return unavailable(rows.Err())
}

func (s *Store) Snapshot(ctx context.Context, scope Scope) (State, VersionSet, error) {
	state := State{
		State: assignment.State{
			Assignments: map[assignment.AssignmentKey]assignment.Assignment{},
			Fences:      map[assignment.FenceKey]assignment.Fence{},
		},
		Metadata: s.metadata,
		Records:  map[RecordKey]Row{},
	}
	versions := VersionSet{
		VersionSet: assignment.VersionSet{Assignments: map[assignment.AssignmentKey]assignment.Version{}, Fences: map[assignment.FenceKey]assignment.Version{}},
		Epoch:      s.metadata.Epoch,
		Records:    map[RecordKey]assignment.Version{},
	}
	err := s.read(ctx, func(tx *sql.Tx, _ storeHead) error {
		pending := append([]assignment.FenceKey(nil), scope.Fences...)
		records := append([]RecordKey(nil), scope.Records...)
		for _, k := range scope.Assignments {
			if !k.Valid() || !validMember(k.Member, s.metadata.Installation) {
				return ErrInvalid
			}
			pending = append(pending, k.Fence())
		}
		add := func(row storedRow) error {
			value, err := row.decode(s.metadata.Installation)
			if err != nil {
				return err
			}
			switch data := value.(type) {
			case assignment.Assignment:
				key := data.Key
				state.Assignments[key], versions.Assignments[key] = data, row.Version
				pending = append(pending, key.Fence())
				if data.Parent != (assignment.PlanParent{}) {
					pending = append(pending, data.Parent.Assignment.Fence())
				}
				for _, link := range data.PlanLinks {
					if link.Child != (assignment.AssignmentKey{}) {
						pending = append(pending, link.Child.Fence())
					}
				}
			case assignment.Fence:
				state.Fences[data.Key], versions.Fences[data.Key] = data, row.Version
				pending = append(pending, data.Key)
			case Row:
				state.Records[row.Key], versions.Records[row.Key] = data, row.Version
				if recipient, ok := data.Value.(Recipient); ok {
					records = append(records, (Delivery{Delivery: recipient.Delivery}).Key())
				}
			}
			return nil
		}
		if scope.All {
			if err := scanRows(ctx, tx, "", nil, add); err != nil {
				return err
			}
		}
		completeMembers := map[assignment.MemberKey]bool{}
		for _, member := range scope.Members {
			if !validMember(member, s.metadata.Installation) {
				return ErrInvalid
			}
			records = append(records, (Member{Member: member}).Key())
			completeMembers[member] = true
			if !scope.All {
				id := memberID(member)
				if err := scanRows(ctx, tx, "WHERE member_id=?", []any{id[:]}, add); err != nil {
					return err
				}
			}
		}
		load := func(key RecordKey) error {
			if scope.All {
				return nil
			}
			row, found, err := findRow(ctx, tx, key)
			if err != nil || !found {
				return err
			}
			return add(row)
		}
		seen := map[assignment.FenceKey]bool{}
		for len(pending) > 0 {
			fence := pending[0]
			pending = pending[1:]
			if seen[fence] {
				continue
			}
			seen[fence] = true
			if !fence.Valid() || !validMember(fence.Member, s.metadata.Installation) {
				return ErrInvalid
			}
			if _, found := versions.Fences[fence]; !found {
				versions.Fences[fence] = 0
				if err := load(fenceRecordID(fence)); err != nil {
					return err
				}
			}
			for _, phase := range []assignment.Phase{assignment.Plan, assignment.Implementation} {
				key := assignment.AssignmentKey{Member: fence.Member, Role: fence.Role, Phase: phase, Target: fence.Target}
				if _, found := versions.Assignments[key]; !found && key.Valid() {
					versions.Assignments[key] = 0
					if err := load(assignmentID(key)); err != nil {
						return err
					}
				}
			}
			records = append(records, (Member{Member: fence.Member}).Key(), (Inhibitor{Fence: fence}).Key())
		}
		if !scope.All {
			// Linked assignments can change a subscription under another member's
			// fence. Read their exact projections with the same SQL snapshot.
			for key := range state.Assignments {
				member := key.Member
				if completeMembers[member] {
					continue
				}
				completeMembers[member] = true
				id := memberID(member)
				err := scanRows(ctx, tx, "WHERE member_id=? AND kind=?", []any{id[:], SubscriptionRecord}, func(row storedRow) error {
					value, err := row.decode(s.metadata.Installation)
					if err != nil {
						return err
					}
					sub := value.(Row).Value.(Subscription)
					if _, found := state.Assignments[sub.Stream.Assignment]; found {
						state.Records[row.Key], versions.Records[row.Key] = value.(Row), row.Version
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
		}
		for len(records) > 0 {
			key := records[0]
			records = records[1:]
			if !validRecordKey(key) {
				return fmt.Errorf("%w: snapshot record key", ErrInvalid)
			}
			if _, found := versions.Records[key]; !found {
				versions.Records[key] = 0
				if err := load(key); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return State{}, VersionSet{}, err
	}
	return state, versions, nil
}

func validRecordKey(key RecordKey) bool {
	switch key.Kind {
	case MemberRecord, DeliveryRecord, RecipientRecord, ScanCursorRecord, ApplicationCursorRecord,
		SubscriptionRecord, WorkAckRecord, ThreadEffectRecord, NativeWakeRecord, InhibitorRecord, QuotaRecord, AuditRecord:
		return key.ID != (assignment.Digest{})
	}
	return false
}

// Outbox returns both assignment and Slack-only effects in the selected
// snapshot. Callers must still CAS-check eligibility before dispatch.
func (s State) Outbox() map[assignment.EffectID]assignment.Effect {
	effects := map[assignment.EffectID]assignment.Effect{}
	for _, row := range s.Assignments {
		for id, effect := range row.Effects {
			effects[id] = effect
		}
	}
	for _, row := range s.Records {
		if effect, ok := row.Value.(ThreadEffect); ok {
			effects[effect.Effect.Key.ID()] = effect.Effect
		}
	}
	return effects
}

// ActiveSubscriptions exposes currently scheduled bindings. Historical rows
// remain in the snapshot for audit and migration.
func (s State) ActiveSubscriptions() []Subscription {
	var subscriptions []Subscription
	for _, row := range s.Records {
		sub, ok := row.Value.(Subscription)
		if !ok || !sub.Active {
			continue
		}
		if key := sub.Stream.Assignment; key != (assignment.AssignmentKey{}) {
			a := s.Assignments[key]
			if a.Retired || !a.Subscription || a.Generation != sub.Stream.Generation {
				continue
			}
		}
		subscriptions = append(subscriptions, sub)
	}
	slices.SortFunc(subscriptions, func(a, b Subscription) int { return compareKey(a.Key(), b.Key()) })
	return subscriptions
}
