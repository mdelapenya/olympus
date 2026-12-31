package supervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func (r *reconciliationOwner) verifyRepository(ctx context.Context, s service) (reconciliationRepo, error) {
	pin, ok := r.repositories[s.Repo]
	if r.repositoryReader != nil {
		pin.reader = r.repositoryReader(s)
	}
	if !ok || !pin.key.Valid() || pin.reader == "" {
		return reconciliationRepo{}, badHandoff
	}
	var row struct {
		ID   uint64
		Name string `json:"full_name"`
	}
	if err := s.api(ctx, s.github, s.repoURL(), nil, &row); err != nil {
		return reconciliationRepo{}, err
	}
	if row.ID != pin.key.ID || row.Name != s.Repo {
		return reconciliationRepo{}, changed
	}
	return pin, s.githubIdentity(ctx)
}

func (r *reconciliationOwner) recipients(ctx context.Context, member assignment.MemberKey, repo assignment.RepoKey) ([]reconstore.Recipient, error) {
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return nil, err
	}
	var pending []reconstore.Recipient
	for _, row := range state.Records {
		v, ok := row.Value.(reconstore.Recipient)
		if ok && v.Delivery.Relay.Subject.Repo == repo && !terminalRelayRecipient(v) {
			pending = append(pending, v)
		}
	}
	return pending, nil
}

func (r *reconciliationOwner) scanPulls(ctx context.Context, s service) error {
	member := r.member(s.Handle)
	if err := r.drainRetirements(ctx, member); err != nil {
		return err
	}
	pin, err := r.verifyRepository(ctx, s)
	if err != nil {
		return err
	}
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
	if err != nil {
		return err
	}
	pending, err := r.recipients(ctx, member, pin.key)
	if err != nil {
		return err
	}
	var interests []observation.DetailInterest
	for k, row := range state.Assignments {
		if k.Target.Repo == pin.key && (k.Target.Kind == assignment.Issue || k.Role == assignment.Reviewer && k.Target.Kind == assignment.PR) {
			interests = append(interests, observation.DetailInterest{
				Scope: k.Fence(), ActiveBinding: row.Subscription && !row.Retired,
			})
		}
	}
	if !s.secondary {
		for thread, effect := range newestNativeThreads(state, member) {
			target := effect.Native.Interest
			if target.Repo == pin.key && effect.Native.Waiting && !nativeWaitWithdrawn(state, effect) && !threadBoundToIssue(state, thread) {
				interests = append(interests, observation.DetailInterest{
					Scope: assignment.FenceKey{Member: member, Role: assignment.Author, Target: target}, ActiveBinding: true,
				})
			}
		}
	}
	pendingBySubject := make(map[assignment.Subject][]reconstore.Recipient)
	for _, v := range pending {
		subject := v.Delivery.Relay.Subject
		pendingBySubject[subject] = append(pendingBySubject[subject], v)
		k := assignment.FenceKey{Member: member, Role: assignment.Reviewer, Target: subject}
		interests = append(interests, observation.DetailInterest{Scope: k, FreshRequest: true})
	}
	var problems error
	if !s.secondary && !s.PlansOnly {
		rows, err := pages[remotePR](ctx, s, s.pulls())
		if err != nil {
			problems = err
		}
		for _, row := range rows {
			p, err := s.convert(row)
			if err != nil {
				problems = errors.Join(problems, err)
				continue
			}
			target := assignment.Subject{Repo: pin.key, Kind: assignment.PR, Number: uint64(p.Number)}
			if (!p.Assigned || s.senderFor(p.Author) == "") && state.Fences[assignment.FenceKey{Member: member, Role: assignment.Reviewer, Target: target}].Epoch == 0 {
				interests = append(interests, observation.DetailInterest{
					Scope: assignment.FenceKey{Member: member, Role: assignment.Reviewer, Target: target}, InventoryMembership: true,
				})
			}
		}
	}
	targets := observation.DetailTargets(interests)
	slices.SortFunc(targets, func(a, b assignment.FenceKey) int {
		if order := cmp.Compare(a.Target.Kind, b.Target.Kind); order != 0 {
			return order
		}
		return cmp.Compare(a.Target.Number, b.Target.Number)
	})
	seen := map[assignment.Subject]bool{}
	for _, target := range targets {
		if seen[target.Target] {
			continue
		}
		seen[target.Target] = true
		problems = errors.Join(problems, r.reconcileScheduled(ctx, s, pin, target.Target, pendingBySubject[target.Target]))
	}
	return problems
}

func reconciliationWake(v reconstore.Recipient) observation.Wake {
	k := v.Delivery.Relay
	return observation.Wake{Epoch: k.Epoch, Observer: k.Observer, Installation: k.ObserverInstallation,
		Member: v.Member, Subject: k.Subject, Generation: k.Generation}
}

type detailReadRecovery struct {
	mu     sync.Mutex
	scopes map[reconstore.ScanScope]bool
}

var errSupersededDetail = errors.New("detail read superseded")
var errScheduledDetailRecovery = errors.New("scheduled detail retry in progress")

