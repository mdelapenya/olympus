package supervisor

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func (rt *selectedRuntime) readNativeTeamPlan(ctx context.Context, s service, k assignment.AssignmentKey, base string, source message) (selectedPlanRead, error) {
	var plan selectedPlanRead
	now := time.Now()
	issueURL := s.issueURL(int(k.Target.Number))
	prefix := issueURL + "#issuecomment-"
	pattern := regexp.MustCompile(regexp.QuoteMeta(prefix) + `[1-9][0-9]*(?:[>|[:space:]]|$)`)
	link := ""
	for _, match := range pattern.FindAllString(source.Text, -1) {
		url := strings.TrimRight(match, " >|\r\n\t")
		if link != "" && link != url {
			return plan, errPlanRoleProof
		}
		link = url
	}
	if link == "" {
		return plan, errPlanRoleProof
	}
	rows, err := pages[feedback](ctx, s, s.issueURLPath(k.Target.Number)+"/comments")
	if err != nil {
		return plan, err
	}
	var proposal feedback
	seen := map[int64]bool{}
	for _, c := range rows {
		if c.ID <= 0 || seen[c.ID] || c.URL != prefix+strconv.FormatInt(c.ID, 10) {
			return plan, errPlanRoleProof
		}
		seen[c.ID] = true
		if c.URL == link {
			proposal = c
		}
	}
	authorHandle := planOwnerHandle(rt, s.Repo, proposal.User.Login)
	author := rt.config.Members[authorHandle].Readers[s.Repo].Actor
	reviewer := rt.config.Members[s.Handle].Readers[s.Repo].Actor
	if proposal.ID == 0 || proposal.Body == "" || proposal.Created.IsZero() || proposal.Updated.Before(proposal.Created) ||
		authorHandle == "" || author.Login != proposal.User.Login || author.ID != 0 && author.ID != proposal.User.ID ||
		reviewer.Login != s.Reviewer || s.senderFor(author.Login) != source.User {
		return plan, errPlanRoleProof
	}

	digest := reconciliationDigest("native-plan-proposal", issueURL, link, base, author.Login, proposal.Body)
	plan = selectedPlanRead{ProposalRead: reconpolicy.ProposalRead{
		State: reconpolicy.Verified, TurnChain: reconpolicy.Verified, Issue: executionSubject(k.Target),
		Base: base, Digest: reconpolicy.Digest(digest), Author: author, Reviewer: reviewer,
	}, ReadAt: now, Complete: true}
	// The existing plan headers identify the disposition and exact predecessor.
	// An unrelated comment or a word in the body conveys no approval.
	var latest feedback
	for _, c := range rows {
		if c.User.Login != reviewer.Login || reviewer.ID != 0 && reviewer.ID != c.User.ID {
			continue
		}
		header, _, _ := strings.Cut(c.Body, "\n")
		if header != planStatus("APPROVE")+link && header != planStatus("REQUEST_CHANGES")+link {
			continue
		}
		if c.ID <= proposal.ID || c.Created.IsZero() || c.Updated.Before(c.Created) {
			return selectedPlanRead{}, errPlanRoleProof
		}
		if !c.Created.After(proposal.Updated) {
			continue
		}
		if c.ID > latest.ID && c.Created.Before(latest.Created) {
			return selectedPlanRead{}, errPlanRoleProof
		}
		if c.ID > latest.ID {
			latest = c
		}
	}
	header, _, _ := strings.Cut(latest.Body, "\n")
	if latest.ID > 0 && latest.Updated.Equal(latest.Created) && header == planStatus("APPROVE")+link {
		plan.Approval = reconpolicy.Verified
		plan.ObjectID, plan.Sequence = uint64(latest.ID), uint64(latest.ID)
		plan.Evidence = reconciliationDigest("native-plan-decision", latest.URL, reviewer.Login,
			latest.Created.UTC().Format(time.RFC3339Nano), fmt.Sprintf("%x", digest), latest.Body)
		plan.Source = reconpolicy.ForgeSource{Kind: reconpolicy.IssueComment, Subject: plan.Issue,
			ObjectID: plan.ObjectID, Digest: reconpolicy.Digest(plan.Evidence)}
	}
	return plan, nil
}

