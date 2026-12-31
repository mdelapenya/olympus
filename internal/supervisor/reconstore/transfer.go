package reconstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

const archiveVersion = 1

type archive struct {
	Format uint32
	Digest assignment.Digest
	Data   json.RawMessage
}

type archiveData struct {
	Metadata Metadata
	Sequence uint64
	Rows     []storedRow
	Changes  []CommitReceipt
}

// Export returns a checksummed private snapshot of the exact selected store.
// The archive includes committed receipts, read counters and historical fences.
func (s *Store) Export(ctx context.Context) ([]byte, error) {
	var data archiveData
	err := s.read(ctx, func(tx *sql.Tx, head storeHead) error {
		data.Metadata, data.Sequence = head.Metadata, head.Sequence
		if err := scanRows(ctx, tx, "", nil, func(row storedRow) error {
			data.Rows = append(data.Rows, row)
			return nil
		}); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, "SELECT id,digest,sequence FROM recon_changes ORDER BY sequence")
		if err != nil {
			return unavailable(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id, digest []byte
			receipt := CommitReceipt{Epoch: head.Epoch}
			if err := rows.Scan(&id, &digest, &receipt.Sequence); err != nil {
				return unavailable(err)
			}
			if len(id) != len(receipt.ID) || len(digest) != len(receipt.Digest) {
				return ErrInvalid
			}
			copy(receipt.ID[:], id)
			copy(receipt.Digest[:], digest)
			data.Changes = append(data.Changes, receipt)
		}
		return unavailable(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return encodeArchive(data)
}

// EncodeImport builds a checked archive from independently verified offline
// inputs. Sequence must cover all existing read allocations. Normal writes go
// through Apply. Migrators may prepare fan-out on a disposable staging store.
func EncodeImport(state State, sequence uint64) ([]byte, error) {
	data := archiveData{Metadata: state.Metadata, Sequence: sequence}
	add := func(row storedRow, err error) error {
		if err != nil {
			return err
		}
		data.Rows = append(data.Rows, row)
		return nil
	}
	for key, row := range state.Assignments {
		if key != row.Key {
			return nil, ErrInvalid
		}
		if err := add(packAssignment(row)); err != nil {
			return nil, err
		}
	}
	for key, row := range state.Fences {
		if key != row.Key {
			return nil, ErrInvalid
		}
		if err := add(packFence(row)); err != nil {
			return nil, err
		}
	}
	for key, row := range state.Records {
		packed, err := packRecord(row, state.Metadata.Installation)
		if err != nil || key != packed.Key {
			return nil, ErrInvalid
		}
		data.Rows = append(data.Rows, packed)
	}
	slices.SortFunc(data.Rows, func(a, b storedRow) int { return compareKey(a.Key, b.Key) })
	return encodeArchive(data)
}

func encodeArchive(data archiveData) ([]byte, error) {
	if err := validateArchive(data); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, ErrInvalid
	}
	digest, err := checksum(json.RawMessage(raw))
	if err != nil {
		return nil, err
	}
	return json.Marshal(archive{archiveVersion, digest, raw})
}

// Import restores a checked archive into an empty staging store with matching
// metadata. Repeating the same import can positively recover a lost reply.
func (s *Store) Import(ctx context.Context, data []byte) error {
	var image archive
	if err := json.Unmarshal(data, &image); err != nil {
		return ErrInvalid
	}
	if image.Format != archiveVersion {
		return ErrSchema
	}
	digest, err := checksum(image.Data)
	if err != nil || digest != image.Digest {
		return ErrInvalid
	}
	var content archiveData
	if err := json.Unmarshal(image.Data, &content); err != nil {
		return ErrInvalid
	}
	if content.Metadata != s.metadata {
		return ErrSchema
	}
	if err := validateArchive(content); err != nil {
		return err
	}
	expected, err := json.Marshal(content)
	if err != nil || !bytes.Equal(expected, image.Data) {
		return ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx, head storeHead) error {
		if head.Imported == image.Digest && head.Sequence == content.Sequence {
			return nil
		}
		if head.Sequence != 0 || head.Imported != (assignment.Digest{}) {
			return ErrConflict
		}
		var occupied bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recon_rows)
			OR EXISTS(SELECT 1 FROM recon_changes)`).Scan(&occupied)
		if err != nil {
			return unavailable(err)
		}
		if occupied {
			return ErrConflict
		}
		for _, row := range content.Rows {
			if err := writeRow(ctx, tx, row, 0); err != nil {
				return err
			}
		}
		for _, receipt := range content.Changes {
			err := checkOne(tx.ExecContext(ctx, "INSERT INTO recon_changes (id,digest,sequence) VALUES (?,?,?)",
				receipt.ID[:], receipt.Digest[:], receipt.Sequence))
			if err != nil {
				return err
			}
		}
		return checkOne(tx.ExecContext(ctx, `UPDATE recon_metadata SET sequence=?,imported=?
			WHERE singleton=1 AND epoch=? AND sequence=0 AND imported=?`,
			content.Sequence, image.Digest[:], head.Epoch, head.Imported[:]))
	})
}

func validateArchive(data archiveData) error {
	if data.Metadata.Schema != SchemaVersion {
		return ErrSchema
	}
	if data.Metadata.Installation == "" || len(data.Metadata.Installation) > 255 || data.Metadata.Epoch == 0 {
		return ErrInvalid
	}
	rows := map[RecordKey]any{}
	for i, row := range data.Rows {
		if i > 0 && compareKey(data.Rows[i-1].Key, row.Key) >= 0 {
			return ErrInvalid
		}
		value, err := row.decode(data.Metadata.Installation)
		if err != nil {
			return err
		}
		rows[row.Key] = value
	}
	seen := map[ChangeID]bool{}
	for i, receipt := range data.Changes {
		if receipt.Epoch != data.Metadata.Epoch || receipt.ID == (ChangeID{}) ||
			receipt.Digest == (assignment.Digest{}) || receipt.Sequence == 0 || receipt.Sequence > data.Sequence ||
			i > 0 && data.Changes[i-1].Sequence >= receipt.Sequence || seen[receipt.ID] {
			return ErrInvalid
		}
		seen[receipt.ID] = true
	}

	for _, value := range rows {
		switch v := value.(type) {
		case assignment.Assignment:
			for _, link := range v.PlanLinks {
				if link.ChildGeneration == 0 {
					continue
				}
				child, exists := rows[assignmentID(link.Child)].(assignment.Assignment)
				if !exists || child.Generation < link.ChildGeneration {
					return fmt.Errorf("%w: linked implementation missing", ErrInvalid)
				}
			}
			if v.Parent != (assignment.PlanParent{}) {
				parent, exists := rows[assignmentID(v.Parent.Assignment)].(assignment.Assignment)
				link := parent.PlanLinks[v.Parent.Generation]
				if !exists || link.Child != v.Key || link.ChildGeneration != v.Generation {
					return fmt.Errorf("%w: linked plan missing", ErrInvalid)
				}
			}
		case Row:
			switch r := v.Value.(type) {
			case Delivery:
				for _, member := range r.Recipients {
					if !archiveRecord[Recipient](rows, (Recipient{Delivery: r.Delivery, Member: member}).Key(), nil) {
						return fmt.Errorf("%w: fan-out recipient missing", ErrInvalid)
					}
				}
			case Recipient:
				if !archiveRecord[Delivery](rows, (Delivery{Delivery: r.Delivery}).Key(), func(d Delivery) bool {
					return slices.Contains(d.Recipients, r.Member)
				}) {
					return fmt.Errorf("%w: recipient delivery missing", ErrInvalid)
				}
			case ThreadEffect:
				if r.Native == nil {
					continue
				}
				for _, read := range []ReadToken{r.Native.Observation, r.Native.Cancellation.Read, r.Native.Withdrawal.Read} {
					if read != (ReadToken{}) && (read.Epoch != data.Metadata.Epoch ||
						!archiveRecord[ScanCursor](rows, read.Scope.Key(), func(cursor ScanCursor) bool {
							return cursor.Allocated >= read.Sequence
						})) {
						return ErrInvalid
					}
				}
				if err := verifyNativeWakeSuccessor(r, func(key RecordKey) (any, error) { return rows[key], nil }, true); err != nil {
					return ErrInvalid
				}
			case NativeWake:
				if r.Read.Epoch != data.Metadata.Epoch || !archiveRecord[ScanCursor](rows, r.Read.Scope.Key(), func(cursor ScanCursor) bool {
					return cursor.Allocated >= r.Read.Sequence
				}) {
					return ErrInvalid
				}
				if err := r.verifyReferences(func(key RecordKey) (any, error) { return rows[key], nil }); err != nil {
					return fmt.Errorf("%w: native wake references missing", ErrInvalid)
				}
			case Inhibitor:
				fence, _ := rows[fenceRecordID(r.Fence)].(assignment.Fence)
				for _, entry := range r.Entries {
					if entry.Applied && !reflect.DeepEqual(fence.Observations[entry.Observation.Key], entry.Observation) {
						return fmt.Errorf("%w: applied revocation observation missing", ErrInvalid)
					}
				}
			case ScanCursor:
				if r.Allocated > data.Sequence {
					return ErrInvalid
				}
			case ApplicationCursor:
				if !archiveRecord[WorkAck](rows, RecordKey{WorkAckRecord, r.Ack}, func(ack WorkAck) bool {
					return ack.Stream == r.Stream && ack.Sequence == r.Covered
				}) {
					return fmt.Errorf("%w: application acknowledgment missing", ErrInvalid)
				}
			}
		}
	}
	return nil
}

func archiveRecord[T Record](rows map[RecordKey]any, key RecordKey, verify func(T) bool) bool {
	row, ok := rows[key].(Row)
	if !ok {
		return false
	}
	value, ok := row.Value.(T)
	return ok && (verify == nil || verify(value))
}
