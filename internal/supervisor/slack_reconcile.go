package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func slackSource(p Policy, input message) reconpolicy.SlackSource {
	return reconpolicy.SlackSource{
		Key:   reconpolicy.SlackKey{Workspace: p.Workspace, Channel: p.Channel, RootTS: rootOf(input), MessageTS: input.Ts},
		Actor: input.User, EditTS: input.EditTS,
		Digest: reconpolicy.Digest(reconciliationDigest("slack-message", input.User, input.Subtype, input.Text)),
	}
}

func (s service) slackMembership(ctx context.Context) (reconpolicy.FactState, error) {
	if err := s.slackIdentity(ctx); err != nil {
		return reconpolicy.Unknown, err
	}
	query := url.Values{"channel": {s.Channel}}
	var row struct {
		OK      bool
		Channel struct {
			ID       string
			IsMember *bool `json:"is_member"`
		}
	}
	if err := s.api(ctx, s.bot, slack+"conversations.info?"+query.Encode(), nil, &row); err != nil {
		return reconpolicy.Unknown, err
	}
	if !row.OK || row.Channel.ID != s.Channel || row.Channel.IsMember == nil {
		return reconpolicy.Unknown, unavailable
	}
	if !*row.Channel.IsMember {
		return reconpolicy.Rejected, nil
	}
	return reconpolicy.Verified, nil
}

// reviewSlackRead verifies the exact source for both admission and GitHub-only
// wakes. Provider failures preserve an unknown state.
func (s service) reviewSlackRead(ctx context.Context, event assignment.EventRef) (reconpolicy.SlackRead, error) {
	return s.reviewSlackMessage(ctx, event, nil)
}

func (s service) reviewSlackMessage(ctx context.Context, event assignment.EventRef, exact *message) (reconpolicy.SlackRead, error) {
	var read reconpolicy.SlackRead
	k := event.Recipient.Source.Slack
	if !k.Valid() || k.Workspace != s.Workspace || k.Channel != s.Channel || event.Recipient.Member.Member != s.Handle {
		return read, changed
	}
	membership, err := s.slackMembership(ctx)
	if err != nil {
		return read, err
	}
	read.Principal = reconpolicy.SlackPrincipal{Workspace: s.Workspace, Bot: s.Bot}
	read.Membership = membership
	var source reconpolicy.SlackSource
	var found, addressedSource, rootSeen bool
	if err = s.readMessages(ctx, newSnapshot(), k.RootTS, &messageScan{oldest: "0", observe: func(input message) {
		rootSeen = rootSeen || input.Ts == k.RootTS
		if input.Ts == k.MessageTS {
			found, addressedSource = true, addressed(input, s.Bot)
			source = slackSource(s.Policy, input)
			if exact != nil {
				*exact = input
			}
		}
	}}); err != nil {
		return read, err
	}
	if !rootSeen {
		return read, unavailable
	}
	read.Source = source
	if !found || slackReviewEvent(event.Recipient.Member, source) != event {
		read.Message = reconpolicy.Rejected
		return read, nil
	}
	read.Message, read.Addressed = reconpolicy.Verified, reconpolicy.Rejected
	if addressedSource {
		read.Addressed = reconpolicy.Verified
	}
	return read, nil
}

