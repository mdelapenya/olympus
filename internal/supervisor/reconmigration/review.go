package reconmigration

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// VerifiedReview is the private verifier's positive evidence for one legacy
// approval to review. The verifier establishes a unique addressed request,
// canonical repository, exact prior review, current open/assigned PR, current
// role grant and reviewer/author identities. Digests refer to those distinct
// evidence records. A session, checkout, or relay hint cannot supply them.
type VerifiedReview struct {
	Key                                                       assignment.AssignmentKey
	Repository                                                string
	Source                                                    assignment.SlackKey
	Actor, LegacyDigest, Author, Reviewer, ReviewedHead       string
	InitialPin                                                string
	ReviewID                                                  uint64
	ReviewedAt                                                time.Time
	SourceRevision, SourceProof, MembershipProof, ReviewProof assignment.Digest
	Grant                                                     assignment.GrantRevision
}

type reviewSource struct {
	Member assignment.MemberKey
	Source assignment.SlackKey
}

func (c *conversion) recoverReviews(proofs []VerifiedReview) {
	bySubject := map[assignment.AssignmentKey]int{}
	bySource := map[reviewSource]int{}
	accepted := map[reviewSource]bool{}
	reported := map[reviewSource]bool{}
	for _, proof := range proofs {
		bySubject[proof.Key]++
		bySource[reviewSource{proof.Key.Member, proof.Source}]++
	}
	for _, proof := range proofs {
		source := reviewSource{proof.Key.Member, proof.Source}
		reported[source] = true
		if bySubject[proof.Key] != 1 || bySource[source] != 1 {
			c.associationDiagnostic(source, "ambiguous-association")
			continue
		}
		if reason := c.recoverReview(proof); reason != "" {
			if _, fenced := c.state.Fences[proof.Key.Fence()]; reason == "association-retired" && fenced {
				c.scopedDiagnostic(source, reason)
				c.audit(source.Member, "legacy-association-"+reason, source, digest(source))
			} else {
				c.associationDiagnostic(source, reason)
			}
			continue
		}
		accepted[source] = true
	}
	for _, name := range slices.Sorted(maps.Keys(c.members)) {
		member := c.members[name]
		for ts, mention := range member.journal.Mentions {
			if mention == nil {
				c.diagnostic([]any{member.member, ts}, "invalid-mention-record")
				continue
			}
			source := reviewSource{member.member, assignment.SlackKey{Workspace: member.policy.Workspace,
				Channel: member.policy.Channel, RootTS: mention.Thread, MessageTS: ts}}
			if accepted[source] || reported[source] {
				continue
			}
			switch {
			case mention.Subject < 0:
				c.associationDiagnostic(source, "ambiguous-association")
			case mention.Subject > 0 || mention.Verdict == "REVIEW" || strings.HasPrefix(mention.Owner, "review-"):
				const reason = "missing-verified-association"
				if c.retiredReviewSource(member, source, mention) {
					c.scopedDiagnostic(source, "association-retired")
					c.audit(source.Member, "legacy-association-"+reason, source, digest(source))
				} else {
					c.associationDiagnostic(source, reason)
				}

			}
		}
	}
}

func (c *conversion) associationDiagnostic(source reviewSource, reason string) {
	c.diagnostic(source, reason)
	if member := c.members[source.Member.Member]; member != nil && member.member == source.Member {
		c.audit(source.Member, "legacy-association-"+reason, source, digest(source))
	}
}