// A genuine overlapping optional read can supersede the first scheduled
// read. Reserve its allocation stream for one fresh scheduled read while
// keeping the original exact recipient capture and all store fences.
func (r *reconciliationOwner) reconcileScheduled(ctx context.Context, s service, pin reconciliationRepo, subject assignment.Subject, pending []reconstore.Recipient) error {
	capture, err := r.captureNativeDetail(ctx, s, subject)
	if err != nil {
		return err
	}
	err = r.reconcileCapturedDetail(ctx, s, pin, subject, pending, capture)
	if !errors.Is(err, errSupersededDetail) || r.detailRecovery == nil {
		return err
	}
	scope := reconciliationScope(detailScope(r.member(s.Handle), pin, subject))
	recovery := r.detailRecovery
	recovery.mu.Lock()
	if recovery.scopes[scope] {
		recovery.mu.Unlock()
		return err
	}
	recovery.scopes[scope] = true
	recovery.mu.Unlock()
	defer func() {
		recovery.mu.Lock()
		delete(recovery.scopes, scope)
		recovery.mu.Unlock()
	}()
	return r.reconcileCapturedDetail(ctx, s, pin, subject, pending, capture)
}

func detailScope(member assignment.MemberKey, pin reconciliationRepo, subject assignment.Subject) observation.ScanScope {
	return observation.ScanScope{Provider: observation.GitHub, Member: member, Reader: pin.reader, Repo: pin.key,
		Subject: subject, Endpoint: "detail"}
}

func (r *reconciliationOwner) allocateDetailRead(ctx context.Context, member assignment.MemberKey, pin reconciliationRepo, subject assignment.Subject) (observation.Observation, reconstore.ReadToken, error) {
	if subject.Repo != pin.key {
		return observation.Observation{}, reconstore.ReadToken{}, changed
	}
	scope := detailScope(member, pin, subject)
	allocation := reconciliationScope(scope)
	if recovery := r.detailRecovery; recovery != nil && targeted(ctx) {
		recovery.mu.Lock()
		defer recovery.mu.Unlock()
		if recovery.scopes[allocation] {
			return observation.Observation{}, reconstore.ReadToken{}, errScheduledDetailRecovery
		}
	}
	token, err := r.writer.AllocateRead(ctx, allocation)
	if err != nil {
		return observation.Observation{}, reconstore.ReadToken{}, err
	}
	return observation.Observation{
		Read:   observation.ReadToken{Scope: scope, Epoch: token.Epoch, Seq: token.Sequence},
		Object: subject, Origin: observation.Detail,
		Provenance: observation.Provenance{OrderDomain: scope.Stream(), Order: token.Sequence},
	}, token, nil
}

func (r *reconciliationOwner) reconcileExact(ctx context.Context, s service, pin reconciliationRepo, subject assignment.Subject, pending []reconstore.Recipient) error {
	capture, err := r.captureNativeDetail(ctx, s, subject)
	if err != nil {
		return err
	}
	return r.reconcileCapturedDetail(ctx, s, pin, subject, pending, capture)
}

func (r *reconciliationOwner) reconcileCapturedDetail(ctx context.Context, s service, pin reconciliationRepo, subject assignment.Subject,
	pending []reconstore.Recipient, capture nativeDetailCapture,
) (err error) {
	obs, token, err := r.allocateDetailRead(ctx, r.member(s.Handle), pin, subject)
	if err != nil {
		return err
	}
	defer func() {
		if targeted(ctx) || !errors.Is(err, reconstore.ErrConflict) {
			return
		}
		state, _, readErr := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{token.Scope.Key()}})
		if readErr != nil {
			err = errors.Join(err, readErr)
			return
		}
		cursor, ok := state.Records[token.Scope.Key()].Value.(reconstore.ScanCursor)
		if ok && cursor.Allocated > token.Sequence {
			err = errors.Join(err, errSupersededDetail)
		}
	}()
	targets := observation.ReadTargets{Read: obs.Read}
	for _, v := range pending {
		targets.Wakes = append(targets.Wakes, reconciliationWake(v))
	}
	if subject.Kind == assignment.Issue {
		var row issue
		if err := s.api(ctx, s.github, s.issueURLPath(subject.Number), nil, &row); err != nil {
			return err
		}
		if uint64(row.Number) != subject.Number || row.State != "open" && row.State != "closed" || len(row.Pull) != 0 {
			return unavailable
		}
		obs.Fields.State = issueDetailState(obs, row)
		return r.applyIssueObservation(ctx, s, row, obs, token, targets, pending, capture)
	}
	snap := newSnapshot()
	if _, err := s.pullFact(ctx, int(subject.Number), snap); err != nil {
		return err
	}
	p := snap.Pulls[int(subject.Number)]
	state := observation.Closed
	if p.Open {
		state = observation.Open
	}
	assigned := p.Assigned && s.senderFor(p.Author) != ""
	proof := reconciliationDigest("pull-detail", obs.Provenance.OrderDomain, p.Head, p.Base, p.Author, string(state), strconv.FormatBool(assigned))
	obs.Fields = observation.ForgeFields{
		Role:     assignment.Reviewer,
		State:    observation.Field[observation.ObjectState]{Status: observation.Known, Value: state, Proof: proof},
		Member:   observation.Field[bool]{Status: observation.Known, Value: assigned, Proof: proof},
		Author:   observation.Field[string]{Status: observation.Known, Value: p.Author, Proof: proof},
		Revision: observation.Field[assignment.Revision]{Status: observation.Known, Value: assignment.Revision{Head: p.Head, Base: p.Base}, Proof: proof},
	}
	return r.applyPullObservation(ctx, s, p, obs, token, targets, pending, capture)
}

