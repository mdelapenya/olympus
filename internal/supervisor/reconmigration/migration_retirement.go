package reconmigration

import (
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// ReviewReceiptAudit identifies the original verified binding from the
// importer, including stores staged before base hydration was available.
func ReviewReceiptAudit(ref assignment.EventRef, proof assignment.Digest) reconstore.Audit {
	const action = "verified-legacy-review"
	return reconstore.Audit{Member: ref.Recipient.Member, ID: digest([]any{action, ref}), Action: action, Evidence: proof}
}

// A retained native receipt can identify a retired association without
// creating authority for the old request. Require a unique exact binding.
func (c *conversion) retiredReviewSource(m *memberFiles, source reviewSource, mention *legacyMention) bool {
	k := source.Source
	if !k.Valid() || k.MessageTS != mention.Request || k.RootTS != mention.Thread || mention.Actor == "" {
		return false
	}
	id := k.Workspace + "/" + k.Channel + "/" + k.MessageTS
	var matches int
	var retired bool
	check := func(repo string, reviews *legacyReviews) {
		if reviews == nil {
			return
		}
		receipt, ok := reviews.Receipts[id]
		if !ok {
			return
		}
		matches++
		if receipt.ID != id || receipt.Actor != mention.Actor || receipt.Thread != k.RootTS ||
			mention.Subject > 0 && mention.Subject != receipt.PR ||
			mention.SubjectRepo != "" && !strings.EqualFold(mention.SubjectRepo, repo) ||
			mention.SubjectKind != "" && mention.SubjectKind != "pull" {
			return
		}
		key := reviewKey(m.member, c.pins[strings.ToLower(repo)], receipt.PR)
		if _, fenced := c.state.Fences[key.Fence()]; key.Valid() && fenced {
			retired = true
		}
	}
	check(m.policy.Repo, &m.journal.legacyReviews)
	for repo, reviews := range m.journal.Repositories {
		check(repo, reviews)
	}
	if matches > 0 {
		return matches == 1 && retired
	}
	// A refused legacy request may have been classified before saving a
	// receipt. Its explicit PR routing decision must match an imported fence.
	if mention.Phase != "retired" || mention.Routing != "review-retired" || mention.SubjectKind != "pull" {
		return false
	}
	key := reviewKey(m.member, c.pins[strings.ToLower(mention.SubjectRepo)], mention.Subject)
	_, fenced := c.state.Fences[key.Fence()]
	return key.Valid() && fenced
}