func (e *engine) slackFanout(s service, input message) (reconstore.Fanout, reconstore.Recipient, error) {
	r := e.reconciliation
	event := slackReviewEvent(r.member(s.Handle), slackSource(s.Policy, input))
	if !event.Valid() {
		return reconstore.Fanout{}, reconstore.Recipient{}, changed
	}
	delivery := reconstore.DeliveryKey{Source: event.Recipient.Source, Revision: event.Revision}
	item := reconstore.Delivery{Delivery: delivery, Proof: event.Revision}
	current := reconstore.Recipient{Delivery: delivery, Member: event.Recipient.Member, State: assignment.EventPending, Reason: "pending-slack-classification"}
	recipients := []reconstore.Recipient{current}
	item.Recipients = append(item.Recipients, current.Member)
	if e.feed != nil {
		for _, p := range e.feed.audience {
			if p.Handle != s.Handle && p.Workspace == s.Workspace && p.Channel == s.Channel && addressed(input, p.Bot) {
				member := r.member(p.Handle)
				item.Recipients = append(item.Recipients, member)
				recipients = append(recipients, reconstore.Recipient{Delivery: delivery, Member: member, State: current.State, Reason: current.Reason})
			}
		}
	}
	slices.SortFunc(item.Recipients, func(a, b assignment.MemberKey) int { return strings.Compare(a.Member, b.Member) })
	return reconstore.Fanout{Delivery: item, Recipients: recipients}, current, nil
}

func (r *reconciliationOwner) slackDisposition(ctx context.Context, recipient reconstore.Recipient, state assignment.EventState, reason string) error {
	k := recipient.Key()
	data, versions, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{k}})
	if err != nil {
		return err
	}
	row := data.Records[k]
	current, ok := row.Value.(reconstore.Recipient)
	if !ok {
		return reconstore.ErrConflict
	}
	if current.State == assignment.EventDelivered || current.State == assignment.EventRejected || current.State == state && current.Reason == reason {
		return nil
	}
	recipient.State, recipient.Reason = state, reason
	recipient.Proof = reconciliationDigest("slack-disposition", fmt.Sprintf("%x", k.ID), string(state), reason)
	id := reconciliationDigest("slack-disposition-change", fmt.Sprintf("%x", recipient.Proof), fmt.Sprint(row.Version))
	return r.write(ctx, id, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Records: []reconstore.Row{{Value: recipient, Version: row.Version + 1}}})
}

