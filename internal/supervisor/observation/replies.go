package observation

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

// ThreadScope isolates one reader and recipient. Sequences for root metadata
// and replies are allocated by the writer in this common thread order domain.
type ThreadScope struct {
	Member    assignment.MemberKey
	Reader    string
	Workspace string
	Channel   string
	Root      string
}

func (s ThreadScope) valid() bool {
	return s.Member.Valid() && s.Reader != "" && s.rootKey().Valid()
}

func (s ThreadScope) rootKey() assignment.SlackKey {
	return assignment.SlackKey{Workspace: s.Workspace, Channel: s.Channel, RootTS: s.Root, MessageTS: s.Root}
}

func (s ThreadScope) matches(scope ScanScope) bool {
	return scope.Provider == Slack && scope.Member == s.Member && scope.Reader == s.Reader &&
		scope.Workspace == s.Workspace && scope.Channel == s.Channel && scope.Root == s.Root
}

type RootMetadata struct {
	Count  uint64
	Latest string
}

type RootSample struct {
	Scope    ThreadScope
	Epoch    uint64
	Seq      uint64
	Metadata Field[RootMetadata]
	Fresh    bool
}

func (s RootSample) valid() bool {
	if !s.Scope.valid() || s.Epoch == 0 || s.Seq == 0 || !s.Metadata.Verified() {
		return false
	}
	meta := s.Metadata.Value
	if meta.Count == 0 {
		return meta.Latest == ""
	}
	root, _ := assignment.ParseSlackStamp(s.Scope.Root)
	latest, err := assignment.ParseSlackStamp(meta.Latest)
	return err == nil && latest.Compare(root) > 0
}

// Reply contains an exact revision, including the actor and routing-relevant
// content in the digest. A provider adapter verifies identity and provenance.
type Reply struct {
	Key      assignment.SlackKey
	Revision assignment.Digest
	Proof    assignment.Digest
}

type ReplyVersion struct {
	Revision assignment.Digest
	Proof    assignment.Digest
	Seq      uint64
	Deleted  bool
}

type ReplyChange struct {
	Key     assignment.SlackKey
	Version ReplyVersion
}

// ThreadState keeps advertised metadata, coverage and exact reply revisions
// separate. Through is a high-water mark, including deleted reply timestamps.
type ThreadState struct {
	Scope        ThreadScope
	Epoch        uint64
	Metadata     RootSample
	Settled      bool
	Through      string
	Replies      map[string]ReplyVersion
	LastReplySeq uint64
	CompleteSeq  uint64
	LastAttempt  time.Time
	LastFull     time.Time
}

func NewThread(scope ThreadScope, epoch uint64) ThreadState {
	return ThreadState{Scope: scope, Epoch: epoch}
}

// ObserveRoot replaces metadata from a newer authoritative sample. Two fresh
// coherent zero snapshots can settle discovery and retract earlier replies.
func (s ThreadState) ObserveRoot(sample RootSample) (ThreadState, []ReplyChange, error) {
	if !s.Scope.valid() || s.Scope != sample.Scope || s.Epoch != sample.Epoch {
		return s, nil, ErrScope
	}
	if !sample.valid() {
		if sample.Metadata.Status == Known {
			return s, nil, ErrCoverage
		}
		return s, nil, nil
	}
	if sample.Seq < s.Metadata.Seq {
		return s, nil, nil
	}
	if sample.Seq == s.Metadata.Seq {
		if sample != s.Metadata {
			return s, nil, ErrConflict
		}
		return s, nil, nil
	}
	next := s
	next.Metadata = sample
	if s.Metadata.Metadata.Value != sample.Metadata.Value {
		next.Settled = false
	}
	if sample.Metadata.Value.Count == 0 && s.Metadata.valid() && s.Metadata.Metadata.Value.Count == 0 &&
		s.Metadata.Fresh && sample.Fresh && s.Metadata.Seq >= s.LastReplySeq {
		next.Settled = true
		next.CompleteSeq = max(next.CompleteSeq, sample.Seq)
		if s.Settled && s.Metadata.Metadata.Value.Count == 0 {
			return next, nil, nil
		}
		next.Replies = maps.Clone(s.Replies)
		return next, next.retract(nil, sample.Seq, sample.Metadata.Proof), nil
	}
	return next, nil, nil
}

