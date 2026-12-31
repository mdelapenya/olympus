// Package reconstore persists reconciliation state in a dedicated supervisor
// database. The selected owner submits typed transitions. It performs provider
// and worker operations outside the store.
package reconstore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"regexp"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

const SchemaVersion = 1

var (
	ErrInvalid       = errors.New("invalid reconciliation store data")
	ErrConflict      = errors.New("reconciliation store conflict")
	ErrUnavailable   = errors.New("reconciliation store unavailable")
	ErrUnknownCommit = errors.New("reconciliation store commit outcome unknown")
	ErrSchema        = errors.New("unsupported reconciliation store schema")
)

// Writer is the persistence boundary used by the reconciliation owner.
type Writer interface {
	Snapshot(context.Context, Scope) (State, VersionSet, error)
	AllocateRead(context.Context, ScanScope) (ReadToken, error)
	Apply(context.Context, ChangeID, Expect, Delta) (CommitReceipt, error)
	Receipt(context.Context, ChangeID) (CommitReceipt, bool, error)
	ObserveAndFanout(context.Context, ChangeID, uint64, ...Fanout) (CommitReceipt, error)
}

var _ Writer = (*Store)(nil)

type Metadata struct {
	Schema       uint32
	Installation string
	Epoch        uint64
	Manifest     assignment.Digest
}

type ChangeID assignment.Digest

type CommitReceipt struct {
	ID       ChangeID
	Digest   assignment.Digest
	Epoch    uint64
	Sequence uint64
}

// Scope selects exact rows or all rows owned by a member. Every selected
// assignment or fence also brings in both phases and linked assignments and
// fences, including the absence of an applicable phase.
type Scope struct {
	All         bool
	Assignments []assignment.AssignmentKey
	Fences      []assignment.FenceKey
	Members     []assignment.MemberKey
	Records     []RecordKey
}

type State struct {
	assignment.State
	Metadata Metadata
	Records  map[RecordKey]Row
}

type VersionSet struct {
	assignment.VersionSet
	Epoch   uint64
	Records map[RecordKey]assignment.Version
}

type Expect struct {
	VersionSet
	Grants map[assignment.AssignmentKey]assignment.GrantRevision
}

type Delta struct {
	assignment.Delta
	Records []Row
	Fanout  []Fanout
	// Reads fences supersedable positive decisions and provider coverage. A
	// validated delayed negative is durable independently of read supersession.
	Reads []ReadToken
}

type RecordKey struct {
	Kind RecordKind
	ID   assignment.Digest
}

type RecordKind string

const (
	MemberRecord            RecordKind = "member"
	DeliveryRecord          RecordKind = "delivery"
	RecipientRecord         RecordKind = "recipient"
	ScanCursorRecord        RecordKind = "scan"
	ApplicationCursorRecord RecordKind = "application"
	SubscriptionRecord      RecordKind = "subscription"
	WorkAckRecord           RecordKind = "work-ack"
	ThreadEffectRecord      RecordKind = "thread-effect"
	NativeWakeRecord        RecordKind = "native-wake"
	InhibitorRecord         RecordKind = "inhibitor"
	QuotaRecord             RecordKind = "quota"
	AuditRecord             RecordKind = "audit"
)

type Record interface {
	Key() RecordKey
	recordMember() assignment.MemberKey
	valid(string) bool
}

type Row struct {
	Version assignment.Version
	Value   Record
}

type Member struct {
	Member   assignment.MemberKey
	Policy   assignment.Digest
	Paused   bool
	Evidence assignment.Digest
}

func (r Member) Key() RecordKey {
	return key(MemberRecord, memberFields(r.Member)...)
}
func (r Member) recordMember() assignment.MemberKey { return r.Member }
func (r Member) valid(installation string) bool     { return validMember(r.Member, installation) }