func (c *conversion) recoverReview(p VerifiedReview) string {
	m := c.members[p.Key.Member.Member]
	if m == nil || m.member != p.Key.Member || !m.policyReady || m.blocked {
		return "member-enrollment-unverified"
	}
	repo := c.pins[strings.ToLower(p.Repository)]
	if !p.Key.Valid() || p.Key.Role != assignment.Reviewer || p.Key.Phase != assignment.Implementation ||
		!repo.Valid() || p.Key.Target.Repo != repo || p.Key.Target.Number > uint64(^uint(0)>>1) {
		return "repository-or-target-unverified"
	}
	if _, retired := c.state.Fences[p.Key.Fence()]; retired {
		return "association-retired"
	}
	if m.holdMember || len(c.state.Assignments[p.Key].Protections) > 0 {
		return "previous-work-unresolved"
	}
	state := &m.journal.legacyReviews
	nativeSince := m.native.Since
	author := primaryAuthor(m.policy, p.Author, p.Actor)
	primary := strings.EqualFold(m.policy.Repo, p.Repository)
	if !primary {
		state = m.journal.Repositories[p.Repository]
		nativeSince = m.native.Repositories[p.Repository]
		author = slices.Contains(m.repositories[p.Repository], legacyPeer{p.Author, p.Actor})
		if state == nil || state.Grant == "" {
			return "secondary-grant-unverified"
		}
	}
	if !p.Source.Valid() || p.Source.Workspace != m.policy.Workspace || p.Source.Channel != m.policy.Channel ||
		p.Actor == "" || p.Actor == m.policy.Bot || !primarySender(m, p.Actor) || !author ||
		p.Reviewer != m.policy.Reviewer || strings.EqualFold(p.Reviewer, p.Author) ||
		!freshSource(p.Source.MessageTS, m.policy.Since, m.mentions.Since, nativeSince) {
		return "source-or-recipient-unverified"
	}
	if !hexID(p.ReviewedHead, 40) || !hexID(p.LegacyDigest, 24) || p.ReviewID == 0 || p.ReviewedAt.IsZero() ||
		p.InitialPin != "" && !hexID(p.InitialPin, 40) ||
		p.SourceRevision == (assignment.Digest{}) || p.SourceProof == (assignment.Digest{}) ||
		p.MembershipProof == (assignment.Digest{}) || p.ReviewProof == (assignment.Digest{}) ||
		p.Grant == (assignment.GrantRevision{}) {
		return "legacy-proof-incomplete"
	}
	mention := m.journal.Mentions[p.Source.MessageTS]
	if mention == nil || mention.Request != p.Source.MessageTS || mention.Thread != p.Source.RootTS ||
		mention.Actor != p.Actor || mention.Digest != p.LegacyDigest || mention.Operator != "" {
		return "saved-source-mismatch"
	}
	n := int(p.Key.Target.Number)
	session, reason := m.reviewLineage(p, state, mention, n, primary)
	if reason != "" {
		return reason
	}
	c.sequence++
	source := assignment.SourceKey{Slack: p.Source}
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: p.Key.Member, Source: source}, Revision: p.SourceRevision}
	revision := assignment.Revision{Head: p.ReviewedHead}
	turn := assignment.TurnFinished
	if session.State == "waiting" {
		turn = assignment.TurnWaiting
	}
	generation := assignment.Generation(1)
	if job := state.Jobs[n]; job != nil && job.Generation > 0 {
		generation = assignment.Generation(job.Generation)
	}
	proof := digest(p)
	event := assignment.Event{Ref: ref, Sequence: c.sequence, Generation: generation, Revision: revision,
		State: assignment.EventDelivered, Receipt: p.ReviewProof, AuthorityProof: proof}
	c.state.Assignments[p.Key] = assignment.Assignment{
		Key: p.Key, Version: 1, Generation: generation, Subscription: true, Turn: turn, Grant: p.Grant,
		Revision: revision, RevisionOrder: c.sequence, Authority: ref, Events: map[assignment.EventRef]assignment.Event{ref: event},
	}
	stream := reconstore.StreamKey{Assignment: p.Key, Generation: generation, Stream: "github-review",
		Thread: assignment.ThreadKey{Member: p.Key.Member, Workspace: p.Source.Workspace, Channel: p.Source.Channel,
			Root: p.Source.RootTS}, Subscription: digest([]any{p.Key, generation, ref})}
	c.put(reconstore.Subscription{Stream: stream, Active: true, Evidence: proof})
	c.put(ReviewReceiptAudit(ref, p.ReviewProof))
	c.report.Counts.Bindings++
	return ""
}

