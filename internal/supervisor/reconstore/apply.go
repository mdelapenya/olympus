package reconstore

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math"
	"reflect"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

type rowExpectation struct {
	Key     RecordKey
	Version assignment.Version
}

type grantExpectation struct {
	Key   RecordKey
	Grant assignment.GrantRevision
}

type preparedChange struct {
	Epoch    uint64
	Expected []rowExpectation
	Grants   []grantExpectation
	Rows     []storedRow
	Fanout   []storedRow
	Reads    []ReadToken
}

// Apply commits one complete reducer and transport change. A repeated ID with
// identical contents returns its original receipt, even if the versions have
// since advanced. An unknown commit must be resolved through Receipt.
func (s *Store) Apply(ctx context.Context, id ChangeID, expect Expect, delta Delta) (CommitReceipt, error) {
	if id == (ChangeID{}) {
		return CommitReceipt{}, ErrInvalid
	}
	if expect.Epoch != s.metadata.Epoch {
		return CommitReceipt{}, ErrConflict
	}
	change, err := s.prepare(expect, delta)
	if err != nil {
		return CommitReceipt{}, err
	}
	fingerprint, err := checksum(change)
	if err != nil {
		return CommitReceipt{}, err
	}
	var receipt CommitReceipt
	err = s.write(ctx, func(tx *sql.Tx, head storeHead) error {
		previous, found, err := readReceipt(ctx, tx, head, id)
		if err != nil {
			return err
		}
		if found {
			if previous.Digest != fingerprint {
				return ErrConflict
			}
			receipt = previous
			return nil
		}
		if head.Sequence == math.MaxUint64 {
			return assignment.ErrExhausted
		}
		if err := s.applyRows(ctx, tx, change); err != nil {
			return err
		}
		sequence := head.Sequence + 1
		if err := updateSequence(ctx, tx, head, sequence); err != nil {
			return err
		}
		err = checkOne(tx.ExecContext(ctx, "INSERT INTO recon_changes (id,digest,sequence) VALUES (?,?,?)", id[:], fingerprint[:], sequence))
		if err == nil {
			receipt = CommitReceipt{id, fingerprint, head.Epoch, sequence}
		}
		return err
	})
	if err != nil {
		return CommitReceipt{}, err
	}
	return receipt, nil
}

// ObserveAndFanout stores immutable transport inputs and their addressed
// recipient rows in one commit without changing application progress.
func (s *Store) ObserveAndFanout(ctx context.Context, id ChangeID, epoch uint64, batches ...Fanout) (CommitReceipt, error) {
	if len(batches) == 0 {
		return CommitReceipt{}, ErrInvalid
	}
	return s.Apply(ctx, id, Expect{VersionSet: VersionSet{Epoch: epoch}}, Delta{Fanout: batches})
}