// ReplyScan contains the deduplicated positive rows captured for a read,
// including individually verified rows from incomplete pages. Exhaustive is
// certified by the adapter only when the query covers the entire thread.
// A missing thread response can be represented with an incomplete Cursor.
type ReplyScan struct {
	Cursor     Cursor
	Before     RootSample
	After      RootSample
	Replies    []Reply
	Exhaustive bool
	Checked    time.Time
	Proof      assignment.Digest
}

// ReconcileReplies computes changes and a candidate state. Persist both with
// the recipient dispositions and relevant cursor in one writer commit.
func (s ThreadState) ReconcileReplies(scan ReplyScan) (ThreadState, []ReplyChange, error) {
	if !s.Scope.valid() || !scan.Cursor.Read.Valid() || !s.Scope.matches(scan.Cursor.Read.Scope) ||
		s.Epoch != scan.Cursor.Read.Epoch {
		return s, nil, ErrScope
	}
	seq := scan.Cursor.Read.Seq
	replies := make(map[string]Reply, len(scan.Replies))
	for _, reply := range scan.Replies {
		key := reply.Key
		if !key.Valid() || key.Workspace != s.Scope.Workspace || key.Channel != s.Scope.Channel ||
			key.RootTS != s.Scope.Root || key.MessageTS == key.RootTS {
			return s, nil, ErrScope
		}
		root, _ := assignment.ParseSlackStamp(key.RootTS)
		stamp, _ := assignment.ParseSlackStamp(key.MessageTS)
		if stamp.Compare(root) <= 0 || reply.Revision == (assignment.Digest{}) || reply.Proof == (assignment.Digest{}) {
			return s, nil, ErrCoverage
		}
		if previous, ok := replies[key.MessageTS]; ok && previous.Revision != reply.Revision {
			return s, nil, ErrConflict
		}
		replies[key.MessageTS] = reply
	}

	next := s
	if scan.Checked.After(s.LastAttempt) {
		next.LastAttempt = scan.Checked
	}
	next.Replies = maps.Clone(s.Replies)
	if next.Replies == nil {
		next.Replies = make(map[string]ReplyVersion)
	}
	var changes []ReplyChange
	for ts, reply := range replies {
		old, seen := next.Replies[ts]
		if seq < s.CompleteSeq || seq == s.CompleteSeq && !seen || seq < old.Seq {
			continue
		}
		if seq == old.Seq {
			if old.Revision != reply.Revision || old.Deleted {
				return s, nil, ErrConflict
			}
			continue
		}
		version := ReplyVersion{Revision: reply.Revision, Proof: reply.Proof, Seq: seq}
		next.Replies[ts] = version
		next.LastReplySeq = max(next.LastReplySeq, seq)
		if old.Revision != version.Revision || old.Deleted {
			changes = append(changes, ReplyChange{Key: reply.Key, Version: version})
			if next.Metadata.valid() && next.Metadata.Metadata.Value.Count == 0 {
				next.Settled = false
			}
		}
	}
	if scan.coherentFor(s) {
		meta := scan.After.Metadata.Value
		// Metadata for an exhaustive result must agree with the captured set.
		// An incremental empty page cannot cover an advertised reply.
		latest := latestReply(replies)
		if scan.Exhaustive && meta.Count == uint64(len(replies)) && latestMatches(meta.Latest, latest, replies) {
			next.Metadata = scan.After
			next.Through = laterReply(next.Through, latest)
			next.Settled = true
			next.CompleteSeq = max(next.CompleteSeq, seq)
			if scan.Checked.After(s.LastFull) {
				next.LastFull = scan.Checked
			}
			changes = append(changes, next.retract(replies, seq, scan.Proof)...)
		} else if !scan.Exhaustive && meta.Count > 0 && latestMatches(meta.Latest, latest, replies) &&
			s.CompleteSeq > 0 && meta.Count == next.presentCount() {
			next.Metadata = scan.After
			next.Through = laterReply(next.Through, latest)
			next.Settled = true
		}
	}
	slices.SortFunc(changes, compareChanges)
	return next, changes, nil
}