func (s service) issueURLPath(n uint64) string {
	return fmt.Sprintf("%s/issues/%d", s.repoURL(), n)
}

func issueDetailState(obs observation.Observation, row issue) observation.Field[observation.ObjectState] {
	proof := reconciliationDigest("issue-detail", obs.Provenance.OrderDomain, row.State, strconv.FormatUint(obs.Object.Number, 10))
	return observation.Field[observation.ObjectState]{Status: observation.Known, Value: observation.ObjectState(row.State), Proof: proof}
}

func (r *reconciliationOwner) applyIssueObservation(ctx context.Context, s service, row issue, obs observation.Observation, token reconstore.ReadToken, targets observation.ReadTargets, pending []reconstore.Recipient, capture nativeDetailCapture) error {
	if obs.Fields.State.Value == observation.Closed {
		native, nativeErr := r.reconcileNativeThreadTargets(ctx, s, obs.Object, token, nativeThreadSnapshot{issue: row}, coveredWakeRecipients(obs, token, targets, pending), capture)
		if nativeErr != nil && native == nil {
			return nativeErr
		}
		for _, role := range []assignment.Role{assignment.Author, assignment.Reviewer} {
			fact, ok := obs.ForFence(role, token.Sequence)
			if !ok {
				return changed
			}
			// Author and reviewer share a provider read but own distinct role fences.
			fact.Key.Stream += "/" + string(role)
			if err := r.applyRetirement(ctx, fact); err != nil {
				return err
			}
		}
		return errors.Join(nativeErr, r.setWakeDisposition(ctx, obs, token, targets, pending, assignment.EventRejected, "issue-closed", native, false))
	}
	var assignmentBound bool
	if r.repositoryReader != nil {
		member := obs.Read.Scope.Member
		state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member}})
		if err != nil {
			return err
		}
		for _, role := range []assignment.Role{assignment.Author, assignment.Reviewer} {
			var active bool
			for key, current := range state.Assignments {
				if key.Member == member && key.Target == obs.Object && key.Role == role &&
					current.Generation > 0 && current.Subscription && !current.Retired {
					active, assignmentBound = true, true
					break
				}
			}
			if !active {
				continue
			}
			known := row.Labels != nil
			eligible := exclusiveRoleOwner(row, s.Handle)
			if role == assignment.Reviewer {
				known, eligible = row.Body != "", hasReviewer(row.Body, s.Reviewer)
			}
			if !known {
				continue
			}
			if err := r.recordIssueRole(ctx, obs, token, role, eligible); err != nil {
				return err
			}
		}
	}
	native, nativeErr := r.reconcileNativeThreadTargets(ctx, s, obs.Object, token, nativeThreadSnapshot{issue: row}, coveredWakeRecipients(obs, token, targets, pending), capture)
	finish := func(state assignment.EventState, reason string, noAssignment bool) error {
		if nativeErr != nil && native == nil {
			return nativeErr // A failed native association commit cannot fall through.
		}
		return errors.Join(nativeErr, r.setWakeDisposition(ctx, obs, token, targets, pending, state, reason, native, noAssignment))
	}
	if r.planProof != nil {
		approval, err := r.planProof(ctx, s, row, token)
		if err != nil {
			return err
		}
		if approval.Approval != (assignment.Digest{}) {
			k := approval.Parent.Assignment
			if k.Member != obs.Read.Scope.Member || k.Target != obs.Object {
				return changed
			}
			if err := r.linkApprovedPlan(ctx, approval, token); err != nil {
				return err
			}
			state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Assignments: []assignment.AssignmentKey{k}})
			if err != nil {
				return err
			}
			link := state.Assignments[k].PlanLinks[approval.Parent.Generation]
			if link.Approval == approval.Approval && link.ChildGeneration > 0 && link.WaitingReason == "" {
				return finish(assignment.EventDelivered, "", false)
			}
			if link.WaitingReason != "" {
				return finish(assignment.EventPending, link.WaitingReason, false)
			}
		}
	}
	return finish(assignment.EventPending, "pending-issue-application", !assignmentBound)
}

// recordIssueRole shares one provider ordering domain between scheduled
// issue observation and freshly verified role admission. Allocate token
// before reading the exact issue; eligible requires positive role evidence.
func (r *reconciliationOwner) recordIssueRole(ctx context.Context, obs observation.Observation, token reconstore.ReadToken, role assignment.Role, eligible bool) error {
	if obs.Object.Kind != assignment.Issue || token.Scope != reconciliationScope(obs.Read.Scope) ||
		token.Sequence != obs.Read.Seq || token.Epoch != obs.Read.Epoch || token.Epoch != r.epoch {
		return changed
	}
	obs.Fields.Role = role
	obs.Fields.Member = observation.Field[bool]{Status: observation.Known, Value: eligible,
		Proof: reconciliationDigest("issue-role-membership", obs.Read.Scope.Stream(), string(role), strconv.FormatBool(eligible))}
	fact, ok := obs.ForFence(role, token.Sequence)
	if !ok {
		return changed
	}
	fact.Key.Stream += "/" + string(role)
	if eligible {
		return r.update(ctx, reconstore.Scope{Fences: []assignment.FenceKey{fact.Scope}}, fact, token)
	}
	return r.applyRetirement(ctx, fact)
}