func (rt *selectedRuntime) readNativeTeamChild(ctx context.Context, parent assignment.Assignment, plan selectedPlanRead) (selectedChildProof, error) {
	handle := planOwnerHandle(rt, rt.repositoryName(parent.Key.Target.Repo), plan.Author.Login)
	f := rt.members[handle]
	if f == nil || handle == parent.Key.Member.Member || plan.Source.Kind != reconpolicy.IssueComment {
		return selectedChildProof{}, badHandoff
	}
	member := rt.owner.member(handle)
	p, _, err := rt.currentSlackRole(f, member)
	if err != nil {
		return selectedChildProof{}, err
	}
	g, err := selectedSessionConfig(f.dir, p)
	if err != nil || g == nil || g.Scope != "team" || g.Role != "author" || g.Phase != "implementation" ||
		uint64(g.Issue) != parent.Key.Target.Number || g.Head != plan.Base {
		return selectedChildProof{}, badHandoff
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return selectedChildProof{}, err
	}
	k := assignment.AssignmentKey{Member: member, Role: assignment.Author, Phase: assignment.Implementation, Target: parent.Key.Target}
	linked := state.Assignments[k]
	if g.PlanReviewer != "" || linked.Parent != (assignment.PlanParent{Assignment: parent.Key, Generation: parent.Generation}) {
		selectedParent, err := rt.implementationPlanParent(k, *g, plan.Base)
		if err != nil || selectedParent != parent.Key {
			return selectedChildProof{}, errors.Join(errPlanRoleProof, err)
		}
	}
	read, err := rt.owner.writer.AllocateRead(ctx, linkedChildReadScope(k))
	if err != nil {
		return selectedChildProof{}, err
	}
	var selected selectedChildProof
	var found bool
	for _, row := range state.Records {
		rec, ok := row.Value.(reconstore.Recipient)
		if !ok || rec.Member != member || rec.State == assignment.EventRejected {
			continue
		}
		source := rec.Delivery.Source.Slack
		if !source.Valid() || g.Request != "" && source.MessageTS != g.Request ||
			g.Request == "" && !slackTime(source.MessageTS).After(slackTime(g.Since)) {
			continue
		}
		ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: member, Source: rec.Delivery.Source}, Revision: rec.Delivery.Revision}
		proof, current, binding, err := rt.readRoleProof(ctx, f, k, ref)
		if err != nil {
			continue
		}
		if current.PlanReviewer != g.PlanReviewer {
			return selectedChildProof{}, changed
		}
		if found {
			return selectedChildProof{}, changed
		}
		bindLinkedPlan(&proof, plan)
		selected, found = selectedChildProof{Proof: proof, Binding: binding, Read: read}, true
	}
	if !found {
		return selectedChildProof{}, errRoleEventProof
	}
	return selected, nil
}

func bindLinkedPlan(proof *selectedExecutionProof, plan selectedPlanRead) {
	proof.request.Trigger = reconpolicy.LinkedPlan
	proof.request.Proposal = plan.Digest
	proof.request.ReviewerPin = plan.Reviewer
	proof.request.Event = plan.Source
	proof.facts.Proposal = plan.ProposalRead
	proof.facts.ForgeEvent = reconpolicy.ForgeEventRead{State: reconpolicy.Verified, Source: plan.Source}
}

func linkedPlanEvent(k assignment.AssignmentKey, comment uint64, approval assignment.Digest) assignment.EventRef {
	source := assignment.ForgeKey{Repo: k.Target.Repo, Kind: assignment.ForgeIssueComment, ID: comment}
	return assignment.EventRef{Recipient: assignment.RecipientKey{Member: k.Member, Source: assignment.SourceKey{Forge: source}},
		Revision: reconciliationDigest("linked-plan-event", fmt.Sprintf("%x", approval), fmt.Sprintf("%x", k.ID()))}
}