func (scan ReplyScan) coherentFor(state ThreadState) bool {
	seq := scan.Cursor.Read.Seq
	if !scan.Cursor.Complete() || scan.Proof == (assignment.Digest{}) ||
		seq < state.CompleteSeq || seq < state.LastReplySeq {
		return false
	}
	before, after := scan.Before, scan.After
	return before.valid() && after.valid() && before.Fresh && after.Fresh &&
		before.Scope == state.Scope && after.Scope == state.Scope &&
		before.Epoch == state.Epoch && after.Epoch == state.Epoch &&
		before.Seq <= seq && seq <= after.Seq && before.Seq < after.Seq &&
		after.Seq >= state.Metadata.Seq &&
		(after.Seq != state.Metadata.Seq || after == state.Metadata) &&
		(state.Metadata.Seq <= before.Seq || state.Metadata.Metadata.Value == after.Metadata.Value) &&
		before.Metadata.Value == after.Metadata.Value
}

func (s *ThreadState) retract(present map[string]Reply, seq uint64, proof assignment.Digest) []ReplyChange {
	var changes []ReplyChange
	for ts, prior := range s.Replies {
		if _, ok := present[ts]; ok || prior.Deleted || prior.Seq > seq {
			continue
		}
		version := ReplyVersion{Revision: prior.Revision, Proof: proof, Seq: seq, Deleted: true}
		s.Replies[ts] = version
		key := s.Scope.rootKey()
		key.MessageTS = ts
		changes = append(changes, ReplyChange{Key: key, Version: version})
	}
	slices.SortFunc(changes, compareChanges)
	return changes
}

func compareChanges(a, b ReplyChange) int {
	return compareReply(a.Key.MessageTS, b.Key.MessageTS)
}

func compareReply(a, b string) int {
	x, _ := assignment.ParseSlackStamp(a)
	y, _ := assignment.ParseSlackStamp(b)
	if n := x.Compare(y); n != 0 {
		return n
	}
	return strings.Compare(a, b)
}

func laterReply(a, b string) string {
	if compareReply(a, b) < 0 {
		return b
	}
	return a
}

func latestReply(replies map[string]Reply) string {
	var latest string
	for ts := range replies {
		latest = laterReply(latest, ts)
	}
	return latest
}

func latestMatches(advertised, latest string, replies map[string]Reply) bool {
	if advertised == "" || latest == "" {
		return advertised == latest
	}
	a, _ := assignment.ParseSlackStamp(advertised)
	b, _ := assignment.ParseSlackStamp(latest)
	_, seen := replies[advertised]
	return seen && a.Compare(b) == 0
}

func (s ThreadState) presentCount() uint64 {
	var count uint64
	for _, reply := range s.Replies {
		if !reply.Deleted {
			count++
		}
	}
	return count
}

// Due reports when this retained thread needs discovery or rotating exhaustive
// validation. Retry and rotation times are scheduling inputs, not evidence.
// A settled empty thread can wait for newer metadata to advertise a reply.
func (s ThreadState) Due(now time.Time, retryEvery, fullEvery time.Duration) bool {
	if !s.Metadata.valid() || !s.LastAttempt.IsZero() && now.Sub(s.LastAttempt) < retryEvery {
		return false
	}
	return !s.Settled || s.Metadata.Metadata.Value.Count > 0 &&
		(s.LastFull.IsZero() || now.Sub(s.LastFull) >= fullEvery)
}