func (r *reconciliationOwner) applyPullObservation(ctx context.Context, s service, p Pull, obs observation.Observation, token reconstore.ReadToken, targets observation.ReadTargets, pending []reconstore.Recipient, capture nativeDetailCapture) error {
	member := obs.Read.Scope.Member
	k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation, Target: obs.Object}
	fact, ok := obs.ForFence(k.Role, token.Sequence)
	if !ok {
		return changed
	}
	scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{k}}
	native, nativeErr := r.reconcileNativeThreadTargets(ctx, s, obs.Object, token, nativeThreadSnapshot{pull: p}, coveredWakeRecipients(obs, token, targets, pending), capture)
	if nativeErr != nil {
		return nativeErr
	}
	if p.Author == s.Reviewer && native != nil {
		disposition, reason := assignment.EventPending, "missing-review-association"
		if !p.Open {
			disposition, reason = assignment.EventRejected, "pull-closed"
		}
		return r.setWakeDisposition(ctx, obs, token, targets, pending, disposition, reason, native, true)
	}
	if fact.Status != assignment.Present {
		if err := r.applyRetirement(ctx, fact); err != nil {
			return err
		}
		if err := r.resolveReviewClock(ctx, s, fact.Scope); err != nil {
			return err
		}
		return r.setWakeDisposition(ctx, obs, token, targets, pending, assignment.EventRejected, "review-membership-ended", native, false)
	}
	if err := r.resolveReviewClock(ctx, s, fact.Scope); err != nil {
		return err
	}
	if err := r.update(ctx, scope, fact, token); err != nil {
		return err
	}
	state, _, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	row := state.Assignments[k]
	disposition, reason := assignment.EventPending, "missing-review-association"
	if row.Retired {
		return r.setWakeDisposition(ctx, obs, token, targets, pending, assignment.EventRejected, "review-assignment-retired", native, false)
	}
	if row.Generation > 0 && row.Subscription && row.Authority.Recipient.Source.Slack != (assignment.SlackKey{}) {
		disposition, reason, err = r.reconcileReviewHead(ctx, s, p, obs, token, row)
	}
	if err != nil {
		return err
	}
	return r.setWakeDisposition(ctx, obs, token, targets, pending, disposition, reason, native, row.Generation == 0)
}

func coveredWakeRecipients(obs observation.Observation, token reconstore.ReadToken, targets observation.ReadTargets, pending []reconstore.Recipient) []reconstore.Recipient {
	var candidates []reconstore.Recipient
	for _, v := range pending {
		need := observation.Requirements{}
		if obs.Object.Kind == assignment.PR {
			need.Membership, need.Revision, need.Author = assignment.Reviewer, true, true
		}
		if obs.Completes(targets, reconciliationWake(v), need, token.Sequence) {
			candidates = append(candidates, v)
		}
	}
	return candidates
}

func (r *reconciliationOwner) setWakeDisposition(ctx context.Context, obs observation.Observation, token reconstore.ReadToken, targets observation.ReadTargets,
	pending []reconstore.Recipient, disposition assignment.EventState, reason string, native nativeWakeResults, noAssignment bool,
) error {
	candidates := coveredWakeRecipients(obs, token, targets, pending)
	records := []reconstore.RecordKey{token.Scope.Key()}
	for _, v := range candidates {
		records = append(records, v.Key())
	}
	state, versions, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: records})
	if err != nil {
		return err
	}
	var updates []reconstore.Row
	for _, v := range candidates {
		old := state.Records[v.Key()]
		if old.Value == nil {
			return reconstore.ErrConflict
		}
		before := old.Value.(reconstore.Recipient)
		if terminalRelayRecipient(before) {
			continue
		}
		result := native[v.Key()]
		if !result.exact && obs.Fields.State.Value == observation.Closed && disposition == assignment.EventRejected {
			// A positively closed object supplies independent terminal proof
			// for a recipient that has no retained native obligations.
			result = nativeWakeResult{}
		}
		state, cause := mergeNativeThreadWake(disposition, reason, result, noAssignment)
		if state == assignment.EventPending && before.Reason == legacyNativeWakeReason && result.state == assignment.EventPending {
			cause = before.Reason
		}
		proof := obs.Fields.State.Proof
		if result.proof != (assignment.Digest{}) && result.state == state {
			proof = reconciliationDigest("native-wake-recipient-proof", fmt.Sprintf("%x", proof), fmt.Sprintf("%x", result.proof))
		}
		v.State, v.Reason, v.Proof = state, cause, proof
		if before != v {
			updates = append(updates, reconstore.Row{Value: v, Version: old.Version + 1})
		}
	}
	old := state.Records[token.Scope.Key()]
	cursor, ok := old.Value.(reconstore.ScanCursor)
	if !ok || cursor.Allocated != token.Sequence {
		return reconstore.ErrConflict
	}
	cursor.Covered, cursor.Proof = token.Sequence, obs.Fields.State.Proof
	updates = append(updates, reconstore.Row{Value: cursor, Version: old.Version + 1})
	id := reconciliationDigest("observed-object", obs.Read.Scope.Stream(), fmt.Sprint(token.Sequence), string(disposition), reason, fmt.Sprint(old.Version))
	return r.write(ctx, id, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Records: updates, Reads: []reconstore.ReadToken{token}})
}