func (rt *selectedRuntime) readAdditionalTrigger(ctx context.Context, f *subscription, row assignment.Assignment, ref assignment.EventRef,
	admission *roleAdmissionRead) (selectedExecutionProof, SessionGrant, assignment.PRBinding, error) {
	if row.Parent == (assignment.PlanParent{}) {
		proof, grant, binding, err := rt.readIssueRoleProof(ctx, f, row.Key, row.Authority, admission)
		if err != nil {
			return proof, grant, binding, err
		}
		checkIntent := func() error {
			parent, err := rt.implementationPlanParent(row.Key, grant, proof.request.Base)
			if parent.Valid() || err != nil {
				return errors.Join(assignment.ErrHeld, err)
			}
			return nil
		}
		if err = checkIntent(); err != nil {
			return proof, grant, binding, err
		}
		if ref != row.Authority {
			proof.roleEvent, err = rt.verifyAdditionalFollowup(ctx, f, proof, row, ref)
		}
		checkAuthor := proof.checkLocal
		proof.checkLocal = func() error { return errors.Join(checkAuthor(), checkIntent()) }
		return proof, grant, binding, err
	}
	if !row.Subscription || row.Authority.Recipient.Source.Forge.Kind != assignment.ForgeIssueComment ||
		!row.SlackAuthority.Valid() || !row.SlackAuthority.Recipient.Source.Slack.Valid() {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, errRoleEventProof
	}
	parentKey := row.Parent.Assignment
	parentFeed := rt.members[parentKey.Member.Member]
	if parentFeed == nil {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, badHandoff
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, executionScope(parentKey))
	if err != nil {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, err
	}
	parent := state.Assignments[parentKey]
	link := parent.PlanLinks[row.Parent.Generation]
	if parent.Retired || !parent.Subscription || parent.Generation != row.Parent.Generation ||
		link.Child != row.Key || link.ChildGeneration != row.Generation || link.WaitingReason != "" || link.Event != row.Authority ||
		link.Invalidation != (assignment.Digest{}) || link.Proposal != row.Revision.Plan || link.Base != row.Revision.Base ||
		pendingFenceInhibition(state, parentKey.Fence()) {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, assignment.ErrHeld
	}
	parentProof, _, parentBinding, err := rt.readRoleProof(ctx, parentFeed, parentKey, parent.Authority)
	if err := roleReleaseBaseline(parent, parentProof, parentBinding, err); err != nil {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, err
	}
	plan := parentProof.plan
	approval := planApprovalDigest(parent, plan)
	if plan.Approval != reconpolicy.Verified || plan.Source.Kind != reconpolicy.IssueComment || approval != link.Approval ||
		linkedPlanEvent(row.Key, plan.ObjectID, approval) != row.Authority {
		return selectedExecutionProof{}, SessionGrant{}, assignment.PRBinding{}, changed
	}
	proof, grant, binding, err := rt.readIssueRoleProof(ctx, f, row.Key, row.SlackAuthority, admission)
	if err != nil {
		return proof, grant, binding, err
	}
	if grant.PlanReviewer != "" && grant.PlanReviewer != parentKey.Member.Member {
		return proof, grant, binding, changed
	}
	bindLinkedPlan(&proof, plan)
	proof.roleApproval, proof.roleEvent = row.Authority, ref
	if ref != row.Authority {
		proof.roleEvent, err = rt.verifyAdditionalFollowup(ctx, f, proof, row, ref)
		if err != nil {
			return proof, grant, binding, err
		}
	}
	checkAuthor := proof.checkLocal
	proof.checkLocal = func() error {
		return errors.Join(parentProof.checkLocal(), checkAuthor())
	}
	return proof, grant, binding, nil
}

// A complete decision read can withdraw a prior approval. An incomplete read
// can only hold start. The issue read token and linked versions fence changes
// separately from the provider comment's monotonic object identity.
func (rt *selectedRuntime) observeCurrentPlan(ctx context.Context, row assignment.Assignment, proof selectedExecutionProof, binding assignment.PRBinding, token reconstore.ReadToken) (assignment.PlanApproval, error) {
	plan := proof.plan
	if !plan.Complete {
		if err := roleReleaseBaseline(row, proof, binding, nil); err != nil {
			return assignment.PlanApproval{}, err
		}
		return rt.planApproval(ctx, row, plan), nil
	}
	auth, decision := reconpolicy.Validate(proof.member, proof.grant, proof.request, proof.facts)
	if decision.Outcome != reconpolicy.Allowed || row.Grant != assignment.GrantRevision(auth.GrantRevision()) ||
		row.Authority != slackReviewEvent(row.Key.Member, auth.Source()) || binding != row.Binding {
		return assignment.PlanApproval{}, assignment.ErrStale
	}
	current := assignment.Revision{Base: plan.Base, Plan: assignment.Digest(plan.Digest)}
	link := row.PlanLinks[row.Generation]
	parent := assignment.PlanParent{Assignment: row.Key, Generation: row.Generation}
	if row.Revision != current || link.Approval != (assignment.Digest{}) &&
		link.Invalidation == (assignment.Digest{}) &&
		(plan.Approval != reconpolicy.Verified || link.Approval != planApprovalDigest(row, plan)) {
		invalidation := assignment.PlanInvalidation{Parent: parent, Previous: row.Revision, Current: current,
			Approval: link.Approval, RevisionOrder: token.Sequence, Proof: reconciliationDigest("native-plan-change",
				fmt.Sprintf("%x", row.Key.ID()), fmt.Sprint(row.Generation), fmt.Sprintf("%x", link.Approval),
				fmt.Sprintf("%x", current.Plan), current.Base, fmt.Sprintf("%x", plan.Evidence))}
		if err := rt.owner.update(ctx, executionScope(row.Key), invalidation, token); err != nil {
			return assignment.PlanApproval{}, err
		}
		row.Revision = current
	}
	return rt.planApproval(ctx, row, plan), nil
}