func (s *Store) prepare(expect Expect, delta Delta) (preparedChange, error) {
	installation := s.metadata.Installation
	change := preparedChange{Epoch: expect.Epoch}
	expected := map[RecordKey]assignment.Version{}
	remember := func(key RecordKey, version assignment.Version) error {
		if previous, found := expected[key]; found && previous != version {
			return ErrConflict
		}
		expected[key] = version
		return nil
	}
	for _, values := range []assignment.VersionSet{expect.VersionSet.VersionSet, delta.Expect} {
		for k, v := range values.Assignments {
			if !k.Valid() || !validMember(k.Member, installation) {
				return change, ErrInvalid
			}
			if err := remember(assignmentID(k), v); err != nil {
				return change, err
			}
		}
		for k, v := range values.Fences {
			if !k.Valid() || !validMember(k.Member, installation) {
				return change, ErrInvalid
			}
			if err := remember(fenceRecordID(k), v); err != nil {
				return change, err
			}
		}
	}
	for k, v := range expect.Records {
		if !validRecordKey(k) {
			return change, ErrInvalid
		}
		if err := remember(k, v); err != nil {
			return change, err
		}
	}
	for k, grant := range expect.Grants {
		if !k.Valid() || !validMember(k.Member, installation) {
			return change, ErrInvalid
		}
		key := assignmentID(k)
		if _, ok := expected[key]; !ok {
			return change, ErrInvalid
		}
		change.Grants = append(change.Grants, grantExpectation{key, grant})
	}

	touched := map[RecordKey]bool{}
	add := func(row storedRow, err error) error {
		if err != nil {
			return err
		}
		version, found := expected[row.Key]
		if !found || touched[row.Key] || version == math.MaxUint64 || row.Version != version+1 {
			return fmt.Errorf("%w: %s upsert needs its preceding version", ErrInvalid, row.Key.Kind)
		}
		change.Rows = append(change.Rows, row)
		touched[row.Key] = true
		return nil
	}
	for k, row := range delta.Assignments {
		if k != row.Key || !validAssignment(row, installation) {
			return change, ErrInvalid
		}
		if err := add(packAssignment(row)); err != nil {
			return change, err
		}
	}
	for k, row := range delta.Fences {
		if k != row.Key || !validFence(row, installation) {
			return change, ErrInvalid
		}
		if err := add(packFence(row)); err != nil {
			return change, err
		}
	}
	for _, row := range delta.Records {
		if _, delivery := row.Value.(Delivery); delivery {
			return change, ErrInvalid
		}
		if err := add(packRecord(row, installation)); err != nil {
			return change, err
		}
	}
	for _, batch := range delta.Fanout {
		rows, err := prepareFanout(batch, installation)
		if err != nil {
			return change, err
		}
		for _, row := range rows {
			if touched[row.Key] {
				return change, ErrInvalid
			}
			touched[row.Key] = true
			change.Fanout = append(change.Fanout, row)
		}
	}
	for key, version := range expected {
		change.Expected = append(change.Expected, rowExpectation{key, version})
	}
	seen := map[ScanScope]bool{}
	for _, token := range delta.Reads {
		if !token.Scope.valid() || token.Sequence == 0 || token.Epoch != expect.Epoch || seen[token.Scope] {
			return change, ErrInvalid
		}
		seen[token.Scope] = true
		change.Reads = append(change.Reads, token)
	}

	slices.SortFunc(change.Expected, func(a, b rowExpectation) int { return compareKey(a.Key, b.Key) })
	slices.SortFunc(change.Grants, func(a, b grantExpectation) int { return compareKey(a.Key, b.Key) })
	slices.SortFunc(change.Rows, func(a, b storedRow) int { return compareKey(a.Key, b.Key) })
	slices.SortFunc(change.Fanout, func(a, b storedRow) int { return compareKey(a.Key, b.Key) })
	slices.SortFunc(change.Reads, func(a, b ReadToken) int { return compareKey(a.Scope.Key(), b.Scope.Key()) })
	return change, nil
}