func slackReviewEvent(member assignment.MemberKey, source reconpolicy.SlackSource) assignment.EventRef {
	key := assignment.SlackKey{Workspace: source.Key.Workspace, Channel: source.Key.Channel,
		RootTS: source.Key.RootTS, MessageTS: source.Key.MessageTS}
	return assignment.EventRef{
		Recipient: assignment.RecipientKey{Member: member, Source: assignment.SourceKey{Slack: key}},
		Revision:  reconciliationDigest("slack-review-source", source.Actor, source.EditTS, fmt.Sprintf("%x", source.Digest)),
	}
}

func (proof reviewProof) validateReview(k assignment.AssignmentKey, p Pull, accepted assignment.GrantRevision) (reconpolicy.Authorization, reconpolicy.Decision) {
	input := proof.request
	input.AcceptedGrant = reconpolicy.Digest(accepted)
	match := input.Member == (reconpolicy.MemberKey{Installation: k.Member.Installation, Member: k.Member.Member}) &&
		input.Action == reconpolicy.ImplementationReviewer && input.Stage == reconpolicy.Intake &&
		input.Mode == reconpolicy.Native && input.Trigger == reconpolicy.SlackIntake &&
		input.Target == (reconpolicy.Subject{Repo: reconpolicy.RepoKey{Host: k.Target.Repo.Host, ID: k.Target.Repo.ID}, Kind: reconpolicy.PullRequest, Number: k.Target.Number}) &&
		input.Head == p.Head && input.Base == p.Base && proof.facts.Pull.Author.Login == p.Author
	if !match {
		return reconpolicy.Authorization{}, reconpolicy.Decision{Outcome: reconpolicy.Pending, Reason: reconpolicy.GrantScopeMismatch}
	}
	return reconpolicy.Validate(proof.member, proof.grant, input, proof.facts)
}

// acceptReview is L10's verified Slack intake boundary. Its exact source
// stays attached to the assignment after a model turn reaches completion.
func (r *reconciliationOwner) acceptReview(ctx context.Context, k assignment.AssignmentKey, p Pull, proof reviewProof, token reconstore.ReadToken, continuation ...reviewContinuation) error {
	if !k.Valid() || k.Role != assignment.Reviewer || k.Phase != assignment.Implementation ||
		k.Target.Number != uint64(p.Number) || !p.Open || !p.Assigned || p.Empty || token.Sequence == 0 {
		return changed
	}
	auth, decision := proof.validateReview(k, p, assignment.GrantRevision{})
	if decision.Outcome != reconpolicy.Allowed {
		return fmt.Errorf("%w: %s", badHandoff, decision.Reason)
	}
	event := slackReviewEvent(k.Member, auth.Source())
	a := assignment.Authority{
		State: assignment.Allow, Assignment: k, Event: event, Revision: assignment.Revision{Head: p.Head, Base: p.Base},
		Grant: assignment.GrantRevision(auth.GrantRevision()), Proof: event.Revision, Freshness: event.Recipient.Source.Slack,
	}
	pin, known := r.repositories[proof.facts.Repo.Repo.FullName]
	if r.repositoryReader != nil {
		pin.reader = r.repositoryReader(service{Policy: Policy{Handle: k.Member.Member, Repo: proof.facts.Repo.Repo.FullName}})
	}
	readScope := observation.ScanScope{Provider: observation.GitHub, Member: k.Member, Reader: pin.reader, Repo: k.Target.Repo,
		Subject: k.Target, Endpoint: "detail"}
	if !known || pin.key != k.Target.Repo || !readScope.Valid() || token.Scope != reconciliationScope(readScope) || token.Epoch != r.epoch {
		return changed
	}
	scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{k}, Members: []assignment.MemberKey{k.Member}}
	fact := assignment.Observation{Scope: k.Fence(), Key: assignment.ObservationKey{Stream: readScope.Stream(), Sequence: token.Sequence},
		OrderDomain: readScope.Stream(), Order: token.Sequence, Status: assignment.Present,
		Proof: reconciliationDigest("pull-detail", readScope.Stream(), p.Head, p.Base, p.Author, string(observation.Open), "true")}
	if err := r.reconcileLegacyReviewRetirement(ctx, &fact, a.Freshness); err != nil {
		return err
	}
	if err := r.update(ctx, scope, fact, token); err != nil {
		return err
	}
	state, _, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	row := state.Assignments[k]
	var generation assignment.Generation
	if len(continuation) == 1 {
		generation = continuation[0].generation
	}
	if generation != 0 && (row.Retired || row.Generation != generation) {
		return assignment.ErrStale
	}
	if row.Generation != 0 && !row.Retired {
		if event.Recipient != row.Authority.Recipient && len(continuation) == 1 && r.reviewProof != nil {
			original, err := r.reviewProof(ctx, continuation[0].route, row.Authority, p)
			if err != nil {
				return err
			}
			if err := verifySlackReviewContinuation(original, proof, k, p, row.Grant, row.Authority, event); err != nil {
				return err
			}
			a.Grant = row.Grant
			generation = row.Generation
		} else if row.Grant != a.Grant {
			accepted, decision := proof.validateReview(k, p, row.Grant)
			if decision.Outcome == reconpolicy.Allowed && assignment.GrantRevision(accepted.GrantRevision()) == row.Grant {
				a.Grant = row.Grant
			}
		}
	}
	sequence := token.Sequence
	if prior := row.Events[event]; prior.Sequence != 0 {
		sequence = prior.Sequence
	}
	if err := r.update(ctx, scope, assignment.Request{Authority: a, Sequence: sequence, RevisionOrder: token.Sequence, Generation: generation}, token); err != nil {
		return err
	}
	state, _, err = r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	current := state.Assignments[k].Events[event]
	if current.State == assignment.EventRejected && current.Reason == "review-source-already-delivered" {
		return errFollowupAlreadyDelivered
	}
	if current.State == assignment.EventRejected && current.Reason == "before-retirement-cutoff" {
		return errReviewBeforeRetirementCutoff
	}
	if current.State != assignment.EventQueued && current.State != assignment.EventDelivered {
		return fmt.Errorf("%w: %s", assignment.ErrHeld, current.Reason)
	}
	return nil
}