func (m *memberFiles) reviewLineage(p VerifiedReview, state *legacyReviews, mention *legacyMention, n int, primary bool) (legacySession, string) {
	var session legacySession
	expectedEvent := p.Source.MessageTS
	id := p.Source.Workspace + "/" + p.Source.Channel + "/" + p.Source.MessageTS
	existing := state.ReviewSessions[n]
	receipt, retainedReceipt := state.Receipts[id]
	if retainedReceipt || existing.Request != "" {
		pin := p.InitialPin
		if pin == "" {
			pin = p.ReviewedHead
		}
		if !retainedReceipt || existing.Request != id || receipt.ID != id || receipt.Actor != p.Actor ||
			receipt.Thread != p.Source.RootTS || receipt.PR != n || existing.Head != p.ReviewedHead ||
			receipt.Head != "" && receipt.Head != pin || p.InitialPin != "" && receipt.Head != p.InitialPin {
			return legacySession{}, "saved-review-lineage-mismatch"
		}
		session = existing.Status
		expectedEvent = p.ReviewedHead
		if session.Assignment == "" && existing.Previous != "" {
			// A previous transfer can keep only the original session UUID.
			// Find the exact captured terminal receipt, never match by PR alone.
			for _, candidate := range m.sessions {
				if candidate.Session == existing.Previous && candidate.Event == p.Source.MessageTS {
					if session.Assignment != "" {
						return legacySession{}, "ambiguous-association"
					}
					session = candidate
					expectedEvent = p.Source.MessageTS
				}
			}
		}
	} else {
		// Generic v1 sessions never grant a review. A pre-existing exact
		// administrative recovery pin plus positive evidence is required.
		if mention.Subject < 0 || mention.Subject > 0 && mention.Subject != n {
			return legacySession{}, "ambiguous-association"
		}
		if !primary || m.native.RecoverReview != p.Source.MessageTS ||
			!freshSource(p.Source.MessageTS, m.policy.Since, m.native.EventsSince) ||
			mention.Phase != "dispatched" || mention.Owner != "" {
			return legacySession{}, "legacy-recovery-pin-missing"
		}
		thread := mention.Thread
		if mention.Anchor != "" {
			thread = mention.Anchor
		}
		session = m.journal.ThreadSessions[thread]
		if session.PR != 0 && session.PR != n || session.Issue != 0 {
			return legacySession{}, "saved-review-lineage-mismatch"
		}
	}
	if detached, ok := m.sessions[session.Assignment]; ok {
		if detached.Event != expectedEvent || session.Event != "" && detached.Event != session.Event ||
			session.Session != "" && detached.Session != session.Session || detached.Turns < session.Turns {
			return legacySession{}, "saved-review-lineage-mismatch"
		}
		session = detached
	}
	if !session.RevokedAt.IsZero() || mention.Phase == "retired" {
		return legacySession{}, "association-retired"
	}
	if session.Assignment == "" || !legacyUUID(session.Session) || session.Turns <= 0 ||
		session.Event != expectedEvent || session.Started.IsZero() || session.Updated.Before(session.Started) ||
		session.State != "complete" && session.State != "waiting" ||
		p.ReviewedAt.Before(session.Started.Truncate(time.Second)) || p.ReviewedAt.After(session.Updated) {
		return legacySession{}, "saved-review-lineage-mismatch"
	}
	return session, ""
}

func freshSource(ts string, enrolled time.Time, lowerBounds ...string) bool {
	stamp, err := assignment.ParseSlackStamp(ts)
	if err != nil || time.Unix(stamp.Sec, int64(stamp.Nsec)).Before(enrolled) {
		return false
	}
	for _, raw := range lowerBounds {
		bound, err := assignment.ParseSlackStamp(raw)
		if err != nil || time.Unix(bound.Sec, int64(bound.Nsec)).Before(enrolled) || stamp.Compare(bound) <= 0 {
			return false
		}
	}
	return true
}

func primaryAuthor(p legacyPolicy, author, actor string) bool {
	return author != "" && (author == p.Author && actor == p.Sender ||
		slices.Contains(p.AdditionalAuthors[:], legacyPeer{author, actor}))
}

func primarySender(m *memberFiles, actor string) bool {
	if actor == m.policy.Sender || actor == m.policy.Chief || slices.Contains(m.mentions.Senders, actor) {
		return true
	}
	for _, peer := range m.policy.AdditionalAuthors {
		if actor == peer.Bot {
			return true
		}
	}
	return false
}

func hexID(s string, size int) bool {
	return len(s) == size && strings.Trim(s, "0123456789abcdef") == ""
}

func legacyUUID(id string) bool {
	return len(id) == 36 && id[8] == '-' && id[13] == '-' && id[18] == '-' && id[23] == '-' &&
		hexID(strings.ReplaceAll(id, "-", ""), 32)
}