// RelayKey identifies the exact versioned target from a trusted relay. The
// observer installation is a provider ID, distinct from Metadata.Installation.
type RelayKey struct {
	Epoch, Observer      string
	ObserverInstallation uint64
	Subject              assignment.Subject
	Generation           uint64
}

type DeliveryKey struct {
	Source   assignment.SourceKey
	Revision assignment.Digest
	Relay    RelayKey
}

func (d DeliveryKey) valid() bool {
	if d.Source != (assignment.SourceKey{}) {
		return d.Source.Valid() && d.Revision != (assignment.Digest{}) && d.Relay == (RelayKey{})
	}
	r := d.Relay
	return d.Revision == (assignment.Digest{}) && r.Epoch != "" && r.Observer != "" &&
		r.ObserverInstallation > 0 && r.Subject.Valid() && r.Generation > 0
}

func (d DeliveryKey) id() assignment.Digest {
	if d.Source.Slack != (assignment.SlackKey{}) {
		s := d.Source.Slack
		return digest("delivery-slack", s.Workspace, s.Channel, s.RootTS, s.MessageTS, d.Revision)
	}
	if d.Source.Forge != (assignment.ForgeKey{}) {
		f := d.Source.Forge
		return digest("delivery-forge", f.Repo.Host, f.Repo.ID, string(f.Kind), f.ID, d.Revision)
	}
	r := d.Relay
	return digest("delivery-relay", r.Epoch, r.Observer, r.ObserverInstallation, r.Subject.Repo.Host,
		r.Subject.Repo.ID, string(r.Subject.Kind), r.Subject.Number, r.Generation)
}

// Delivery is provider metadata and evidence only. Recipients are the original
// fan-out, including denied or pending destinations. Do not store raw bodies.
type Delivery struct {
	Delivery     DeliveryKey
	Proof        assignment.Digest
	Recipients   []assignment.MemberKey
	FanoutDigest assignment.Digest
}

func (r Delivery) Key() RecordKey                     { return RecordKey{DeliveryRecord, r.Delivery.id()} }
func (r Delivery) recordMember() assignment.MemberKey { return assignment.MemberKey{} }
func (r Delivery) valid(installation string) bool {
	return r.FanoutDigest != (assignment.Digest{}) && r.validRecipients(installation)
}

func (r Delivery) validRecipients(installation string) bool {
	if !r.Delivery.valid() || r.Proof == (assignment.Digest{}) {
		return false
	}
	seen := map[assignment.MemberKey]bool{}
	for _, member := range r.Recipients {
		if !validMember(member, installation) || seen[member] {
			return false
		}
		seen[member] = true
	}
	return len(seen) > 0
}

type Recipient struct {
	Delivery DeliveryKey
	Member   assignment.MemberKey
	State    assignment.EventState
	Reason   string
	Proof    assignment.Digest
}

func (r Recipient) Key() RecordKey {
	return key(RecipientRecord, append(memberFields(r.Member), r.Delivery.id())...)
}
func (r Recipient) recordMember() assignment.MemberKey { return r.Member }
func (r Recipient) valid(installation string) bool {
	return r.Delivery.valid() && validMember(r.Member, installation) && validDisposition(r.State, r.Reason, r.Proof)
}

func validDisposition(state assignment.EventState, reason string, proof assignment.Digest) bool {
	switch state {
	case assignment.EventPending, assignment.EventQueued:
		return true
	case assignment.EventRejected:
		return reason != "" && proof != (assignment.Digest{})
	case assignment.EventDelivered:
		return proof != (assignment.Digest{})
	default:
		return false
	}
}

// Fanout captures the addressed members before classification or transport ACK.
type Fanout struct {
	Delivery   Delivery
	Recipients []Recipient
}

type ScanScope struct {
	Provider, Identity        string
	Repository                assignment.RepoKey
	Workspace, Channel        string
	Endpoint, Filters, Parent string
}

