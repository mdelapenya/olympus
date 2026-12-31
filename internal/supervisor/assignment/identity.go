package assignment

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"strings"
)

// Digest is a complete SHA-256 digest of canonical data or verified evidence.
type Digest [32]byte

type MemberKey struct{ Installation, Member string }

type RepoKey struct {
	Host string
	ID   uint64
}

type SubjectKind string

const (
	Issue SubjectKind = "issue"
	PR    SubjectKind = "pr"
)

type Subject struct {
	Repo   RepoKey
	Kind   SubjectKind
	Number uint64
}

type Role string
type Phase string

const (
	Author         Role  = "author"
	Reviewer       Role  = "reviewer"
	Plan           Phase = "plan"
	Implementation Phase = "implementation"
)

type AssignmentKey struct {
	Member MemberKey
	Role   Role
	Phase  Phase
	Target Subject
}

// FenceKey covers both phases of an exact member, role and subject.
type FenceKey struct {
	Member MemberKey
	Role   Role
	Target Subject
}

func (key AssignmentKey) Fence() FenceKey {
	return FenceKey{key.Member, key.Role, key.Target}
}

func (member MemberKey) Valid() bool {
	return member.Installation != "" && member.Member != ""
}

func (repo RepoKey) Valid() bool {
	return repo.Host != "" && repo.Host == strings.ToLower(repo.Host) &&
		!strings.ContainsAny(repo.Host, "/:@ \t\n\r") && repo.ID > 0
}

func (subject Subject) Valid() bool {
	return subject.Repo.Valid() && subject.Number > 0 && (subject.Kind == Issue || subject.Kind == PR)
}

func (key FenceKey) Valid() bool {
	return key.Member.Valid() && key.Target.Valid() && (key.Role == Author || key.Role == Reviewer)
}

func (key AssignmentKey) Valid() bool {
	if !key.Fence().Valid() {
		return false
	}
	switch key.Phase {
	case Plan:
		return key.Target.Kind == Issue
	case Implementation:
		return key.Role == Author || key.Target.Kind == PR
	default:
		return false
	}
}

type SlackKey struct{ Workspace, Channel, RootTS, MessageTS string }

type ThreadKey struct {
	Member                   MemberKey
	Workspace, Channel, Root string
	Segment                  uint64
}

type ForgeKind string

const (
	ForgeIssue        ForgeKind = "issue"
	ForgePR           ForgeKind = "pr"
	ForgeIssueComment ForgeKind = "issue-comment"
	ForgeReview       ForgeKind = "review"
	ForgeReply        ForgeKind = "inline-reply"
)

type ForgeKey struct {
	Repo RepoKey
	Kind ForgeKind
	ID   uint64
}

// SourceKey has exactly one populated arm.
type SourceKey struct {
	Slack SlackKey
	Forge ForgeKey
}

type RecipientKey struct {
	Member MemberKey
	Source SourceKey
}

type EventRef struct {
	Recipient RecipientKey
	Revision  Digest
}

func (slack SlackKey) Valid() bool {
	root, rootErr := ParseSlackStamp(slack.RootTS)
	message, messageErr := ParseSlackStamp(slack.MessageTS)
	return slack.Workspace != "" && slack.Channel != "" &&
		rootErr == nil && messageErr == nil && root.Compare(message) <= 0
}

func (source SourceKey) Valid() bool {
	if source.Slack != (SlackKey{}) {
		return source.Forge == (ForgeKey{}) && source.Slack.Valid()
	}
	forge := source.Forge
	if !forge.Repo.Valid() || forge.ID == 0 {
		return false
	}
	switch forge.Kind {
	case ForgeIssue, ForgePR, ForgeIssueComment, ForgeReview, ForgeReply:
		return true
	}
	return false
}

func (event EventRef) Valid() bool {
	return event.Recipient.Member.Valid() && event.Recipient.Source.Valid() && event.Revision != (Digest{})
}

// Revision pins the applicable checkout and proposal. A PR reached through an
// issue binding remains separate from the assignment's stable issue target.
type Revision struct {
	Head, Base string
	Plan       Digest
}

type PRBinding struct {
	Subject  Subject
	Head     string
	Author   string
	Evidence Digest
}

type GrantRevision Digest
type LaunchID Digest
type EffectID Digest

type encoder []byte

func (e *encoder) add(value []byte) {
	*e = binary.BigEndian.AppendUint64(*e, uint64(len(value)))
	*e = append(*e, value...)
}

func (e *encoder) str(value string) { e.add([]byte(value)) }

func (e *encoder) num(value uint64) { e.add(binary.BigEndian.AppendUint64(nil, value)) }

func keyEncoder(kind string) encoder {
	var e encoder
	e.num(1)
	e.str(kind)
	return e
}

func (e *encoder) member(key MemberKey) {
	e.str(key.Installation)
	e.str(key.Member)
}

