package reconstore

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

const (
	assignmentRecord RecordKind = "assignment"
	fenceRecord      RecordKind = "fence"
)

type storedRow struct {
	Key     RecordKey
	Member  assignment.Digest
	Version assignment.Version
	Payload json.RawMessage
}

func compareKey(a, b RecordKey) int {
	if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return bytes.Compare(a.ID[:], b.ID[:])
}

func memberID(member assignment.MemberKey) assignment.Digest {
	if member == (assignment.MemberKey{}) {
		return assignment.Digest{}
	}
	return digest("member", memberFields(member)...)
}

func assignmentID(k assignment.AssignmentKey) RecordKey { return RecordKey{assignmentRecord, k.ID()} }
func fenceRecordID(k assignment.FenceKey) RecordKey     { return RecordKey{fenceRecord, fenceID(k)} }

// The assignment reducer uses composite keys. Store them as explicitly keyed
// ordered entries so a digest is stable across map insertion order and process
// restarts and the format still retains exact provider message identifiers.
type orderedMap[K comparable, V any] map[K]V

type entry[K, V any] struct {
	Key   K
	Value V
}

func (m orderedMap[K, V]) MarshalJSON() ([]byte, error) {
	entries := make([]entry[json.RawMessage, V], 0, len(m))
	for k, v := range m {
		key, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry[json.RawMessage, V]{key, v})
	}
	slices.SortFunc(entries, func(a, b entry[json.RawMessage, V]) int { return bytes.Compare(a.Key, b.Key) })
	return json.Marshal(entries)
}

func (m *orderedMap[K, V]) UnmarshalJSON(data []byte) error {
	var entries []entry[K, V]
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	result := make(orderedMap[K, V], len(entries))
	for _, pair := range entries {
		if _, exists := result[pair.Key]; exists {
			return ErrInvalid
		}
		result[pair.Key] = pair.Value
	}
	*m = result
	return nil
}

type assignmentFields assignment.Assignment

type assignmentPayload struct {
	*assignmentFields
	Events      orderedMap[assignment.EventRef, assignment.Event]
	Attempts    orderedMap[assignment.LaunchID, assignment.Attempt]
	Protections orderedMap[assignment.Digest, assignment.Protection]
	Effects     orderedMap[assignment.EffectID, assignment.Effect]
	PlanLinks   orderedMap[assignment.Generation, assignment.PlanLink]
}

func (p assignmentPayload) row() assignment.Assignment {
	row := assignment.Assignment(*p.assignmentFields)
	row.Events, row.Attempts, row.Protections, row.Effects, row.PlanLinks =
		p.Events, p.Attempts, p.Protections, p.Effects, p.PlanLinks
	return row
}

func packAssignment(row assignment.Assignment) (storedRow, error) {
	payload := assignmentPayload{(*assignmentFields)(&row), row.Events, row.Attempts, row.Protections, row.Effects, row.PlanLinks}
	return pack(assignmentID(row.Key), row.Key.Member, row.Version, payload)
}

type fenceFields assignment.Fence

type fencePayload struct {
	*fenceFields
	Observations orderedMap[assignment.ObservationKey, assignment.Observation]
	Barriers     orderedMap[assignment.ObservationKey, assignment.Barrier]
}

func (p fencePayload) row() assignment.Fence {
	row := assignment.Fence(*p.fenceFields)
	row.Observations, row.Barriers = p.Observations, p.Barriers
	return row
}

func packFence(row assignment.Fence) (storedRow, error) {
	return pack(fenceRecordID(row.Key), row.Key.Member, row.Version, fencePayload{(*fenceFields)(&row), row.Observations, row.Barriers})
}

func pack(key RecordKey, member assignment.MemberKey, version assignment.Version, value any) (storedRow, error) {
	payload, err := json.Marshal(value)
	if err != nil {
		return storedRow{}, fmt.Errorf("%w: encoding %s", ErrInvalid, key.Kind)
	}
	return storedRow{key, memberID(member), version, payload}, nil
}

func packRecord(row Row, installation string) (storedRow, error) {
	if row.Value == nil || reflect.ValueOf(row.Value).Kind() == reflect.Pointer || !row.Value.valid(installation) {
		return storedRow{}, ErrInvalid
	}
	return pack(row.Value.Key(), row.Value.recordMember(), row.Version, row.Value)
}

func decodeRecord(kind RecordKind, data []byte) (Record, error) {
	switch kind {
	case MemberRecord:
		return unmarshalRecord[Member](data)
	case DeliveryRecord:
		return unmarshalRecord[Delivery](data)
	case RecipientRecord:
		return unmarshalRecord[Recipient](data)
	case ScanCursorRecord:
		return unmarshalRecord[ScanCursor](data)
	case ApplicationCursorRecord:
		return unmarshalRecord[ApplicationCursor](data)
	case SubscriptionRecord:
		return unmarshalRecord[Subscription](data)
	case WorkAckRecord:
		return unmarshalRecord[WorkAck](data)
	case ThreadEffectRecord:
		return unmarshalRecord[ThreadEffect](data)
	case NativeWakeRecord:
		return unmarshalRecord[NativeWake](data)
	case InhibitorRecord:
		return unmarshalRecord[Inhibitor](data)
	case QuotaRecord:
		return unmarshalRecord[Quota](data)
	case AuditRecord:
		return unmarshalRecord[Audit](data)
	default:
		return nil, ErrInvalid
	}
}

func unmarshalRecord[T Record](data []byte) (T, error) {
	var value T
	err := json.Unmarshal(data, &value)
	return value, err
}

func (row storedRow) decode(installation string) (any, error) {
	if row.Version == 0 {
		return nil, ErrInvalid
	}
	var v any
	var canonical storedRow
	var err error
	switch row.Key.Kind {
	case assignmentRecord:
		p := assignmentPayload{assignmentFields: &assignmentFields{}}
		if err = json.Unmarshal(row.Payload, &p); err != nil {
			return nil, ErrInvalid
		}
		a := p.row()
		if !validAssignment(a, installation) {
			return nil, ErrInvalid
		}
		v = a
		canonical, err = packAssignment(a)
	case fenceRecord:
		p := fencePayload{fenceFields: &fenceFields{}}
		if err = json.Unmarshal(row.Payload, &p); err != nil {
			return nil, ErrInvalid
		}
		f := p.row()
		if !validFence(f, installation) {
			return nil, ErrInvalid
		}
		v = f
		canonical, err = packFence(f)
	default:
		var record Record
		record, err = decodeRecord(row.Key.Kind, row.Payload)
		if err != nil {
			return nil, ErrInvalid
		}
		v = Row{row.Version, record}
		canonical, err = packRecord(v.(Row), installation)
	}
	if err != nil || canonical.Key != row.Key || canonical.Member != row.Member || canonical.Version != row.Version ||
		!bytes.Equal(canonical.Payload, row.Payload) {
		return nil, fmt.Errorf("%w: noncanonical %s row", ErrInvalid, row.Key.Kind)
	}
	return v, nil
}

func checksum(value any) (assignment.Digest, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return assignment.Digest{}, ErrInvalid
	}
	return sha256.Sum256(data), nil
}