func reviewHeadEvent(k assignment.AssignmentKey, generation assignment.Generation, revision assignment.Revision, reentryOrder uint64) assignment.EventRef {
	digest := reconciliationDigest("review-head", fmt.Sprintf("%x", k.ID()), fmt.Sprint(generation), revision.Head, revision.Base)
	if reentryOrder != 0 {
		digest = reconciliationDigest("review-head-reentry", fmt.Sprintf("%x", digest), fmt.Sprint(reentryOrder))
	}
	return assignment.EventRef{Recipient: assignment.RecipientKey{Member: k.Member, Source: assignment.SourceKey{Forge: assignment.ForgeKey{
		Repo: k.Target.Repo, Kind: assignment.ForgePR, ID: k.Target.Number,
	}}}, Revision: digest}
}

func (r *reconciliationOwner) reconcileReviewHead(ctx context.Context, s service, p Pull, obs observation.Observation, token reconstore.ReadToken, row assignment.Assignment) (assignment.EventState, string, error) {
	rev := obs.Fields.Revision.Value
	if p.Empty {
		return assignment.EventPending, "empty-review-head", nil
	}
	event := reviewHeadEvent(row.Key, row.Generation, rev, 0)
	prior := row.Events[event]
	returning := prior.State == assignment.EventRejected && !row.DeliveryUnresolved(prior) &&
		(prior.Reason == "revision-superseded" || prior.Reason == "source-revision-superseded")
	sequence := token.Sequence
	if returning {
		if row.Revision == rev {
			sequence = row.RevisionOrder
		}
		event = reviewHeadEvent(row.Key, row.Generation, rev, sequence)
	}
	var current assignment.Event
	if row.Revision == rev {
		current = row.Events[event]
		if current.Ref == (assignment.EventRef{}) && row.Events[row.Authority].Revision == rev {
			current = row.Events[row.Authority]
		}
	}
	present := func() (assignment.EventState, string) {
		switch current.State {
		case assignment.EventDelivered:
			if current.Generation == row.Generation && current.Revision == rev && current.Receipt != (assignment.Digest{}) {
				return assignment.EventDelivered, ""
			}
		case assignment.EventQueued:
			return assignment.EventQueued, "review-queued"
		case assignment.EventRejected:
			return assignment.EventPending, "review-event-rejected"
		}
		return "", ""
	}
	if r.repositoryReader == nil {
		if state, reason := present(); state != "" {
			return state, reason, nil
		}
	}
	if r.reviewProof == nil {
		return assignment.EventPending, "review-source-unverified", nil
	}
	proof, err := r.reviewProof(ctx, s, row.Authority, p)
	if err != nil {
		return assignment.EventPending, "review-source-unverified", err
	}
	auth, decision := proof.validateReview(row.Key, p, row.Grant)
	if decision.Outcome == reconpolicy.Denied {
		fact := assignment.Observation{Scope: row.Key.Fence(), Key: assignment.ObservationKey{Stream: obs.Read.Scope.Stream() + "/source", Sequence: token.Sequence},
			OrderDomain: obs.Read.Scope.Stream(), Order: token.Sequence, Status: assignment.Removed,
			Proof: reconciliationDigest("review-source-withdrawn", fmt.Sprintf("%x", row.Authority.ID()), string(decision.Reason))}
		return assignment.EventRejected, string(decision.Reason), r.applyRetirement(ctx, fact)
	}
	if decision.Outcome != reconpolicy.Allowed {
		return assignment.EventPending, string(decision.Reason), nil
	}
	if slackReviewEvent(row.Key.Member, auth.Source()) != row.Authority ||
		assignment.GrantRevision(auth.GrantRevision()) != row.Grant {
		return assignment.EventPending, "review-source-or-grant-changed", nil
	}
	if current.Ref == (assignment.EventRef{}) {
		current, err = r.migrationReviewCoverage(ctx, row, rev, obs.Fields.Revision.Proof, token)
		if err != nil {
			return assignment.EventPending, "legacy-review-base-unverified", err
		}
	}
	if state, reason := present(); state != "" {
		if row.Revision == rev && state == assignment.EventDelivered {
			work, why, err := r.reconcileReviewDiscussion(ctx, s, p, token, row, proof)
			if work != "" || err != nil {
				return work, why, err
			}
		}
		return state, reason, nil
	}
	scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{row.Key}}
	advance := func() error {
		return r.update(ctx, scope, assignment.RevisionUpdate{Assignment: row.Key, Generation: row.Generation,
			Sequence: token.Sequence, Grant: row.Grant, Revision: rev, Proof: obs.Fields.Revision.Proof}, token)
	}
	if returning && row.Revision != rev {
		// Bind a returning head to the committed revision read order before
		// fan-out. Restart reuses that order and the original receipt stays terminal.
		if err := advance(); err != nil {
			return assignment.EventPending, "", err
		}
		state, _, err := r.writer.Snapshot(ctx, scope)
		if err != nil {
			return assignment.EventPending, "", err
		}
		if current := state.Assignments[row.Key]; current.Generation != row.Generation ||
			current.Revision != rev || current.RevisionOrder != token.Sequence {
			return assignment.EventPending, "", assignment.ErrStale
		}
	}
	// Recovery retries the exact delivery on a fresh read.
	delivery := reconstore.DeliveryKey{Source: event.Recipient.Source, Revision: event.Revision}
	recipient := reconstore.Recipient{Delivery: delivery, Member: row.Key.Member,
		State: assignment.EventPending, Reason: "pending-head-application"}
	fanout := reconstore.Fanout{Delivery: reconstore.Delivery{
		Delivery: delivery, Proof: event.Revision, Recipients: []assignment.MemberKey{row.Key.Member},
	}, Recipients: []reconstore.Recipient{recipient}}
	id := reconstore.ChangeID(event.ID())
	_, err = r.writer.ObserveAndFanout(ctx, id, r.epoch, fanout)
	if err = r.committed(ctx, id, err); err != nil {
		return assignment.EventPending, "", err
	}
	if !returning && row.Revision != rev {
		if err := advance(); err != nil {
			return assignment.EventPending, "", err
		}
	}
	if existing := row.Events[event]; existing.Sequence != 0 {
		sequence = existing.Sequence
	}
	err = r.update(ctx, scope, assignment.Request{Authority: assignment.Authority{
		State: assignment.Allow, Assignment: row.Key, Event: event, Revision: rev, Grant: row.Grant,
		Proof: obs.Fields.Revision.Proof, Freshness: row.Authority.Recipient.Source.Slack,
	}, Sequence: sequence, RevisionOrder: token.Sequence}, token)
	if err != nil {
		return assignment.EventPending, "", err
	}
	state, _, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return assignment.EventPending, "", err
	}
	applied := state.Assignments[row.Key].Events[event]
	if applied.State == assignment.EventQueued {
		return assignment.EventQueued, "review-queued", nil
	}
	return assignment.EventPending, applied.Reason, nil
}