func (e *encoder) repo(key RepoKey) {
	e.str(key.Host)
	e.num(key.ID)
}

func (e *encoder) assignment(key AssignmentKey) {
	e.member(key.Member)
	e.str(string(key.Role))
	e.str(string(key.Phase))
	e.repo(key.Target.Repo)
	e.str(string(key.Target.Kind))
	e.num(key.Target.Number)
}

func (e *encoder) thread(key ThreadKey) {
	e.member(key.Member)
	e.str(key.Workspace)
	e.str(key.Channel)
	e.str(key.Root)
	e.num(key.Segment)
}

func (e *encoder) event(event EventRef) {
	key := event.Recipient
	e.member(key.Member)
	if key.Source.Slack != (SlackKey{}) {
		e.str("slack")
		slack := key.Source.Slack
		e.str(slack.Workspace)
		e.str(slack.Channel)
		e.str(slack.RootTS)
		e.str(slack.MessageTS)
	} else {
		e.str("forge")
		e.repo(key.Source.Forge.Repo)
		e.str(string(key.Source.Forge.Kind))
		e.num(key.Source.Forge.ID)
	}
	e.add(event.Revision[:])
}

func (e *encoder) revision(revision Revision) {
	e.str(revision.Head)
	e.str(revision.Base)
	e.add(revision.Plan[:])
}

// ID methods encode canonical, versioned tuples. Inputs must pass the applicable
// shape checks before their IDs enter durable state.
func (key AssignmentKey) ID() Digest {
	e := keyEncoder("assignment")
	e.assignment(key)
	return sha256.Sum256(e)
}

func (key ThreadKey) ID() Digest {
	e := keyEncoder("thread")
	e.thread(key)
	return sha256.Sum256(e)
}

func (event EventRef) ID() Digest {
	e := keyEncoder("event")
	e.event(event)
	return sha256.Sum256(e)
}

func (reservation Reservation) LaunchID() LaunchID {
	e := keyEncoder("launch")
	e.assignment(reservation.Assignment)
	e.num(uint64(reservation.Generation))
	e.num(uint64(reservation.Version))
	e.add(reservation.Nonce[:])
	e.num(reservation.Attempt)
	return sha256.Sum256(e)
}

type Destination struct {
	Member   MemberKey
	Ordinal  uint64
	Provider string
	Target   string
}

type EffectKey struct {
	Assignment  AssignmentKey
	Thread      ThreadKey
	Generation  Generation
	Action      string
	Destination Destination
	Events      []EventRef
	Revision    Revision
}

func (key EffectKey) ID() EffectID {
	e := keyEncoder("effect")
	if key.Assignment != (AssignmentKey{}) {
		e.str("assignment")
		e.assignment(key.Assignment)
	} else {
		e.str("thread")
		e.thread(key.Thread)
	}
	e.num(uint64(key.Generation))
	e.str(key.Action)
	e.member(key.Destination.Member)
	e.num(key.Destination.Ordinal)
	e.str(key.Destination.Provider)
	e.str(key.Destination.Target)
	e.num(uint64(len(key.Events)))
	for _, event := range key.Events {
		e.event(event)
	}
	e.revision(key.Revision)
	return sha256.Sum256(e)
}

// SlackStamp retains the exact provider ID while exposing its comparable time.
type SlackStamp struct {
	Raw  string
	Sec  int64
	Nsec uint32
}

var errSlackStamp = errors.New("invalid Slack timestamp")

func ParseSlackStamp(raw string) (SlackStamp, error) {
	const maxSeconds = 253402300799
	seconds, fraction, ok := strings.Cut(raw, ".")
	if !ok || seconds == "" || len(fraction) < 1 || len(fraction) > 9 {
		return SlackStamp{}, errSlackStamp
	}
	var sec int64
	for _, digit := range []byte(seconds) {
		if digit < '0' || digit > '9' {
			return SlackStamp{}, errSlackStamp
		}
		value := int64(digit - '0')
		if sec > (maxSeconds-value)/10 {
			return SlackStamp{}, errSlackStamp
		}
		sec = sec*10 + value
	}
	var nsec uint32
	for _, digit := range []byte(fraction) {
		if digit < '0' || digit > '9' {
			return SlackStamp{}, errSlackStamp
		}
		nsec = nsec*10 + uint32(digit-'0')
	}
	for i := len(fraction); i < 9; i++ {
		nsec *= 10
	}
	if sec == 0 && nsec == 0 {
		return SlackStamp{}, errSlackStamp
	}
	return SlackStamp{raw, sec, nsec}, nil
}

func (stamp SlackStamp) Compare(other SlackStamp) int {
	switch {
	case stamp.Sec < other.Sec || stamp.Sec == other.Sec && stamp.Nsec < other.Nsec:
		return -1
	case stamp.Sec > other.Sec || stamp.Nsec > other.Nsec && stamp.Sec == other.Sec:
		return 1
	}
	return 0
}
