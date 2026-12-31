package supervisor

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// reconcilePulls is the shared journal adapter for scheduled and targeted
// reads. Only verified observations reach this transition. A failed Slack or review
// read does not discard an independently verified withdrawal.
func (e *engine) reconcilePulls(snap Snapshot) error {
	if e.native != nil {
		gate, err := authorizationGate(context.Background(), e.native.dir)
		if err != nil {
			return err
		}
		defer gate.Close()
	}
	dirty := false
	// A verified exclusion is independent of page coverage and of any
	// later exact read. A cached pull cannot erase it.
	for n, reason := range snap.excluded {
		if reason != "reassigned" && reason != "policy-excluded" {
			continue
		}
		dirty = e.revokeReviewJob(n) || dirty
		if e.native != nil && reason == "reassigned" {
			dirty = e.observeNativeMembership(n, false) || dirty
		}
	}
	for n, p := range snap.Pulls {
		if p.Number != n || snap.blocked[n] != nil && !snap.details[n] {
			continue
		}
		allowed := p.Open && p.Assigned && e.Policy.senderFor(p.Author) != ""
		if e.native != nil && snap.excluded[n] != "reassigned" && (snap.details[n] || e.nativePR(n) && snap.details == nil) {
			dirty = e.observeNativeMembership(n, allowed) || dirty
		}
		if !allowed {
			dirty = e.revokeReviewJob(n) || dirty
		}
	}
	if dirty {
		return e.save()
	}
	return nil
}

func (e *engine) revokeReviewJob(n int) bool {
	j := e.Jobs[n]
	if j == nil || j.Revoked || j.Phase == "retired" {
		return false
	}
	j.Revoked, j.RetiredAt = true, e.now().UTC()
	if untouchedReviewPlaceholder(j) {
		j.Phase = "retired"
	}
	return true
}

func untouchedReviewPlaceholder(j *Job) bool {
	return j.Phase == "waiting" && j.Request == "" && j.Thread == "" && j.Started.IsZero() &&
		j.Attempts == 0 && j.Preparations == 0 && !j.Inherited && j.ReplyID == 0 &&
		j.Verdict == "" && j.ExpectedVerdict == "" && j.PublicationDigest == "" && j.Link == "" &&
		!j.ReviewInterrupted
}

func (e *engine) observeNativeMembership(n int, allowed bool) bool {
	old, exists := e.ReviewSessions[n]
	if allowed {
		if !exists || old.RetiredAt.IsZero() || old.PresentAfterRetirement {
			return false
		}
		old.PresentAfterRetirement = true
		e.ReviewSessions[n] = old
		return true
	}
	if !old.RetiredAt.IsZero() && !old.PresentAfterRetirement && old.Request == "" {
		return false
	}
	if e.ReviewSessions == nil {
		e.ReviewSessions = map[int]ReviewSession{}
	}
	at := e.now().UTC()
	if old.RetiredAt.After(at) {
		at = old.RetiredAt
	}
	e.ReviewSessions[n] = ReviewSession{RetiredAt: at}
	e.retireReviewAlerts(n)
	return true
}

// A retirement row is a fence. Only an active subscription or a fresh
// validated receipt can make the scanner follow an unlisted native pull.
func (j *Journal) nativeDetailInterest(n int) bool {
	if v := j.ReviewSessions[n]; v.Request != "" {
		return true
	}
	for _, r := range j.Receipts {
		if r.PR == n && j.nativeRequest(r) != nil {
			return true
		}
	}
	return false
}

func (s service) pullFact(ctx context.Context, n int, snap Snapshot) (remotePR, error) {
	var row remotePR
	if err := s.api(ctx, s.github, fmt.Sprintf("%s/%d", s.pulls(), n), nil, &row); err != nil {
		return row, err
	}
	p, err := s.convert(row)
	if err != nil || p.Number != n || p.Open && row.bodyMissing || row.ChangedFiles == nil {
		return row, unavailable
	}
	snap.Pulls[n] = p
	snap.details[n] = true
	return row, nil
}

func (e *engine) recordScheduledPulls(ctx context.Context, s Snapshot, at time.Time) {
	pass, ok := ctx.Value(passKey{}).(*githubPass)
	if !ok {
		return
	}
	for n := range s.blocked {
		pass.hold(e.Policy.Repo, n, 0)
	}
	for n := range s.wakeReady {
		p := s.Pulls[n]
		if s.blocked[n] != nil {
			continue
		}
		// Waiting placeholders and source revalidation never prove delivery.
		if p.Open && p.Assigned && e.Policy.senderFor(p.Author) != "" {
			if e.nativePR(n) {
				v := e.ReviewSessions[n]
				if v.Request != "" && (v.Head != p.Head || v.Status.Session == "" || v.Status.State == "running" || v.Status.State == "interrupted" || v.Status.State == "launch-failed") ||
					v.Request == "" && e.nativeDetailInterest(n) {
					continue
				}
			} else if (e.session == nil || e.session.PR != n && e.AuthorPR != n) && (e.Jobs[n] == nil || e.Jobs[n].Phase != "complete" && e.Jobs[n].Phase != "retired") {
				continue
			}
		}
		pass.complete(githubObject{repo: e.Policy.Repo, pr: n}, at)
	}
}

// Legacy conversation-only senders do not grant native repository access.
func primaryNativeReviewSender(p Policy, actor string) bool {
	if actor == "" || actor == p.Bot {
		return false
	}
	if actor == p.Chief || actor == p.Sender {
		return true
	}
	for _, enrolled := range p.AdditionalAuthors {
		if actor == enrolled.Bot {
			return true
		}
	}
	return false
}

func nativeReviewSenderAllowed(primary, repo Policy, cfg mentionConfig, m *Mention) bool {
	return primaryNativeReviewSender(primary, m.Actor) ||
		!repo.secondary && m.Operator != "" && cfg.allowed(primary, m.Actor)
}

func (j *Journal) freshReviewRequest(r Receipt) bool {
	cutoff := j.ReviewSessions[r.PR].RetiredAt
	if !cutoff.IsZero() {
		prefix := j.Policy.Workspace + "/" + j.Policy.Channel + "/"
		ts, ok := strings.CutPrefix(r.ID, prefix)
		if !ok || !slackTime(ts).After(cutoff) {
			return false
		}
	}
	return j.Jobs[r.PR].freshRequest(r)
}

func (j *Job) pendingPublication() bool {
	return j != nil && (j.Phase == "publishing" || j.Phase == "verified" || j.Phase == "superseded")
}