func (s ScanScope) valid() bool {
	if s.Provider == "" || s.Identity == "" || s.Endpoint == "" {
		return false
	}
	if s.Repository != (assignment.RepoKey{}) {
		return s.Repository.Valid() && s.Workspace == "" && s.Channel == ""
	}
	return s.Workspace != ""
}

func (s ScanScope) Key() RecordKey {
	return key(ScanCursorRecord, s.Provider, s.Identity, s.Repository.Host, s.Repository.ID,
		s.Workspace, s.Channel, s.Endpoint, s.Filters, s.Parent)
}

type ReadToken struct {
	Scope           ScanScope
	Epoch, Sequence uint64
}

// ScanCursor keeps provider continuation separate from committed coverage.
// Allocated is owned by AllocateRead. Adapters prove contiguity before
// advancing Covered and provide the exact ReadToken they used in the delta.
type ScanCursor struct {
	Scope                    ScanScope
	Allocated, Covered       uint64
	Checkpoint, Continuation string
	Proof                    assignment.Digest
}

func (r ScanCursor) Key() RecordKey                     { return r.Scope.Key() }
func (r ScanCursor) recordMember() assignment.MemberKey { return assignment.MemberKey{} }
func (r ScanCursor) valid(string) bool {
	return r.Scope.valid() && r.Allocated > 0 && r.Covered <= r.Allocated &&
		(r.Covered == 0 || r.Proof != (assignment.Digest{}))
}

type StreamKey struct {
	Assignment   assignment.AssignmentKey
	Generation   assignment.Generation
	Thread       assignment.ThreadKey
	Subscription assignment.Digest
	Stream       string
}

func (s StreamKey) member() assignment.MemberKey {
	if s.Assignment != (assignment.AssignmentKey{}) {
		return s.Assignment.Member
	}
	return s.Thread.Member
}

func (s StreamKey) valid(installation string) bool {
	if s.Stream == "" || s.Subscription == (assignment.Digest{}) {
		return false
	}
	if s.Assignment != (assignment.AssignmentKey{}) {
		return s.Assignment.Valid() && s.Generation > 0 && validMember(s.Assignment.Member, installation) &&
			(s.Thread == (assignment.ThreadKey{}) || s.Thread.Member == s.Assignment.Member && validThread(s.Thread, installation))
	}
	return s.Generation == 0 && validThread(s.Thread, installation)
}

func (s StreamKey) id() assignment.Digest {
	return digest("stream", s.Assignment.ID(), uint64(s.Generation), s.Thread.ID(), s.Subscription, s.Stream)
}

type Subscription struct {
	Stream   StreamKey
	Active   bool
	Evidence assignment.Digest
}

func (r Subscription) Key() RecordKey                     { return key(SubscriptionRecord, r.Stream.id()) }
func (r Subscription) recordMember() assignment.MemberKey { return r.Stream.member() }
func (r Subscription) valid(installation string) bool {
	return r.Stream.valid(installation) && r.Evidence != (assignment.Digest{})
}

type ApplicationCursor struct {
	Stream  StreamKey
	Covered uint64
	Ack     assignment.Digest
}

func (r ApplicationCursor) Key() RecordKey                     { return key(ApplicationCursorRecord, r.Stream.id()) }
func (r ApplicationCursor) recordMember() assignment.MemberKey { return r.Stream.member() }
func (r ApplicationCursor) valid(installation string) bool {
	return r.Stream.valid(installation) && r.Covered > 0 && r.Ack != (assignment.Digest{})
}

// WorkAck is exact per stream and event. Its proof records either verified
// rejection or a positive delivery receipt.
type WorkAck struct {
	Stream   StreamKey
	Event    assignment.EventRef
	Sequence uint64
	State    assignment.EventState
	Reason   string
	Proof    assignment.Digest
}