func (e *engine) consumeReconciledGithub(ctx context.Context, s service, f *subscription, id string, work githubWork) error {
	h := f.github
	r := e.reconciliation
	recipient := r.relayRecipient(work)
	scope := reconstore.Scope{Records: []reconstore.RecordKey{recipient.Key()}}
	state, _, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	row, ok := state.Records[recipient.Key()].Value.(reconstore.Recipient)
	if !ok {
		return reconstore.ErrConflict
	}
	if terminalRelayRecipient(row) {
		return h.checkpointSelected(id, work, row)
	}

	route, _ := h.route(work.Item.Key)
	meter := githubMeter{h, route.Readers[work.Member]}
	if h.limits[meter.installation] == 0 {
		return inboxUnavailable
	}
	ctx = context.WithValue(ctx, meterKey{}, meter)
	ctx = withRetries(ctx, retryBook{"github": retries(ctx)["github"]})
	p, err := f.repositoryPolicy(work.Repository)
	if err != nil || e.paused() || disabled(f.dir) {
		return changed
	}
	if p.secondary {
		s = service{p, "guest", "guest", "guest", repositoryClient(f.dir, p.Guest, p.Repo)}
	}
	pin, err := r.verifyRepository(ctx, s)
	if err != nil {
		return err
	}
	if err := r.reconcileExact(ctx, s, pin, recipient.Delivery.Relay.Subject, []reconstore.Recipient{recipient}); err != nil {
		return err
	}
	state, _, err = r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	done, ok := state.Records[recipient.Key()].Value.(reconstore.Recipient)
	if !ok {
		return reconstore.ErrConflict
	}
	return h.checkpointSelected(id, work, done)
}