func (e *engine) reconcileSlackMessage(ctx context.Context, s service, m *Mention, input message) error {
	r := e.reconciliation
	recipient, err := e.captureSlack(ctx, s, input)
	if errors.Is(err, errSlackAudience) {
		return e.ignoreSlack(m, "slack-audience-not-captured")
	}
	if err != nil {
		return err
	}
	data, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{recipient.Key()}})
	if err != nil {
		return err
	}
	prior, ok := data.Records[recipient.Key()].Value.(reconstore.Recipient)
	if !ok {
		return reconstore.ErrConflict
	}
	if prior.State == assignment.EventQueued || prior.State == assignment.EventDelivered {
		m.Phase, m.Verdict, m.Routing = "complete", "REVIEW", prior.Reason
		return e.save()
	}
	if prior.State == assignment.EventRejected {
		return e.ignoreSlack(m, prior.Reason)
	}
	finish := func(state assignment.EventState, reason string) error {
		if err := r.slackDisposition(ctx, recipient, state, reason); err != nil {
			return err
		}
		m.Routing = reason
		switch state {
		case assignment.EventRejected:
			m.Phase = "retired"
		case assignment.EventQueued:
			m.Phase, m.Verdict = "complete", "REVIEW"
		case assignment.EventPending:
			if reason == "slack-only" || reason == nativeThreadRoute {
				m.Phase = "typed"
			}
		}
		return e.save()
	}
	if cfg, ok := ctx.Value(slackEnrollmentContext{}).(mentionConfig); !ok {
		return finish(assignment.EventPending, "member-policy-missing")
	} else if !cfg.allowed(s.Policy, input.User) {
		return finish(assignment.EventRejected, "sender-ineligible")
	}
	event := slackReviewEvent(recipient.Member, slackSource(s.Policy, input))
	slackRead, err := s.reviewSlackRead(ctx, event)
	if err != nil {
		return errors.Join(finish(assignment.EventPending, "slack-evidence-unverified"), err)
	}
	if slackRead.Message == reconpolicy.Rejected || slackRead.Membership == reconpolicy.Rejected || slackRead.Addressed == reconpolicy.Rejected {
		return finish(assignment.EventRejected, "slack-evidence-changed")
	}
	route, receipt, parsed := e.slackReviewRoute(s, input, m.Thread)
	if e.feed != nil {
		pin, err := readSlackWorkPin(e.feed.dir, s.Policy)
		if err != nil {
			return errors.Join(finish(assignment.EventPending, "work-pin-unverified"), err)
		}
		if pin.matches(input.User, input.Ts) {
			target, reason := slackAssociation(s.Policy, input)
			if parsed {
				target = slackWorkTarget{route.Repo, "pull", receipt.PR}
			}
			m.setSlackTarget(pin.target)
			conflict := !parsed && reason == "review-association-ambiguous" || target.number != 0 && !pin.agreesWith(target)
			if !pin.implementationReviewer() {
				// Issue roles are admitted by their own verifier before this route.
				if conflict {
					return finish(assignment.EventRejected, "work-pin-target-mismatch")
				}
				return finish(assignment.EventPending, "work-pin-role-unverified")
			}
			if conflict || receipt.Head != "" && receipt.Head != pin.head {
				return finish(assignment.EventRejected, "review-pin-target-mismatch")
			}
			if pin.scope != reconpolicy.Team {
				return finish(assignment.EventPending, "review-pin-execution-profile-unavailable")
			}
			if !parsed {
				return finish(assignment.EventPending, "review-pin-source-unverified")
			}
		}
	}
	var continuation assignment.Generation
	if !parsed && !s.PlansOnly {
		target, reason := slackAssociation(s.Policy, input)
		if target.number == 0 && (reason == "" || reason == "review-association-missing") {
			var disposition string
			route, receipt, continuation, disposition, err = e.retainedReviewThread(ctx, s, input)
			if err != nil {
				return err
			}
			if disposition != "" {
				return finish(assignment.EventRejected, disposition)
			}
			parsed = receipt.PR != 0
		}
	}
	if !parsed || s.PlansOnly {
		target, reason := slackAssociation(s.Policy, input)
		m.setSlackTarget(target)
		if reason != "" {
			return finish(assignment.EventRejected, reason)
		}
		if target.number > 0 {
			return finish(assignment.EventPending, "work-association-unverified")
		}
		if e.feed != nil {
			state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{recipient.Member}})
			if err != nil {
				return err
			}
			if threadBoundToIssue(state, recipientThread(recipient)) {
				return finish(assignment.EventRejected, "bound-thread-trigger-ineligible")
			}
		}
		if e.native.accepts(s.Policy, input.User, input.Ts) {
			return finish(assignment.EventPending, nativeThreadRoute)
		}
		return finish(assignment.EventPending, "slack-only")
	}
	m.setSlackTarget(slackWorkTarget{route.Repo, "pull", receipt.PR})
	if !primaryNativeReviewSender(s.Policy, input.User) && (route.secondary || e.native.operatorPing(s.Policy, input) != receipt.PR) {
		return finish(assignment.EventRejected, "sender-ineligible")
	}
	if r.reviewProof == nil {
		return finish(assignment.EventPending, "review-source-unverified")
	}
	pin, err := r.verifyRepository(ctx, route)
	if err != nil {
		return errors.Join(finish(assignment.EventPending, "review-repository-unverified"), err)
	}
	k := assignment.AssignmentKey{Member: recipient.Member, Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Repo: pin.key, Kind: assignment.PR, Number: uint64(receipt.PR)}}
	scope := observation.ScanScope{Provider: observation.GitHub, Member: k.Member, Reader: pin.reader, Repo: pin.key, Subject: k.Target, Endpoint: "detail"}
	if err = r.drainRetirements(ctx, k.Member); err != nil {
		return err
	}
	token, err := r.writer.AllocateRead(ctx, reconciliationScope(scope))
	if err != nil {
		return err
	}
	snap := newSnapshot()
	if _, err = route.pullFact(ctx, receipt.PR, snap); err != nil {
		return errors.Join(finish(assignment.EventPending, "review-detail-unverified"), err)
	}
	p := snap.Pulls[receipt.PR]
	if !p.Open || !p.Assigned || route.senderFor(p.Author) == "" {
		status := assignment.Removed
		if !p.Open {
			status = assignment.Closed
		}
		fact := assignment.Observation{Scope: k.Fence(), Key: assignment.ObservationKey{Stream: scope.Stream(), Sequence: token.Sequence},
			OrderDomain: scope.Stream(), Order: token.Sequence, Status: status,
			Proof: reconciliationDigest("slack-review-detail", scope.Stream(), p.Head, p.Base, p.Author, strconv.FormatBool(p.Open), strconv.FormatBool(p.Assigned))}
		if err = r.applyRetirement(ctx, fact); err != nil {
			return err
		}
		return finish(assignment.EventRejected, "review-membership-ended")
	}
	if p.Empty || receipt.Head != "" && receipt.Head != p.Head {
		return finish(assignment.EventRejected, "review-revision-mismatch")
	}
	proof, err := r.reviewProof(ctx, route, event, p)
	if err != nil {
		return errors.Join(finish(assignment.EventPending, "review-source-unverified"), err)
	}
	proof.facts.Slack = slackRead
	_, decision := proof.validateReview(k, p, assignment.GrantRevision{})
	if decision.Outcome != reconpolicy.Allowed {
		state := assignment.EventPending
		if decision.Outcome == reconpolicy.Denied {
			state = assignment.EventRejected
		}
		return finish(state, string(decision.Reason))
	}
	if slackReviewEvent(k.Member, proof.request.Source) != event {
		return finish(assignment.EventRejected, "slack-evidence-changed")
	}
	if err = r.resolveReviewClock(ctx, route, k.Fence()); err != nil {
		return errors.Join(finish(assignment.EventPending, "review-clock-unverified"), err)
	}
	if err = r.acceptReview(ctx, k, p, proof, token, reviewContinuation{route, continuation}); err != nil {
		if errors.Is(err, errReviewBeforeRetirementCutoff) {
			return finish(assignment.EventRejected, "before-retirement-cutoff")
		}
		if errors.Is(err, errReviewTriggerInvalid) {
			return finish(assignment.EventRejected, "review-trigger-ineligible")
		}
		if errors.Is(err, errFollowupAlreadyDelivered) {
			return finish(assignment.EventRejected, "review-source-already-delivered")
		}
		return errors.Join(finish(assignment.EventPending, "review-retirement-or-grant-held"), err)
	}
	return finish(assignment.EventQueued, "review-queued")
}

// Only the selected writer can admit typed Slack work. The intake pass keeps
// the private compatibility references separate from the durable recipients.
func (e *engine) reconciledSlackIntake(ctx context.Context, s service, dir string) error {
	if e.reconciliation == nil {
		return invalid
	}
	routes, err := reviewPolicies(dir, s.Policy)
	if err != nil {
		return err
	}
	native, err := reviewConfig(dir, s.Policy)
	if err != nil {
		return err
	}
	e.routes, e.native = routes, native
	return e.mentions(ctx, s, dir)
}

func (e *engine) slackReviewRoute(s service, input message, thread string) (service, Receipt, bool) {
	primary := s.Policy
	for _, peer := range primary.AdditionalAuthors {
		if peer.Bot == input.User {
			primary.Sender = peer.Bot
			break
		}
	}
	now := e.now()
	if receipt, ok := primary.request(input.User, input.Ts, thread, input.Text, now); ok {
		return s, receipt, true
	}
	if p, receipt, ok := e.secondaryReview(input, thread, now); ok {
		return followupReviewRoute(s, p), receipt, true
	}
	n := e.native.operatorPing(s.Policy, input)
	return s, Receipt{PR: n}, n > 0
}