func (r WorkAck) Key() RecordKey                     { return key(WorkAckRecord, r.Stream.id(), r.Event.ID()) }
func (r WorkAck) recordMember() assignment.MemberKey { return r.Stream.member() }
func (r WorkAck) valid(installation string) bool {
	return r.Stream.valid(installation) && r.Event.Valid() && r.Event.Recipient.Member == r.Stream.member() &&
		r.Sequence > 0 && (r.State == assignment.EventDelivered || r.State == assignment.EventRejected) &&
		validDisposition(r.State, r.Reason, r.Proof)
}

// ThreadEffect is an outbox intent for Slack-only work. Assignment effects
// are stored with their assignment, using the same domain effect IDs.
type ThreadEffect struct {
	Effect assignment.Effect
	Native *NativeThreadAttempt `json:",omitempty"`
}

const NativeThreadAction = "native-thread-turn"

var nativeThreadUUID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

// NativeThreadAttempt binds a local start and its terminal stream to an
// exact enrolled workspace. It carries no claim about Slack publication.
type NativeThreadAttempt struct {
	Sandbox, Boot, Runtime string
	Lineage                assignment.Digest
	Nonce                  assignment.Digest
	Session                string
	Waiting                bool
	Order                  uint64                 `json:",omitzero"`
	Previous               assignment.EffectID    `json:",omitzero"`
	Trigger                NativeThreadTarget     `json:",omitzero"`
	Observation            ReadToken              `json:",omitzero"`
	Cancellation           NativeWakeCancellation `json:",omitzero"`
	Interest               assignment.Subject     `json:",omitzero"`
	Coverage               NativeThreadTarget     `json:",omitzero"`
	Withdrawn              bool                   `json:",omitempty"`
	RestartsWait           bool                   `json:",omitempty"`
	Withdrawal             NativeWaitWithdrawal   `json:",omitzero"`
}

// NativeThreadTarget records a verified discussion read under a pinned
// repository viewer. A nonzero digest also represents complete empty coverage.
type NativeThreadTarget struct {
	Subject    assignment.Subject
	Reader     string
	Revision   string
	Discussion assignment.Digest
}

func (t NativeThreadTarget) valid() bool {
	return t.Subject.Valid() && (t.Subject.Kind == assignment.Issue || t.Subject.Kind == assignment.PR) &&
		t.Reader != "" && t.Discussion != (assignment.Digest{}) &&
		(t.Subject.Kind == assignment.PR) == (t.Revision != "")
}

// NativeThreadExpiryProof identifies the dispatched attempt that the
// gate owner observed expire before calling the local Start.
func NativeThreadExpiryProof(effect ThreadEffect) assignment.Digest {
	return digest("native-thread-expired-before-start", assignment.Digest(effect.Effect.Key.ID()), effect.Native.Nonce)
}

func ThreadEffectKey(id assignment.EffectID) RecordKey {
	return key(ThreadEffectRecord, assignment.Digest(id))
}

