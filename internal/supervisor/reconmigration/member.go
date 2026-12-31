package reconmigration

import (
	"maps"
	"slices"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

func (c *conversion) member(m *memberFiles) {
	c.report.Counts.Members++
	c.readSingleton(m, "policy", &m.policy)
	journalPresent := c.readSingleton(m, "journal", &m.journal)
	mentionsPresent := c.readSingleton(m, "mention-policy", &m.mentions)
	nativePresent := c.readSingleton(m, "native-policy", &m.native)
	c.readSingleton(m, "repository-policy", &m.repositories)
	if m.policy.Handle != m.member.Member || m.policy.Repo == "" || m.policy.Workspace == "" ||
		m.policy.Channel == "" || m.policy.Bot == "" || m.policy.Reviewer == "" || m.policy.Since.IsZero() {
		c.diagnostic(m.member, "invalid-member-policy")
		m.blocked = true
	}
	if journalPresent && (m.journal.Policy != m.policy || m.journal.Jobs == nil ||
		m.journal.Writes == nil || m.journal.Receipts == nil) {
		c.diagnostic(m.member, "invalid-journal-policy-or-shape")
		m.blocked = true
	}
	if nativePresent && (m.native.Member != m.member.Member || m.native.Repo != m.policy.Repo) {
		c.diagnostic(m.member, "invalid-native-enrollment")
		m.blocked = true
	}
	m.policyReady = journalPresent && mentionsPresent && nativePresent && m.policy.GuestAPI && m.policy.Role == "engineer"
	if files := m.files["policy"]; len(files) == 1 {
		m.policyDigest = files[0].Digest
	}
	for _, file := range m.files["control"] {
		var flag bool
		if !decode(file, &flag) || !flag {
			c.diagnostic(file.Source, "unverified-control")
		}
		// The v1 controls use existence, even when their contents are damaged.
		m.paused = true
	}
	c.sessions(m)
	for kind, files := range m.files {
		switch kind {
		case "retry", "handoff", "dispatch", "plan-turn", "result":
			for _, file := range files {
				if !jsonValid(file) {
					c.diagnostic(file.Source, "invalid-companion-checkpoint")
					m.holdMember = true
				}
			}
			switch kind {
			case "retry":
				c.report.Counts.RetryScopes += len(files)
			case "plan-turn":
				for _, file := range files {
					var turn struct{ Verdict string }
					if decode(file, &turn) && isApproval(turn.Verdict) {
						c.report.Counts.Approvals++
					}
				}
			}
		}
	}
	c.report.Counts.Mentions += len(m.journal.Mentions)
	c.report.Counts.Sessions += len(m.journal.ThreadSessions)
	c.report.Counts.Plans += len(m.journal.Plans)
	c.report.Counts.Issues += len(m.journal.Issues)
	c.report.Counts.RetryScopes += len(m.journal.Providers)
	c.report.Counts.ScanHints += len(m.journal.ReplyCursors) + 2
	if journalPresent {
		c.diagnostic(m.member, "legacy-coverage-rescan-required")
	}
	c.reviews(m, m.policy.Repo, &m.journal.legacyReviews)
	for _, alias := range slices.Sorted(maps.Keys(m.journal.Repositories)) {
		c.reviews(m, alias, m.journal.Repositories[alias])
	}
	for thread, status := range m.journal.ThreadSessions {
		if sessionUncertain(status) {
			c.diagnostic([]any{m.member, thread}, "uncertain-execution")
			m.holdMember = true
		}
	}
	for id, plan := range m.journal.Plans {
		if plan == nil || plan.Execution != id || plan.Issue <= 0 {
			c.diagnostic([]any{m.member, id}, "invalid-plan-record")
			m.holdMember = true
			continue
		}
		if isApproval(plan.Verdict) {
			c.report.Counts.Approvals++
		}
		if uncertainJob(&plan.legacyJob) {
			m.holdMember = true
			c.diagnostic([]any{m.member, id}, "unresolved-plan-or-publication")
		}
	}
	for n, issue := range m.journal.Issues {
		if issue == nil || n <= 0 || issue.Issue != n || issue.ID == "" || issue.Authorization <= 0 {
			c.diagnostic([]any{m.member, n}, "invalid-managed-issue")
			m.holdMember = true
			continue
		}
		if issue.Phase == "waiting-for-human" {
			issue.Phase, issue.Reason = "review", ""
		}
		c.audit(m.member, "legacy-managed-"+managedState(issue.Phase), issue.ID, digest(issue))
		if issue.Phase != "complete" && issue.Phase != "closed" {
			c.diagnostic([]any{m.member, n}, "managed-issue-reconciliation-required")
			m.holdMember = true
		}
	}
	for n, job := range m.journal.Implementations {
		if job == nil || n <= 0 || uncertainJob(job) {
			c.diagnostic([]any{m.member, n}, "implementation-reconciliation-required")
			m.holdMember = true
		}
	}
}

func managedState(phase string) string {
	switch phase {
	case "review", "complete", "closed":
		return phase
	default:
		return "pending"
	}
}

func jsonValid(file sourceFile) bool {
	var value any
	return decode(file, &value)
}

func (c *conversion) readSingleton(m *memberFiles, kind string, target any) bool {
	files := m.files[kind]
	if len(files) == 0 {
		return false
	}
	if len(files) == 1 && decode(files[0], target) {
		return true
	}
	c.diagnostic([]any{m.member, kind}, "invalid-or-duplicate-source")
	m.blocked = true
	return false
}

func (c *conversion) reviews(m *memberFiles, alias string, state *legacyReviews) {
	if state == nil {
		c.diagnostic([]any{m.member, alias}, "invalid-repository-journal")
		m.holdMember = true
		return
	}
	repo := c.pins[strings.ToLower(alias)]
	if repo.Valid() {
		c.report.Counts.Repositories++
	} else if len(state.Jobs) > 0 || len(state.Receipts) > 0 || len(state.Writes) > 0 || len(state.ReviewSessions) > 0 {
		c.diagnostic([]any{m.member, alias}, "repository-pin-missing")
		m.holdMember = true
	}
	c.report.Counts.Receipts += len(state.Receipts)
	c.report.Counts.Jobs += len(state.Jobs)
	c.report.Counts.WriteMarkers += len(state.Writes)
	c.report.Counts.Sessions += len(state.ReviewSessions)
	for id, receipt := range state.Receipts {
		s := assignment.SlackKey{Workspace: m.policy.Workspace, Channel: m.policy.Channel, RootTS: receipt.Thread,
			MessageTS: strings.TrimPrefix(id, m.policy.Workspace+"/"+m.policy.Channel+"/")}
		if receipt.ID != id || !s.Valid() || receipt.PR <= 0 {
			c.diagnostic([]any{m.member, alias, id}, "invalid-review-receipt")
			m.holdMember = true
		}
		c.audit(m.member, "legacy-receipt", []any{alias, id}, digest(receipt))
	}
	for id, marker := range state.Writes {
		c.audit(m.member, "legacy-publication-marker", []any{alias, id}, digest(marker))
		if marker != "sent" && marker != "opened" {
			c.report.Counts.UncertainWrites++
			c.diagnostic([]any{m.member, alias, id}, "publication-reconciliation-required")
			m.holdMember = true
		}
	}
	for _, n := range slices.Sorted(maps.Keys(state.Jobs)) {
		job := state.Jobs[n]
		if job == nil || n <= 0 || job.Number != n || job.Attempts < 0 || job.Generation < 0 {
			c.diagnostic([]any{m.member, alias, n}, "invalid-review-job")
			m.holdMember = true
			continue
		}
		c.report.Counts.Attempts += job.Attempts
		if isApproval(job.Verdict) {
			c.report.Counts.Approvals++
		}
		key := reviewKey(m.member, repo, n)
		c.audit(m.member, "legacy-review-job", []any{alias, n}, digest(job))
		if retiredJob(job) {
			c.retire(key, digest(job))
		}
		if uncertainJob(job) {
			c.diagnostic(key, "unresolved-review-job-or-publication")
			c.protect(key, digest(job))
		}
	}
	for _, n := range slices.Sorted(maps.Keys(state.ReviewSessions)) {
		review := state.ReviewSessions[n]
		key := reviewKey(m.member, repo, n)
		fileStatus := m.sessions[review.Status.Assignment]
		c.audit(m.member, "legacy-native-review", []any{alias, n}, digest(review))
		if !review.RetiredAt.IsZero() || !review.Status.RevokedAt.IsZero() || !fileStatus.RevokedAt.IsZero() {
			c.retire(key, digest([]any{review, fileStatus}))
		}
		if sessionUncertain(review.Status) || sessionUncertain(fileStatus) {
			c.protect(key, digest([]any{review, fileStatus}))
		}
	}
}

func reviewKey(member assignment.MemberKey, repo assignment.RepoKey, n int) assignment.AssignmentKey {
	if n <= 0 {
		return assignment.AssignmentKey{}
	}
	return assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Repo: repo, Kind: assignment.PR, Number: uint64(n)}}
}

