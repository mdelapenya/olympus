// Package observation preserves the scope and completeness of provider evidence
// between an authenticated adapter and the reconciliation writer.
package observation

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

type Provider string

const (
	GitHub Provider = "github"
	Slack  Provider = "slack"
)

// ScanScope is the identity of one stream. Reader is the pinned authenticated
// identity, never a credential. Filters is the canonical exact query, excluding
// the anchor and continuation. A scope change requires a new pagination stream.
type ScanScope struct {
	Provider  Provider
	Member    assignment.MemberKey
	Reader    string
	Repo      assignment.RepoKey
	Subject   assignment.Subject
	Workspace string
	Channel   string
	Root      string
	Endpoint  string
	Filters   string
}

func (s ScanScope) Valid() bool {
	if !s.Member.Valid() || s.Reader == "" || s.Endpoint == "" {
		return false
	}
	switch s.Provider {
	case GitHub:
		return s.Repo.Valid() && s.Workspace == "" && s.Channel == "" && s.Root == "" &&
			(s.Subject == (assignment.Subject{}) || s.Subject.Valid() && s.Subject.Repo == s.Repo)
	case Slack:
		if s.Workspace == "" || s.Channel == "" || s.Repo != (assignment.RepoKey{}) ||
			s.Subject != (assignment.Subject{}) {
			return false
		}
		if s.Root != "" {
			_, err := assignment.ParseSlackStamp(s.Root)
			return err == nil
		}
		return true
	}
	return false
}