func (r ThreadEffect) Key() RecordKey {
	return ThreadEffectKey(r.Effect.Key.ID())
}
func (r ThreadEffect) recordMember() assignment.MemberKey { return r.Effect.Key.Thread.Member }
func (r ThreadEffect) valid(installation string) bool {
	k := r.Effect.Key
	if !validThread(k.Thread, installation) || k.Assignment != (assignment.AssignmentKey{}) ||
		k.Generation != 0 || !validEffect(r.Effect, installation) {
		return false
	}
	if (k.Action == NativeThreadAction) != (r.Native != nil) {
		return false
	}
	if n := r.Native; n != nil {
		source := r.Effect.Authority.Recipient.Source.Slack
		if n.Sandbox == "" || !nativeThreadUUID.MatchString(n.Boot) || n.Runtime != "codex" && n.Runtime != "claude" ||
			n.Lineage == (assignment.Digest{}) || n.Nonce == (assignment.Digest{}) ||
			(r.Effect.State == assignment.EffectConfirmed) != (n.Session != "") || n.Waiting && n.Session == "" ||
			n.Session != "" && !nativeThreadUUID.MatchString(n.Session) ||
			!source.Valid() || source.RootTS != k.Thread.Root || source.Channel != k.Thread.Channel || source.Workspace != k.Thread.Workspace ||
			len(k.Events) == 0 || k.Events[0] != r.Effect.Authority {
			return false
		}
		if n.Interest != (assignment.Subject{}) && (!n.Waiting || !n.Interest.Valid() ||
			n.Interest.Kind != assignment.Issue && n.Interest.Kind != assignment.PR) ||
			n.Coverage != (NativeThreadTarget{}) && (!n.Coverage.valid() || n.Coverage.Subject != n.Interest) ||
			n.Previous != (assignment.EffectID{}) && n.Order == 0 ||
			n.Withdrawn && (n.Interest == (assignment.Subject{}) || !n.Waiting) ||
			n.RestartsWait && (!n.Waiting || n.Previous == (assignment.EffectID{}) || n.Trigger != (NativeThreadTarget{})) {
			return false
		}
		if !validNativeWakeLifecycle(r) || !validNativeWaitWithdrawal(r) {
			return false
		}
		if n.Trigger == (NativeThreadTarget{}) {
			if len(k.Events) != 1 {
				return false
			}
		} else {
			if !n.Trigger.valid() || len(k.Events) != 2 || n.Previous == (assignment.EffectID{}) {
				return false
			}
			object := k.Events[1].Recipient.Source.Forge
			kind := assignment.ForgeIssue
			if n.Trigger.Subject.Kind == assignment.PR {
				kind = assignment.ForgePR
			}
			if object.Repo != n.Trigger.Subject.Repo || object.ID != n.Trigger.Subject.Number || object.Kind != kind {
				return false
			}
		}
	}
	for _, event := range k.Events {
		if event.Recipient.Member != k.Thread.Member {
			return false
		}
	}
	return true
}

// Inhibitor retains queued negative observations for one exact fence.
// Clearing a queue entry requires applying that same fact to the fence.
type Inhibitor struct {
	Fence   assignment.FenceKey
	Entries []Revocation
}

type Revocation struct {
	Observation assignment.Observation
	Applied     bool
}

func (r Inhibitor) Key() RecordKey                     { return key(InhibitorRecord, fenceID(r.Fence)) }
func (r Inhibitor) recordMember() assignment.MemberKey { return r.Fence.Member }
func (r Inhibitor) valid(installation string) bool {
	if !r.Fence.Valid() || !validMember(r.Fence.Member, installation) || len(r.Entries) == 0 {
		return false
	}
	seen := map[assignment.ObservationKey]bool{}
	for _, entry := range r.Entries {
		fact := entry.Observation
		if fact.Scope != r.Fence || !validFact(fact) || fact.Status == assignment.Present || seen[fact.Key] {
			return false
		}
		seen[fact.Key] = true
	}
	return true
}

// Quota holds a provider limit observation for an authenticated reader.
type Quota struct {
	Provider, Identity, Bucket string
	Remaining, Limit           uint64
	Reset                      time.Time
	Evidence                   assignment.Digest
}

func (r Quota) Key() RecordKey                     { return key(QuotaRecord, r.Provider, r.Identity, r.Bucket) }
func (r Quota) recordMember() assignment.MemberKey { return assignment.MemberKey{} }
func (r Quota) valid(string) bool {
	return r.Provider != "" && r.Identity != "" && r.Bucket != "" && r.Limit > 0 &&
		r.Remaining <= r.Limit && !r.Reset.IsZero() && r.Evidence != (assignment.Digest{})
}

// Audit records an immutable administrative decision with an evidence digest.
type Audit struct {
	Member           assignment.MemberKey
	ID               assignment.Digest
	Action           string
	Assignment       assignment.AssignmentKey
	Generation       assignment.Generation
	Launch           assignment.LaunchID
	Evidence         assignment.Digest
	LaunchResolution OperatorLaunchAudit `json:",omitzero"`
}