func (c *conversion) retire(key assignment.AssignmentKey, proof assignment.Digest) {
	if !key.Valid() {
		return
	}
	c.scopedDiagnostic(key, "retirement-cutoff-unverified")
	fence := key.Fence()
	if _, exists := c.state.Fences[fence]; exists {
		return
	}
	// The persisted retirement establishes the inhibitor. A legacy host clock
	// cannot establish the Slack freshness boundary.
	c.sequence++
	obs := assignment.Observation{Scope: fence, Key: assignment.ObservationKey{Stream: assignment.LegacyRetirementDomain, Sequence: c.sequence},
		OrderDomain: assignment.LegacyRetirementDomain, Order: c.sequence, Status: assignment.Removed, Proof: proof}
	c.state.Fences[fence] = assignment.Fence{Key: fence, Version: 1, Epoch: 1,
		Observations: map[assignment.ObservationKey]assignment.Observation{obs.Key: obs},
		Barriers:     map[assignment.ObservationKey]assignment.Barrier{obs.Key: {Epoch: 1}}}
}

func (c *conversion) protect(key assignment.AssignmentKey, proof assignment.Digest) {
	if !key.Valid() {
		return
	}
	row := c.state.Assignments[key]
	row.Key, row.Version = key, 1
	if row.Protections == nil {
		row.Protections = map[assignment.Digest]assignment.Protection{}
	}
	row.Protections[proof] = assignment.Protection{Kind: assignment.UncertainExecution, Proof: proof}
	c.state.Assignments[key] = row
}

func sessionUncertain(status legacySession) bool {
	return status.State == "running" || status.State == "interrupted" && !status.UnparsedExit ||
		status.State == "blocked" && status.Session != ""
}

func retiredJob(job *legacyJob) bool {
	return job != nil && (job.Revoked || job.Phase == "retired" || !job.RetiredAt.IsZero())
}

func uncertainJob(job *legacyJob) bool {
	switch job.Phase {
	case "complete", "done", "closed":
		return false
	case "starting", "running", "publishing", "verified", "superseded", "review", "interrupted":
		return true
	default:
		return job.Attempts > 0 || job.Bead != "" || job.PublicationDigest != "" || job.ExpectedVerdict != "" ||
			job.Verdict != "" || job.ReviewInterrupted
	}
}

func isApproval(verdict string) bool { return verdict == "APPROVE" || verdict == "APPROVED" }