func prepareFanout(batch Fanout, installation string) ([]storedRow, error) {
	delivery := batch.Delivery
	delivery.Recipients = orderMembers(delivery.Recipients)
	if !delivery.validRecipients(installation) || len(delivery.Recipients) != len(batch.Recipients) {
		return nil, ErrInvalid
	}
	recipients := slices.Clone(batch.Recipients)
	slices.SortFunc(recipients, func(a, b Recipient) int { return compareKey(a.Key(), b.Key()) })
	fingerprint, err := checksum(recipients)
	if err != nil || delivery.FanoutDigest != (assignment.Digest{}) && delivery.FanoutDigest != fingerprint {
		return nil, ErrInvalid
	}
	delivery.FanoutDigest = fingerprint
	first, err := packRecord(Row{1, delivery}, installation)
	if err != nil {
		return nil, err
	}
	rows := []storedRow{first}
	seen := map[assignment.MemberKey]bool{}
	for _, recipient := range recipients {
		if recipient.Delivery != delivery.Delivery || seen[recipient.Member] || !slices.Contains(delivery.Recipients, recipient.Member) {
			return nil, ErrInvalid
		}
		seen[recipient.Member] = true
		row, err := packRecord(Row{1, recipient}, installation)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *Store) applyRows(ctx context.Context, tx *sql.Tx, change preparedChange) error {
	current := map[RecordKey]storedRow{}
	for _, expected := range change.Expected {
		row, found, err := findRow(ctx, tx, expected.Key)
		if err != nil {
			return err
		}
		if !found && expected.Version != 0 || found && row.Version != expected.Version {
			return fmt.Errorf("%w: %s changed", ErrConflict, expected.Key.Kind)
		}
		if found {
			current[expected.Key] = row
		}
	}
	for _, expected := range change.Grants {
		row := current[expected.Key]
		var grant assignment.GrantRevision
		if row.Version != 0 {
			value, err := row.decode(s.metadata.Installation)
			if err != nil {
				return err
			}
			grant = value.(assignment.Assignment).Grant
		}
		if grant != expected.Grant {
			return fmt.Errorf("%w: assignment grant changed", ErrConflict)
		}
	}

	proposed := map[RecordKey]storedRow{}
	for _, list := range [][]storedRow{change.Rows, change.Fanout} {
		for _, row := range list {
			proposed[row.Key] = row
		}
	}
	load := func(key RecordKey) (any, error) {
		row, found := proposed[key]
		if !found {
			var err error
			row, found, err = findRow(ctx, tx, key)
			if err != nil || !found {
				return nil, err
			}
		}
		return row.decode(s.metadata.Installation)
	}
	tokens := map[ScanScope]ReadToken{}
	for _, token := range change.Reads {
		row, found, err := findRow(ctx, tx, token.Scope.Key())
		if err != nil {
			return err
		}
		if !found {
			return ErrConflict
		}
		value, err := row.decode(s.metadata.Installation)
		if err != nil {
			return err
		}
		if value.(Row).Value.(ScanCursor).Allocated != token.Sequence {
			return fmt.Errorf("%w: scan superseded", ErrConflict)
		}
		tokens[token.Scope] = token
	}
	for _, row := range change.Rows {
		next, err := row.decode(s.metadata.Installation)
		if err != nil {
			return err
		}
		var prior any
		before := current[row.Key]
		if before.Version != 0 {
			prior, err = before.decode(s.metadata.Installation)
			if err != nil {
				return err
			}
		}
		if nextRow, ok := next.(Row); ok {
			if wait, ok := nextRow.Value.(ThreadEffect); ok && wait.Native != nil && wait.Native.Withdrawal != (NativeWaitWithdrawal{}) {
				previousRow, _ := prior.(Row)
				previous, _ := previousRow.Value.(ThreadEffect)
				if previous.Native == nil || previous.Native.Withdrawal != wait.Native.Withdrawal {
					if err := verifyNativeWithdrawal(wait, load, s.metadata.Epoch); err != nil {
						return err
					}
				}
			}
		}
		if err := validateTransition(prior, next, load, tokens); err != nil {
			return err
		}
		if err := writeRow(ctx, tx, row, before.Version); err != nil {
			return err
		}
	}
	return s.applyFanout(ctx, tx, change.Fanout)
}

type recordLookup func(RecordKey) (any, error)

func validateTransition(prior, next any, load recordLookup, tokens map[ScanScope]ReadToken) error {
	switch value := next.(type) {
	case assignment.Assignment:
		old, _ := prior.(assignment.Assignment)
		if !assignmentAdvance(old, value) {
			return ErrConflict
		}
		for id, attempt := range value.Attempts {
			previous := old.Attempts[id]
			if attempt.State == assignment.AttemptStarting && previous.State != assignment.AttemptStarting {
				if previous.State != assignment.AttemptReserved || value.Retired || attempt.Reservation.Generation != value.Generation {
					return ErrConflict
				}
				if err := launchAllowed(value, load); err != nil {
					return err
				}
			}
		}
	case assignment.Fence:
		old, _ := prior.(assignment.Fence)
		if !fenceAdvance(old, value) {
			return ErrConflict
		}
		if value.Epoch > old.Epoch {
			for _, phase := range []assignment.Phase{assignment.Plan, assignment.Implementation} {
				f := value.Key
				k := assignment.AssignmentKey{Member: f.Member, Role: f.Role, Phase: phase, Target: f.Target}
				if !k.Valid() {
					continue
				}
				related, err := load(assignmentID(k))
				if err != nil {
					return err
				}
				if a, ok := related.(assignment.Assignment); ok && a.Generation > 0 && !a.Retired {
					return ErrConflict
				}
			}
		}
	case Row:
		record := value.Value
		if old, ok := prior.(Row); ok {
			if !recordsAdvance(old.Value, record, tokens) {
				return ErrConflict
			}
		} else {
			switch r := record.(type) {
			case Recipient, ScanCursor:
				return ErrInvalid
			case ThreadEffect:
				if r.Effect.State != assignment.EffectPending {
					return ErrInvalid
				}
			}
		}
		if effect, ok := record.(ThreadEffect); ok && effect.Native != nil {
			if prior == nil && effect.Native.Observation != (ReadToken{}) &&
				tokens[effect.Native.Observation.Scope] != effect.Native.Observation {
				return ErrConflict
			}
			if cancellation := effect.Native.Cancellation; cancellation != (NativeWakeCancellation{}) {
				if tokens[cancellation.Read.Scope] != cancellation.Read {
					return ErrConflict
				}
				if err := verifyNativeWakeSuccessor(effect, load, false); err != nil {
					return err
				}
			}
		}
		if binding, ok := record.(NativeWake); ok {
			if tokens[binding.Read.Scope] != binding.Read {
				return ErrConflict
			}
			if err := binding.verifyReferences(load); err != nil {
				return err
			}
		}
		if inhibition, ok := record.(Inhibitor); ok {
			var fence assignment.Fence
			for _, entry := range inhibition.Entries {
				if !entry.Applied {
					continue
				}
				if fence.Version == 0 {
					fact, err := load(fenceRecordID(inhibition.Fence))
					if err != nil {
						return err
					}
					fence, _ = fact.(assignment.Fence)
				}
				if !reflect.DeepEqual(fence.Observations[entry.Observation.Key], entry.Observation) {
					return ErrConflict
				}
			}
		}
		if cursor, ok := record.(ApplicationCursor); ok {
			result, err := load(RecordKey{WorkAckRecord, cursor.Ack})
			if err != nil {
				return err
			}
			row, ok := result.(Row)
			if !ok {
				return ErrConflict
			}
			ack := row.Value.(WorkAck)
			if ack.Stream != cursor.Stream || ack.Sequence != cursor.Covered {
				return ErrConflict
			}
		}
	}
	return nil
}

func launchAllowed(value assignment.Assignment, load recordLookup) error {
	fences := []assignment.FenceKey{value.Key.Fence()}
	if value.Parent != (assignment.PlanParent{}) {
		fences = append(fences, value.Parent.Assignment.Fence())
	}
	for _, fence := range fences {
		result, err := load((Inhibitor{Fence: fence}).Key())
		if err != nil {
			return err
		}
		if row, ok := result.(Row); ok {
			for _, entry := range row.Value.(Inhibitor).Entries {
				if !entry.Applied {
					return ErrConflict
				}
			}
		}
	}
	result, err := load((Member{Member: value.Key.Member}).Key())
	if err != nil {
		return err
	}
	if row, ok := result.(Row); ok && row.Value.(Member).Paused {
		return ErrConflict
	}
	return nil
}

func (s *Store) applyFanout(ctx context.Context, tx *sql.Tx, rows []storedRow) error {
	for _, row := range rows {
		previous, found, err := findRow(ctx, tx, row.Key)
		if err != nil {
			return err
		}
		if found {
			// A repeat leaves per-member application progress untouched.
			if row.Key.Kind == DeliveryRecord && !bytes.Equal(row.Payload, previous.Payload) {
				return ErrConflict
			}
			continue
		}
		if err := writeRow(ctx, tx, row, 0); err != nil {
			return err
		}
	}
	return nil
}

func writeRow(ctx context.Context, tx *sql.Tx, row storedRow, before assignment.Version) error {
	if before == 0 {
		return checkOne(tx.ExecContext(ctx, `INSERT INTO recon_rows (kind,id,member_id,version,payload)
			VALUES (?,?,?,?,?)`, row.Key.Kind, row.Key.ID[:], row.Member[:], row.Version, []byte(row.Payload)))
	}
	return checkOne(tx.ExecContext(ctx, `UPDATE recon_rows SET version=?,payload=?
		WHERE kind=? AND id=? AND member_id=? AND version=?`, row.Version, []byte(row.Payload), row.Key.Kind, row.Key.ID[:], row.Member[:], before))
}

// AllocateRead reserves a monotonic read sequence before any provider I/O.
// A failed or unknown allocation must be abandoned without issuing that read.
func (s *Store) AllocateRead(ctx context.Context, scope ScanScope) (ReadToken, error) {
	if !scope.valid() {
		return ReadToken{}, ErrInvalid
	}
	var token ReadToken
	err := s.write(ctx, func(tx *sql.Tx, head storeHead) error {
		if head.Sequence == math.MaxUint64 {
			return assignment.ErrExhausted
		}
		row, found, err := findRow(ctx, tx, scope.Key())
		if err != nil {
			return err
		}
		cursor := ScanCursor{Scope: scope}
		if found {
			value, err := row.decode(s.metadata.Installation)
			if err != nil {
				return err
			}
			cursor = value.(Row).Value.(ScanCursor)
			if row.Version == math.MaxUint64 {
				return assignment.ErrExhausted
			}
			if cursor.Allocated > head.Sequence {
				return ErrInvalid
			}
		}
		cursor.Allocated = head.Sequence + 1
		next, err := packRecord(Row{row.Version + 1, cursor}, s.metadata.Installation)
		if err != nil {
			return err
		}
		if err := writeRow(ctx, tx, next, row.Version); err != nil {
			return err
		}
		if err := updateSequence(ctx, tx, head, cursor.Allocated); err != nil {
			return err
		}
		token = ReadToken{scope, head.Epoch, cursor.Allocated}
		return nil
	})
	if err != nil {
		return ReadToken{}, err
	}
	return token, nil
}