type OperatorLaunchAudit struct {
	Thread                assignment.ThreadKey `json:",omitzero"`
	Epoch                 uint64
	UID                   uint32
	Version, FenceVersion assignment.Version
	Request, Binding      assignment.Digest
}

func (r Audit) Key() RecordKey                     { return key(AuditRecord, append(memberFields(r.Member), r.ID)...) }
func (r Audit) recordMember() assignment.MemberKey { return r.Member }
func (r Audit) valid(installation string) bool {
	if !validMember(r.Member, installation) || r.ID == (assignment.Digest{}) || r.Action == "" ||
		r.Evidence == (assignment.Digest{}) {
		return false
	}
	if a := r.LaunchResolution; a != (OperatorLaunchAudit{}) {
		if a.Epoch == 0 || a.Version == 0 || a.Request == (assignment.Digest{}) || a.Binding == (assignment.Digest{}) ||
			r.Launch == (assignment.LaunchID{}) {
			return false
		}
		switch assignment.LaunchRecoveryAction(r.Action) {
		case assignment.RecordLaunchStarted, assignment.RecordLaunchFinished, assignment.ConfirmLaunchNotStarted, assignment.RetireLaunchUncertain:
		default:
			return false
		}
		if a.Thread != (assignment.ThreadKey{}) {
			return r.Assignment == (assignment.AssignmentKey{}) && r.Generation == 0 && a.FenceVersion == 0 &&
				a.Thread.Member == r.Member && validThread(a.Thread, installation)
		}
		if !r.Assignment.Valid() {
			return false
		}
	}
	if r.Assignment != (assignment.AssignmentKey{}) {
		return r.Assignment.Valid() && r.Assignment.Member == r.Member && r.Generation > 0
	}
	return r.Generation == 0 && r.Launch == (assignment.LaunchID{})
}

func validEffect(effect assignment.Effect, installation string) bool {
	k := effect.Key
	if k.Action == "" || k.Destination.Provider == "" || k.Destination.Target == "" ||
		!validMember(k.Destination.Member, installation) || effect.Payload == (assignment.Digest{}) {
		return false
	}
	for _, event := range k.Events {
		if !event.Valid() {
			return false
		}
	}
	switch effect.State {
	case assignment.EffectPending, assignment.EffectCancelled:
		return true
	case assignment.EffectDispatched, assignment.EffectAmbiguous, assignment.EffectConfirmed:
		return effect.Proof != (assignment.Digest{})
	default:
		return false
	}
}

func validThread(t assignment.ThreadKey, installation string) bool {
	_, err := assignment.ParseSlackStamp(t.Root)
	return validMember(t.Member, installation) && t.Workspace != "" && t.Channel != "" && err == nil
}

func validMember(member assignment.MemberKey, installation string) bool {
	return member.Valid() && member.Installation == installation
}

func memberFields(member assignment.MemberKey) []any {
	return []any{member.Installation, member.Member}
}

func fenceID(f assignment.FenceKey) assignment.Digest {
	return digest("fence", f.Member.Installation, f.Member.Member, string(f.Role),
		f.Target.Repo.Host, f.Target.Repo.ID, string(f.Target.Kind), f.Target.Number)
}

func key(kind RecordKind, fields ...any) RecordKey {
	return RecordKey{kind, digest(string(kind), fields...)}
}

func digest(kind string, fields ...any) assignment.Digest {
	var data []byte
	add := func(value []byte) {
		data = binary.BigEndian.AppendUint64(data, uint64(len(value)))
		data = append(data, value...)
	}
	add(binary.BigEndian.AppendUint64(nil, 1))
	add([]byte(kind))
	for _, field := range fields {
		switch v := field.(type) {
		case string:
			add([]byte(v))
		case uint64:
			add(binary.BigEndian.AppendUint64(nil, v))
		case assignment.Digest:
			add(v[:])
		default:
			panic("unsupported reconciliation key field")
		}
	}
	return sha256.Sum256(data)
}