func (e *engine) reconciledReviewCycle(ctx context.Context, s service, dir string) error {
	r := e.reconciliation
	problems := r.scanPulls(ctx, s)
	problems = errors.Join(problems, e.reconciledSlackIntake(ctx, s, dir))
	routes, err := reviewPolicies(dir, s.Policy)
	if err != nil {
		return errors.Join(problems, err)
	}
	names := make([]string, 0, len(routes))
	for repo := range routes {
		names = append(names, repo)
	}
	slices.Sort(names)
	for _, repo := range names {
		p := routes[repo]
		svc := service{p, "guest", "guest", "guest", repositoryClient(dir, p.Guest, repo)}
		problems = errors.Join(problems, r.scanPulls(ctx, svc))
	}
	return problems
}

func (r *reconciliationOwner) resolveReviewClock(ctx context.Context, s service, scope assignment.FenceKey) error {
	profile, configured := r.clockProfiles[s.Workspace]
	if !configured {
		// Unverified barriers remain durable and block a new admission.
		return nil
	}
	query := reconstore.Scope{Fences: []assignment.FenceKey{scope}}
	state, _, err := r.writer.Snapshot(ctx, query)
	if err != nil {
		return err
	}
	var previous time.Time
	fence := state.Fences[scope]
	for _, barrier := range fence.Barriers {
		if barrier.Cutoff == (assignment.Cutoff{}) {
			continue
		}
		upper := barrier.Cutoff.Upper
		date := time.Unix(upper.Sec, int64(upper.Nsec)).Add(-time.Second).Add(-profile.MaximumLead)
		if date.After(previous) {
			previous = date
		}
	}
	for id, barrier := range fence.Barriers {
		if barrier.Cutoff != (assignment.Cutoff{}) {
			continue
		}
		input := reconpolicy.ClockBarrier{ID: fmt.Sprintf("%s/%d", id.Stream, id.Sequence),
			Principal: reconpolicy.SlackPrincipal{Workspace: s.Workspace, Bot: s.Bot}}
		sample, err := s.sampleReviewClock(ctx, input, previous)
		if err != nil {
			return err
		}
		cutoff, decision := reconpolicy.VerifySlackClock(input, profile, sample)
		if decision.Outcome != reconpolicy.Allowed {
			return fmt.Errorf("%w: %s", unavailable, decision.Reason)
		}
		_, upper, _ := cutoff.Bounds()
		stamp, err := assignment.ParseSlackStamp(fmt.Sprintf("%d.%09d", upper.Unix(), upper.Nanosecond()))
		if err != nil {
			return err
		}
		_, issuer, proof := cutoff.Provenance()
		err = r.update(ctx, query, assignment.Cutoff{Scope: scope, Barrier: id, Epoch: barrier.Epoch,
			Workspace: s.Workspace, Upper: stamp, Issuer: issuer, Proof: reconciliationDigest("slack-clock", proof, id.Stream, fmt.Sprint(id.Sequence))}, reconstore.ReadToken{})
		if err != nil {
			return err
		}
		previous, _ = http.ParseTime(sample.OriginDates[0])
	}
	return nil
}

func (s service) sampleReviewClock(ctx context.Context, barrier reconpolicy.ClockBarrier, previous time.Time) (reconpolicy.SlackClockSample, error) {
	const deadline = 15 * time.Second
	var sample reconpolicy.SlackClockSample
	err := gatedSlack(ctx, func(ctx context.Context) error {
		if err := retries(ctx).gate("slack"); err != nil {
			return err
		}
		read, cancel := context.WithTimeout(ctx, deadline)
		defer cancel()
		req, err := http.NewRequestWithContext(read, http.MethodGet, slack+"auth.test", nil)
		if err != nil || s.bot == "" {
			return unavailable
		}
		req.Header.Set("Authorization", "Bearer "+s.bot)
		req.Header.Set("Cache-Control", "no-cache")
		start := time.Now()
		resp, err := s.client.Do(req)
		if err != nil {
			return unavailable
		}
		defer resp.Body.Close()
		data, err := slackwire.ReadResponse(resp.Body, 64<<10)
		var auth struct {
			OK   bool
			Team string `json:"team_id"`
			User string `json:"user_id"`
		}
		if err != nil || resp.StatusCode != http.StatusOK || json.Unmarshal(data, &auth) != nil ||
			!auth.OK || auth.Team != barrier.Principal.Workspace || auth.User != barrier.Principal.Bot {
			return unavailable
		}
		date := slackOriginDate(resp.Header)
		sample = reconpolicy.SlackClockSample{Authenticated: reconpolicy.Verified, Principal: barrier.Principal,
			Barrier: barrier.ID, Reference: date, OriginDates: []string{date}, FreshAfterBarrier: true,
			Redirected: resp.Request != nil && resp.Request.URL.String() != req.URL.String(),
			Deadline:   deadline, Elapsed: time.Since(start), PreviousOriginDate: previous}
		return nil
	})
	return sample, err
}