// Stream returns a stable key for allocating and comparing sequences. Field
// order and encoding are part of the persisted v1 identity.
func (s ScanScope) Stream() string {
	encoded := []byte{1}
	for _, value := range []string{string(s.Provider), s.Member.Installation, s.Member.Member, s.Reader,
		s.Repo.Host, s.Subject.Repo.Host, string(s.Subject.Kind), s.Workspace, s.Channel, s.Root, s.Endpoint, s.Filters} {
		encoded = binary.BigEndian.AppendUint64(encoded, uint64(len(value)))
		encoded = append(encoded, value...)
	}
	for _, value := range []uint64{s.Repo.ID, s.Subject.Repo.ID, s.Subject.Number} {
		encoded = binary.BigEndian.AppendUint64(encoded, 8)
		encoded = binary.BigEndian.AppendUint64(encoded, value)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

type ReadToken struct {
	Scope ScanScope
	Epoch uint64
	Seq   uint64
}

func (r ReadToken) Valid() bool { return r.Scope.Valid() && r.Epoch > 0 && r.Seq > 0 }

type Status uint8

const (
	Missing Status = iota
	Partial
	Failed
	Known
)

// Field describes the read of one independently verifiable field. A Known
// value carries evidence even when its value is false or an empty result.
type Field[T any] struct {
	Status Status
	Value  T
	Proof  assignment.Digest
	Reason string
}

func (f Field[T]) Verified() bool {
	return f.Status == Known && f.Proof != (assignment.Digest{})
}

type ObjectState string

const (
	Open   ObjectState = "open"
	Closed ObjectState = "closed"
	Merged ObjectState = "merged"
)

// ForgeFields can carry verified detail alongside an unavailable discussion.
// Revision and author are separate facts from role membership.
type ForgeFields struct {
	State      Field[ObjectState]
	Member     Field[bool]
	Role       assignment.Role
	Revision   Field[assignment.Revision]
	Author     Field[string]
	Discussion Field[assignment.Digest]
}

// Provenance carries adapter-verified ordering. Use a separate OrderDomain
// when reads cannot be compared. A fresh direct read may reconcile named facts
// in another domain after verifying the relevant scope.
type Provenance struct {
	OrderDomain string
	Order       uint64
	Reconciles  []assignment.ObservationKey
}

type Origin uint8

const (
	Inventory Origin = iota
	Detail
)

// Observation is scoped to the exact immutable object verified by the adapter.
// Read.Scope.Subject must match Object for an authoritative detail.
type Observation struct {
	Read       ReadToken
	Object     assignment.Subject
	Origin     Origin
	Fields     ForgeFields
	Provenance Provenance
}

func (o Observation) detail() bool {
	return o.Origin == Detail && o.Read.Valid() && o.Read.Scope.Provider == GitHub &&
		o.Object.Valid() && o.Read.Scope.Subject == o.Object
}

func (o Observation) stateKnown() bool {
	return o.Fields.State.Verified() && (o.Fields.State.Value == Open || o.terminal())
}

func (o Observation) terminal() bool {
	return o.Fields.State.Verified() &&
		(o.Fields.State.Value == Closed || o.Fields.State.Value == Merged && o.Object.Kind == assignment.PR)
}

// ForFence yields a verified per-object domain input. latest is the latest
// accepted sequence in this exact read stream. Superseded positives cannot
// release work. A late verified negative still fences its observed episode.
func (o Observation) ForFence(role assignment.Role, latest uint64) (assignment.Observation, bool) {
	scope := assignment.FenceKey{Member: o.Read.Scope.Member, Role: role, Target: o.Object}
	if !o.detail() || !scope.Valid() || o.Provenance.OrderDomain == "" || o.Provenance.Order == 0 {
		return assignment.Observation{}, false
	}
	fact := assignment.Observation{
		Scope:       scope,
		Key:         assignment.ObservationKey{Stream: o.Read.Scope.Stream(), Sequence: o.Read.Seq},
		OrderDomain: o.Provenance.OrderDomain,
		Order:       o.Provenance.Order,
		Reconciles:  slices.Clone(o.Provenance.Reconciles),
	}
	if o.terminal() {
		fact.Status, fact.Proof = assignment.Closed, o.Fields.State.Proof
	} else if o.Fields.Role == role && o.Fields.Member.Verified() && !o.Fields.Member.Value {
		fact.Status, fact.Proof = assignment.Removed, o.Fields.Member.Proof
	} else if o.Read.Seq >= latest && o.stateKnown() && o.Fields.State.Value == Open &&
		o.Fields.Role == role && o.Fields.Member.Verified() && o.Fields.Member.Value {
		fact.Status, fact.Proof = assignment.Present, o.Fields.Member.Proof
	} else {
		return assignment.Observation{}, false
	}
	return fact, true
}

// Requirements names the fields needed by one target stream. State is always
// required and an explicit terminal state still requires every named field.
type Requirements struct {
	Membership assignment.Role
	Revision   bool
	Author     bool
	Discussion bool
}

// Wake names a relay generation and its exact application recipient.
type Wake struct {
	Epoch        string
	Observer     string
	Installation uint64
	Member       assignment.MemberKey
	Subject      assignment.Subject
	Generation   uint64
}

// ReadTargets must be captured at allocation. Completion only matches a wake
// explicitly present at that point, even when a newer hint names the same PR.
type ReadTargets struct {
	Read  ReadToken
	Wakes []Wake
}

// Completes checks coverage for one named target. Callers must also compare
// current versions and commit the proof and exact disposition before ACK.
func (o Observation) Completes(targets ReadTargets, wake Wake, need Requirements, latest uint64) bool {
	if !o.detail() || o.Read != targets.Read || o.Read.Seq < latest ||
		wake.Epoch == "" || wake.Observer == "" || wake.Installation == 0 || wake.Generation == 0 ||
		o.Object != wake.Subject || o.Read.Scope.Member != wake.Member ||
		!slices.Contains(targets.Wakes, wake) || !o.stateKnown() {
		return false
	}
	if need.Membership != "" && (need.Membership != assignment.Author && need.Membership != assignment.Reviewer ||
		o.Fields.Role != need.Membership || !o.Fields.Member.Verified()) {
		return false
	}
	if need.Revision && !o.revisionKnown() {
		return false
	}
	return (!need.Author || o.Fields.Author.Verified() && o.Fields.Author.Value != "") &&
		(!need.Discussion || o.Fields.Discussion.Verified())
}

func (o Observation) revisionKnown() bool {
	if !o.Fields.Revision.Verified() {
		return false
	}
	revision := o.Fields.Revision.Value
	return revision.Head != "" || o.Object.Kind == assignment.Issue &&
		(revision.Base != "" || revision.Plan != (assignment.Digest{}))
}

// DetailInterest is a current reason to read one object. Old receipts and
// retirement records do not supply any of these flags.
type DetailInterest struct {
	Scope               assignment.FenceKey
	ActiveBinding       bool
	PendingClaim        bool
	InFlightEffect      bool
	FreshRequest        bool
	InventoryMembership bool
}

func DetailTargets(interests []DetailInterest) []assignment.FenceKey {
	var targets []assignment.FenceKey
	seen := make(map[assignment.FenceKey]bool, len(interests))
	for _, interest := range interests {
		if !interest.Scope.Valid() || seen[interest.Scope] {
			continue
		}
		if interest.ActiveBinding || interest.PendingClaim || interest.InFlightEffect ||
			interest.FreshRequest || interest.InventoryMembership {
			targets = append(targets, interest.Scope)
			seen[interest.Scope] = true
		}
	}
	return targets
}

var (
	ErrScope    = errors.New("provider read scope mismatch")
	ErrCoverage = errors.New("invalid or discontinuous provider coverage")
	ErrConflict = errors.New("conflicting provider evidence for one read")
)
