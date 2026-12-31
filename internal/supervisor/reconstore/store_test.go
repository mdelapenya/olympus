package reconstore

import (
	"bytes"
	"errors"
	"reflect"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func storeFixture() (Metadata, assignment.AssignmentKey) {
	meta := Metadata{Schema: SchemaVersion, Installation: "fixture", Epoch: 1}
	k := assignment.AssignmentKey{
		Member: assignment.MemberKey{Installation: meta.Installation, Member: "reviewer"}, Role: assignment.Reviewer,
		Phase: assignment.Implementation, Target: assignment.Subject{Repo: assignment.RepoKey{Host: "github.com", ID: 1},
			Kind: assignment.PR, Number: 1},
	}
	return meta, k
}

func TestCanonicalAssignmentRoundTrip(t *testing.T) {
	meta, key := storeFixture()
	event := func(raw string) assignment.EventRef {
		return assignment.EventRef{Recipient: assignment.RecipientKey{Member: key.Member, Source: assignment.SourceKey{
			Slack: assignment.SlackKey{Workspace: "workspace", Channel: "channel", RootTS: "1.01", MessageTS: raw},
		}}, Revision: assignment.Digest{1}}
	}
	a, b := event("2.1"), event("2.10")
	first, second := assignment.Event{Ref: a, Sequence: 1, State: assignment.EventPending}, assignment.Event{Ref: b, Sequence: 2, State: assignment.EventPending}
	row := assignment.Assignment{Key: key, Version: 2, Events: map[assignment.EventRef]assignment.Event{a: first, b: second}}
	packed, err := packAssignment(row)
	if err != nil {
		t.Fatal(err)
	}
	row.Events = map[assignment.EventRef]assignment.Event{b: second, a: first}
	reordered, err := packAssignment(row)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(packed.Payload, reordered.Payload) {
		t.Fatal("equivalent maps have different digests")
	}
	value, err := packed.decode(meta.Installation)
	if err != nil {
		t.Fatal(err)
	}
	decoded := value.(assignment.Assignment)
	if !reflect.DeepEqual(decoded.Events, row.Events) || len(decoded.Events) != 2 {
		t.Fatal("exact Slack IDs or event fields were lost")
	}
	corrupt := packed
	corrupt.Key.ID[0]++
	if _, err := corrupt.decode(meta.Installation); !errors.Is(err, ErrInvalid) {
		t.Fatalf("accepted row under different key: %v", err)
	}
}

func TestApplyPreparationRequiresExactCAS(t *testing.T) {
	meta, k := storeFixture()
	s := Store{metadata: meta}
	a := assignment.Assignment{Key: k, Version: 2}
	delta := Delta{Delta: assignment.Delta{Assignments: map[assignment.AssignmentKey]assignment.Assignment{k: a}}}
	if _, err := s.prepare(Expect{}, delta); !errors.Is(err, ErrInvalid) {
		t.Fatalf("missing row version: %v", err)
	}
	expected := Expect{VersionSet: VersionSet{Epoch: meta.Epoch, VersionSet: assignment.VersionSet{
		Assignments: map[assignment.AssignmentKey]assignment.Version{k: 1},
	}}}
	delta.Expect.Assignments = map[assignment.AssignmentKey]assignment.Version{k: 0}
	if _, err := s.prepare(expected, delta); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting read set: %v", err)
	}
	delete(delta.Expect.Assignments, k)
	if _, err := s.prepare(expected, delta); err != nil {
		t.Fatal(err)
	}
	var typedNil *Member
	delta.Records = []Row{{Version: 1, Value: typedNil}}
	if _, err := s.prepare(expected, delta); !errors.Is(err, ErrInvalid) {
		t.Fatalf("typed nil record: %v", err)
	}
}

func TestInhibitorRequiresEachExactObservation(t *testing.T) {
	_, k := storeFixture()
	fact := assignment.Observation{Scope: k.Fence(), Key: assignment.ObservationKey{Stream: "detail", Sequence: 1},
		OrderDomain: "detail", Order: 1, Status: assignment.Removed, Proof: assignment.Digest{1}}
	queue := Inhibitor{Fence: k.Fence(), Entries: []Revocation{{Observation: fact}}}
	absence := func(RecordKey) (any, error) { return nil, nil }
	lookup := func(key RecordKey) (any, error) {
		if key == queue.Key() {
			return Row{Version: 1, Value: queue}, nil
		}
		return nil, nil
	}
	if err := launchAllowed(assignment.Assignment{Key: k}, lookup); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending revocation failed to hold launch: %v", err)
	}
	applied := Inhibitor{Fence: k.Fence(), Entries: []Revocation{{Observation: fact, Applied: true}}}
	if err := validateTransition(Row{1, queue}, Row{2, applied}, absence, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("revocation cleared before the exact negative was applied: %v", err)
	}
	fence := assignment.Fence{Key: k.Fence(), Version: 1, Observations: map[assignment.ObservationKey]assignment.Observation{fact.Key: fact}}
	if err := validateTransition(Row{1, queue}, Row{2, applied}, func(RecordKey) (any, error) { return fence, nil }, nil); err != nil {
		t.Fatal(err)
	}
}
