package supervisor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// These readers are owner-installed capabilities. Plan reads must come from
// fresh provider evidence matched to private turn pins. The attester must
// constrain the actual guest process through start; stock sbx cannot do so.
type selectedAdditionalRoles struct {
	readPlan  func(context.Context, service, assignment.AssignmentKey, string) (selectedPlanRead, error)
	readChild func(context.Context, assignment.Assignment, selectedPlanRead) (selectedChildProof, error)
	attest    func(context.Context, Policy, SessionGrant) (nativeRoleEvidence, error)
	readTurn  func(context.Context, assignment.Reservation, string, assignment.TurnState, time.Time) (selectedRoleTurn, error)
}

type nativeRoleEvidence struct {
	Native      reconpolicy.NativeRead
	Execution   reconpolicy.ExecutionRead
	Checkout    reconpolicy.CheckoutRead
	Boot        string
	TeamRelease reconpolicy.TeamReleaseRead
	TreeHead    string
}

type selectedPlanRead struct {
	reconpolicy.ProposalRead
	ObjectID uint64
	Evidence assignment.Digest
	Sequence uint64
	ReadAt   time.Time
	Source   reconpolicy.ForgeSource
	Complete bool
}

// A linked child has its own private grant, original Slack source, repository
// reader, issue ownership and optional PR binding. The parent cannot supply
// any of those facts on the child's behalf.
type selectedChildProof struct {
	Proof   selectedExecutionProof
	Binding assignment.PRBinding
	Read    reconstore.ReadToken
}

type roleAdmissionRead struct {
	observation observation.Observation
	token       reconstore.ReadToken
}

var (
	errPlanRoleProof  = errors.New("plan provider evidence unavailable")
	errRoleEventProof = errors.New("role trigger release evidence unavailable")
	errSlackRoleProof = errors.New("Slack-only execution profile unavailable")
)

func (rt *selectedRuntime) roleMemberPolicy(p Policy, cfg mentionConfig, enrollment *reviewEnrollment, recovery reconpolicy.SlackSource) reconpolicy.MemberPolicy {
	pin := rt.config.Members[p.Handle]
	repo := rt.config.Repositories[p.Repo]
	floor, _ := reconpolicy.LegacyEnrollmentCutoff(p.Since.UTC().Format(time.RFC3339Nano))
	in := reconpolicy.MemberPolicyInput{
		Config: reconpolicy.PrivateReady, Epoch: pin.Epoch, Enrollment: floor, MentionSince: cfg.Since,
		Pin: reconpolicy.MemberPin{Key: reconpolicy.MemberKey{Installation: rt.owner.installation, Member: p.Handle},
			Principal: reconpolicy.SlackPrincipal{Workspace: p.Workspace, Bot: p.Bot},
			Channel:   p.Channel, Primary: reconpolicy.RepoKey{Host: repo.Host, ID: repo.ID}},
		Chief: p.Chief, Peers: authorBindings(p),
		Native:     reconpolicy.NativeBinding{Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime},
		ForgeActor: pin.Readers[p.Repo].Actor, ForgeApp: pin.Readers[p.Repo].App,
	}
	for _, sender := range cfg.Senders {
		in.Roster = append(in.Roster, reconpolicy.RosterEntry{Sender: sender, Access: reconpolicy.ConversationAccess})
	}
	if enrollment != nil {
		in.EventSince, in.RecoverEvent = enrollment.EventsSince, recovery
		operator := enrollment.Operator.Bot
		if operator != "" && cfg.allowed(p, operator) {
			in.Roster = append(in.Roster, reconpolicy.RosterEntry{Sender: operator, Access: reconpolicy.NativeAccess | reconpolicy.ConversationAccess})
		}
	}
	member, _ := reconpolicy.LoadMemberPolicy(in)
	return member
}

func roleAction(k assignment.AssignmentKey) reconpolicy.Action {
	if k.Target.Kind != assignment.Issue {
		return 0
	}
	switch {
	case k.Role == assignment.Author && k.Phase == assignment.Plan:
		return reconpolicy.PlanAuthor
	case k.Role == assignment.Reviewer && k.Phase == assignment.Plan:
		return reconpolicy.PlanReviewer
	case k.Role == assignment.Author && k.Phase == assignment.Implementation:
		return reconpolicy.ImplementationAuthor
	default:
		return 0
	}
}

func exclusiveRoleOwner(i issue, handle string) bool {
	if handle == "" {
		return false
	}
	owner := ""
	for _, label := range i.Labels {
		if strings.HasPrefix(strings.ToLower(label.Name), "owner:") {
			if owner != "" || label.Name != "owner:"+handle {
				return false
			}
			owner = label.Name
		}
	}
	return owner != ""
}

func (rt *selectedRuntime) readRoleProof(ctx context.Context, f *subscription, k assignment.AssignmentKey, ref assignment.EventRef) (selectedExecutionProof, SessionGrant, assignment.PRBinding, error) {
	return rt.readIssueRoleProof(ctx, f, k, ref, nil)
}

func (rt *selectedRuntime) readIssueRoleProof(ctx context.Context, f *subscription, k assignment.AssignmentKey, ref assignment.EventRef, admission *roleAdmissionRead) (selectedExecutionProof, SessionGrant, assignment.PRBinding, error) {
	var proof selectedExecutionProof
	var g SessionGrant
	var binding assignment.PRBinding
	now := time.Now()
	repo := rt.repositoryName(k.Target.Repo)
	p, cfg, err := rt.currentSlackRole(f, k.Member)
	if err != nil {
		return proof, g, binding, err
	}
	s := rt.client(f.dir, p)
	private, err := selectedSessionConfig(f.dir, p)
	if err != nil || private == nil || p.Repo != repo ||
		roleAction(k) == 0 || private.Role != string(k.Role) || private.Phase != string(k.Phase) || uint64(private.Issue) != k.Target.Number {
		return proof, g, binding, errors.Join(badHandoff, err)
	}
	g = *private
	pin, err := rt.owner.verifyRepository(ctx, s)
	if err != nil {
		return proof, g, binding, err
	}
	if pin.key != k.Target.Repo {
		return proof, g, binding, changed
	}
	if admission != nil {
		admission.observation, admission.token, err = rt.owner.allocateDetailRead(ctx, k.Member, pin, k.Target)
		if err != nil {
			return proof, g, binding, err
		}
	}
	live, err := s.reviewSlackRead(ctx, ref)
	if err != nil {
		return proof, g, binding, err
	}
	if live.Message != reconpolicy.Verified || live.Membership != reconpolicy.Verified ||
		live.Addressed != reconpolicy.Verified || live.Source.Actor != g.Sender ||
		g.Request != "" && live.Source.Key.MessageTS != g.Request {
		return proof, g, binding, changed
	}
	m, found, err := exactSlackInput(ctx, s, live.Source.Key.RootTS, live.Source.Key.MessageTS)
	if err != nil || !found || !roleSourceMatches(s.Policy, g, m) || slackReviewEvent(k.Member, slackSource(s.Policy, m)) != ref {
		return proof, g, binding, errors.Join(changed, err)
	}
	memberPin := rt.config.Members[p.Handle]
	reader := memberPin.Readers[s.Repo]
	target := executionSubject(k.Target)
	identity := reconpolicy.RepoIdentity{Key: target.Repo, FullName: s.Repo}
	native := reconpolicy.NativeBinding{Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime}

	var i issue
	if err := s.api(ctx, s.github, s.issueURLPath(k.Target.Number), nil, &i); err != nil {
		return proof, g, binding, err
	}
	if i.Number != g.Issue || i.State != "open" || len(i.Pull) != 0 {
		return proof, g, binding, changed
	}
	if admission != nil {
		admission.observation.Fields.State = issueDetailState(admission.observation, i)
	}
	const branch = "main"
	var base struct{ Object struct{ SHA string } }
	if err := s.api(ctx, s.github, s.repoURL()+"/git/ref/heads/"+branch, nil, &base); err != nil {
		return proof, g, binding, err
	}
	if !sha.MatchString(base.Object.SHA) {
		return proof, g, binding, changed
	}

	// Older exact-request grants have no separate Since value. Their exact
	// request pin still applies and the independent mention floor is strict.
	floor := g.Since
	sourcePin := reconpolicy.SlackSource{}
	if g.Request != "" {
		floor, sourcePin = cfg.Since, live.Source
	}
	scope := reconpolicy.Local
	if g.Scope == "team" {
		scope = reconpolicy.Team
	}
	grant := reconpolicy.RepoGrantInput{
		Config: reconpolicy.PrivateReady, Member: reconpolicy.MemberKey{Installation: k.Member.Installation, Member: k.Member.Member},
		Repo: identity, Action: roleAction(k), Epoch: memberPin.Epoch, Reader: reader,
		Root: g.Workdir, Branch: branch, Target: target, Sender: g.Sender, SourcePin: sourcePin,
		LegacySince: floor, Native: native, Authors: authorBindings(s.Policy), Scope: scope, NeedsApproval: g.PlanReviewer != "",
	}
	proof.member = rt.roleMemberPolicy(p, cfg, nil, reconpolicy.SlackSource{})
	proof.request = reconpolicy.Request{
		Assignment: reconpolicy.Assignment{Member: grant.Member, Action: grant.Action, Target: target},
		Reference:  reconpolicy.WorkReference{State: reconpolicy.ResolvedReference, Target: target},
		Stage:      reconpolicy.Intake, Mode: reconpolicy.Native, Trigger: reconpolicy.SlackIntake,
		Source: live.Source, Branch: branch, Base: base.Object.SHA,
	}
	proof.facts = reconpolicy.Evidence{
		Slack: live, Repo: reconpolicy.RepoRead{State: reconpolicy.Verified, Repo: identity, Reader: reader},
		Base: reconpolicy.BranchRead{State: reconpolicy.Verified, Repo: target.Repo, Branch: branch, Revision: base.Object.SHA},
		Issue: reconpolicy.IssueRead{State: reconpolicy.Verified, Subject: target, Open: true,
			Owner: reader.Actor, ExclusiveOwner: exclusiveRoleOwner(i, p.Handle)},
		ReadAt: now,
	}
	switch grant.Action {
	case reconpolicy.PlanAuthor:
		proof.request.Proposal = reconpolicy.Digest(reconciliationDigest("plan-author-input", fmt.Sprintf("%x", ref.ID()), base.Object.SHA))
	case reconpolicy.PlanReviewer:
		plan, err := rt.readSelectedPlan(ctx, s, k, base.Object.SHA, m)
		if err != nil {
			return proof, g, binding, err
		}
		if !hasReviewer(i.Body, s.Reviewer) || !exclusiveRoleOwner(i, planOwnerHandle(rt, s.Repo, plan.Author.Login)) {
			return proof, g, binding, changed
		}
		proof.facts.Proposal = plan.ProposalRead
		proof.plan = plan
		proof.request.Proposal = plan.Digest
	case reconpolicy.ImplementationAuthor:
		if scope == reconpolicy.Team {
			if g.PR > 0 {
				grant.PRPin = reconpolicy.Subject{Repo: target.Repo, Kind: reconpolicy.PullRequest, Number: uint64(g.PR)}
			}
			binding, err = s.readRolePull(ctx, g, k.Target, &proof)
			if err != nil {
				return proof, g, binding, err
			}
		} else if g.PR > 0 {
			return proof, g, binding, badHandoff
		}
	}
	if g.Head != proof.request.Base {
		return proof, g, binding, changed
	}
	if binding != (assignment.PRBinding{}) {
		g.PR, g.Head = int(binding.Subject.Number), binding.Head
	}
	proof.grant, _ = reconpolicy.LoadRepoGrant(grant)
	// X11 receives the verified event pin even for a Since-based grant.
	g.Request, g.Since = live.Source.Key.MessageTS, ""
	proof.checkLocal = func() error {
		current, mentions, err := rt.currentSlackRole(f, k.Member)
		if err != nil || current != p || mentions.Since != cfg.Since || !slices.Equal(mentions.Senders, cfg.Senders) {
			return errors.Join(changed, err)
		}
		grant, err := selectedSessionConfig(f.dir, current)
		if err != nil || grant == nil || *grant != *private || grant.paused(f.dir) {
			return errors.Join(changed, err)
		}
		return nil
	}
	return proof, g, binding, nil
}

func roleSourceMatches(p Policy, g SessionGrant, m message) bool {
	if !addressed(m, p.Bot) || g.Sender != m.User || !g.matches(p, m) || len(m.Text) > 8000 || sensitive.MatchString(m.Text) {
		return false
	}
	target, reason := slackAssociation(p, m)
	return reason == "" && (target.number == 0 && g.Request != "" ||
		target.number == g.Issue && target.repo == g.Repo && target.kind != "pull")
}

func planOwnerHandle(rt *selectedRuntime, repo, actor string) string {
	match := ""
	for handle, pin := range rt.config.Members {
		if pin.Primary == repo && strings.EqualFold(pin.Readers[repo].Actor.Login, actor) {
			if match != "" {
				return ""
			}
			match = handle
		}
	}
	return match
}

func (s service) readRolePull(ctx context.Context, g SessionGrant, target assignment.Subject, proof *selectedExecutionProof) (assignment.PRBinding, error) {
	n := g.PR
	if n == 0 {
		var err error
		n, err = s.discoverAuthor(ctx, g)
		if err != nil || n == 0 {
			return assignment.PRBinding{}, err
		}
	}
	snap := newSnapshot()
	raw, err := s.pullFact(ctx, n, snap)
	if err != nil {
		return assignment.PRBinding{}, err
	}
	p := snap.Pulls[n]
	if !p.Open || !g.ownsPull(s.Policy, raw) || linkedIssue(raw.Body, s.Repo) != g.Issue || p.Base != proof.request.Base {
		return assignment.PRBinding{}, changed
	}
	subject := assignment.Subject{Repo: target.Repo, Kind: assignment.PR, Number: uint64(n)}
	bound := executionSubject(subject)
	proof.request.BoundPR, proof.request.Head = bound, p.Head
	// An explicit pin and complete positive discovery both require exact detail.
	proof.facts.Pull = reconpolicy.PullRead{State: reconpolicy.Verified, Subject: bound, LinkedTo: executionSubject(target),
		Open: true, Author: reconpolicy.ForgeIdentity{Login: raw.User.Login, ID: raw.User.ID}, Head: p.Head, UniqueIssueBinding: reconpolicy.Verified}
	return assignment.PRBinding{Subject: subject, Head: p.Head, Author: raw.User.Login,
		Evidence: reconciliationDigest("author-pull-binding", s.Repo, strconv.Itoa(g.Issue), strconv.Itoa(n), p.Head, raw.User.Login)}, nil
}

func (rt *selectedRuntime) readSelectedPlan(ctx context.Context, s service, k assignment.AssignmentKey, base string, source message) (selectedPlanRead, error) {
	started := time.Now()
	var plan selectedPlanRead
	var err error
	if rt.additionalRoles.readPlan != nil {
		plan, err = rt.additionalRoles.readPlan(ctx, s, k, base)
	} else {
		plan, err = rt.readNativeTeamPlan(ctx, s, k, base, source)
	}
	now := time.Now()
	if err != nil {
		return selectedPlanRead{}, err
	}
	if !freshRoleRead(plan.ReadAt, now) || now.Sub(started) >= launchWindow ||
		plan.State != reconpolicy.Verified || plan.TurnChain != reconpolicy.Verified ||
		plan.Issue != executionSubject(k.Target) || plan.Base != base || plan.Digest == (reconpolicy.Digest{}) ||
		plan.Author.Login == "" || plan.Reviewer.Login != s.Reviewer || strings.EqualFold(plan.Author.Login, plan.Reviewer.Login) ||
		plan.Author.ID != 0 && plan.Author.ID == plan.Reviewer.ID {
		return selectedPlanRead{}, changed
	}
	return plan, nil
}

func freshRoleRead(read, now time.Time) bool {
	return !read.IsZero() && !now.Before(read) && now.Sub(read) < launchWindow
}

func (rt *selectedRuntime) admitSelectedRole(ctx context.Context, f *subscription, s service, input message, rec reconstore.Recipient) (bool, error) {
	g, err := selectedSessionConfig(f.dir, s.Policy)
	if err != nil {
		return false, err
	}
	if g == nil {
		return rt.holdLegacyAuthorHandoff(ctx, f, s, input, rec)
	}
	if g.Role == "reviewer" && g.Phase == "implementation" {
		return false, nil
	}
	if !roleSourceMatches(s.Policy, *g, input) {
		return rt.admitAdditionalFollowup(ctx, f, s, *g, input, rec)
	}
	member := rt.owner.member(s.Handle)
	ref := slackReviewEvent(member, slackSource(s.Policy, input))
	if rec.Member != member || rec.Delivery.Source != ref.Recipient.Source || rec.Delivery.Revision != ref.Revision {
		return true, changed
	}
	k := assignment.AssignmentKey{Member: member, Role: assignment.Role(g.Role), Phase: assignment.Phase(g.Phase),
		Target: assignment.Subject{Repo: rt.config.Repositories[s.Repo], Kind: assignment.Issue, Number: uint64(g.Issue)}}
	if handled, err := rt.classifyImplementationSource(ctx, k, *g, ref, rec, g.Head); handled || err != nil {
		return handled, err
	}
	if err := rt.owner.drainRetirements(ctx, member); err != nil {
		return true, err
	}
	if err := rt.owner.resolveReviewClock(ctx, s, k.Fence()); err != nil {
		return true, err
	}
	var admission roleAdmissionRead
	proof, current, binding, err := rt.readIssueRoleProof(ctx, f, k, ref, &admission)
	if err != nil {
		return true, errors.Join(rt.owner.slackDisposition(ctx, rec, assignment.EventPending, "role-source-unverified"), err)
	}
	if handled, err := rt.classifyImplementationSource(ctx, k, current, ref, rec, proof.request.Base); handled || err != nil {
		return handled, err
	}
	return rt.commitAdditionalRole(ctx, k, ref, rec, proof, binding, admission, assignment.Assignment{})
}

func (rt *selectedRuntime) commitAdditionalRole(ctx context.Context, k assignment.AssignmentKey, ref assignment.EventRef, rec reconstore.Recipient,
	proof selectedExecutionProof, binding assignment.PRBinding, admission roleAdmissionRead, baseline assignment.Assignment) (bool, error) {
	scope := executionScope(k)
	auth, decision := reconpolicy.Validate(proof.member, proof.grant, proof.request, proof.facts)
	if decision.Outcome != reconpolicy.Allowed {
		return true, rt.owner.slackDisposition(ctx, rec, assignment.EventPending, string(decision.Reason))
	}
	// Policy has verified the exact Slack source and current issue role.
	// Persist membership under the same ordered read as scheduled retirement.
	token := admission.token
	if err := rt.owner.recordIssueRole(ctx, admission.observation, token, k.Role, true); err != nil {
		return true, err
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, scope)
	if err != nil {
		return true, err
	}
	row := state.Assignments[k]
	sequence := token.Sequence
	if prior, ok := row.Events[ref]; ok {
		sequence = prior.Sequence
	}
	request := selectedRoleRequest(k, ref, ref.Recipient.Source.Slack, auth, proof, binding, sequence, token.Sequence)
	var update assignment.Input = request
	if proof.request.Trigger == reconpolicy.LinkedPlan {
		request.Generation = baseline.Generation
		request.Authority.Proof = reconciliationDigest("linked-role-follow-up", fmt.Sprintf("%x", request.Authority.Proof),
			fmt.Sprintf("%x", proof.roleApproval.ID()), fmt.Sprintf("%x", baseline.SlackAuthority.ID()),
			fmt.Sprint(baseline.Generation), fmt.Sprint(baseline.Parent.Generation))
		update = assignment.LinkedFollowup{Request: request, Parent: baseline.Parent,
			ApprovalEvent: proof.roleApproval, SlackAuthority: baseline.SlackAuthority}
	} else if row.Parent != (assignment.PlanParent{}) && !row.Retired {
		return true, assignment.ErrStale
	}
	if err := rt.owner.update(ctx, scope, update, token); err != nil {
		return true, err
	}
	state, _, err = rt.owner.writer.Snapshot(ctx, scope)
	if err != nil {
		return true, err
	}
	event := state.Assignments[k].Events[ref]
	switch event.State {
	case assignment.EventQueued, assignment.EventDelivered:
		return true, rt.owner.slackDisposition(ctx, rec, assignment.EventQueued, "role-queued")
	case assignment.EventRejected, assignment.EventPending:
		return true, rt.owner.slackDisposition(ctx, rec, event.State, event.Reason)
	default:
		return true, assignment.ErrStale
	}
}

// A legacy bounded handoff carries an issue even when its pinned message
// has no explicit reference. Preserve it until an independently authorized
// bounded adapter can verify and execute that workflow.
func (rt *selectedRuntime) holdLegacyAuthorHandoff(ctx context.Context, f *subscription, s service, input message, rec reconstore.Recipient) (bool, error) {
	var g implementationGrant
	err := readPrivate(filepath.Join(f.dir, "author-handoff.json"), &g)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	exact := g.Request != "" && g.Request == input.Ts && g.Sender == input.User
	if g.Repo != s.Repo || g.Author != s.Handle || g.Issue <= 0 || !addressed(input, s.Bot) || (!exact && !g.matches(s.Policy, input)) {
		return false, nil
	}
	return true, rt.owner.slackDisposition(ctx, rec, assignment.EventPending, "author-handoff-executor-unavailable")
}

func selectedRoleRequest(k assignment.AssignmentKey, ref assignment.EventRef, fresh assignment.SlackKey, auth reconpolicy.Authorization,
	proof selectedExecutionProof, binding assignment.PRBinding, sequence, order uint64) assignment.Request {
	return assignment.Request{Sequence: sequence, RevisionOrder: order, Binding: binding, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: k, Event: ref, Freshness: fresh,
		Revision: assignment.Revision{Head: proof.request.Head, Base: proof.request.Base, Plan: assignment.Digest(proof.request.Proposal)},
		Grant:    assignment.GrantRevision(auth.GrantRevision()),
		Proof:    reconciliationDigest("role-admission", fmt.Sprintf("%x", ref.ID()), fmt.Sprintf("%x", auth.GrantRevision())),
	}}
}

// executeAdditional stops the member pass after a start or unsettled reservation.
func (rt *selectedRuntime) executeAdditional(ctx context.Context, f *subscription, row assignment.Assignment, ref assignment.EventRef) (bool, error) {
	if rt.selector.Mode != "active" || !rt.selector.Dirty || roleAction(row.Key) == 0 {
		return false, assignment.ErrHeld
	}
	if !ref.Recipient.Source.Slack.Valid() && (ref != row.Authority || row.Parent == (assignment.PlanParent{}) || ref.Recipient.Source.Forge.Kind != assignment.ForgeIssueComment) {
		return false, errors.Join(errRoleEventProof, rt.holdNativeRole(ctx, ref, "role-trigger-proof-unavailable"))
	}
	k := row.Key
	proof, grant, binding, err := rt.readAdditionalTrigger(ctx, f, row, ref, nil)
	if err = roleReleaseBaseline(row, proof, binding, err); err != nil {
		return false, err
	}
	if grant.Scope != "team" && rt.additionalRoles.attest == nil {
		return false, errors.Join(errExecutionProfile, rt.holdNativeRole(ctx, ref, "native-execution-profile-unavailable"))
	}
	if grant.paused(f.dir) {
		return false, assignment.ErrHeld
	}
	p, _, err := rt.currentSlackRole(f, k.Member)
	if err != nil || p.Repo != grant.Repo {
		return false, errors.Join(changed, err)
	}
	lock, err := sessionLock(f.dir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	var lease assignment.Digest
	if _, err := rand.Read(lease[:]); err != nil {
		return false, err
	}
	evidence, err := rt.observeIssueRoleCheckout(ctx, p, grant, proof)
	if err != nil {
		return false, err
	}
	if err := matchRoleCheckout(proof, grant, evidence); err != nil {
		return false, err
	}
	reservation, err := rt.owner.reserveSelected(ctx, k, ref, p.SandboxID, evidence.Boot, grant.Workdir, lease)
	if err != nil {
		return errors.Is(err, reconstore.ErrUnknownCommit), err
	}
	if reservation.Generation != row.Generation || reservation.Revision != row.Revision ||
		reservation.Grant != row.Grant || reservation.Source != row.Authority || reservation.SlackAuthority != row.SlackAuthority || reservation.Binding != row.Binding {
		err := rt.owner.rejectSelectedStart(ctx, reservation, "dispatch-baseline-changed", assignment.ErrStale)
		return !errors.Is(err, errSelectedNoStart), err
	}
	prepare := func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
		fresh, current, bound, err := rt.readAdditionalTrigger(ctx, f, row, a.Events[0], nil)
		if err = roleReleaseBaseline(row, fresh, bound, err); err != nil {
			return selectedExecutionProof{}, err
		}
		if current != grant {
			return selectedExecutionProof{}, assignment.ErrStale
		}
		pin, _, err := rt.currentSlackRole(f, k.Member)
		if err != nil || pin != p {
			return selectedExecutionProof{}, errors.Join(assignment.ErrStale, err)
		}
		observed, err := rt.observeIssueRoleCheckout(ctx, pin, current, fresh)
		if err != nil {
			return selectedExecutionProof{}, err
		}
		if observed.Boot != evidence.Boot || observed.TreeHead != evidence.TreeHead {
			return selectedExecutionProof{}, assignment.ErrStale
		}
		if err := matchRoleCheckout(fresh, current, observed); err != nil {
			return selectedExecutionProof{}, err
		}
		fresh.facts.Native, fresh.facts.Execution, fresh.facts.Checkout = observed.Native, observed.Execution, observed.Checkout
		fresh.facts.TeamRelease = observed.TeamRelease
		fresh.boot, fresh.sandbox, fresh.checkout, fresh.lease = observed.Boot, observed.Native.Binding.Sandbox, observed.Checkout.Root, lease
		return fresh, nil
	}
	err = rt.owner.runSelectedNativeLocked(ctx, f.dir, lock, p, grant, reservation, nativeIssueResume(row, reservation), prepare, rt.owner.verifyTurn)
	return !errors.Is(err, errSelectedNoStart), err
}

func (rt *selectedRuntime) holdNativeRole(ctx context.Context, ref assignment.EventRef, reason string) error {
	rec := reconstore.Recipient{Member: ref.Recipient.Member,
		Delivery: reconstore.DeliveryKey{Source: ref.Recipient.Source, Revision: ref.Revision}}
	state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{rec.Key()}})
	if err != nil {
		return err
	}
	if prior, ok := state.Records[rec.Key()].Value.(reconstore.Recipient); ok && prior.State == assignment.EventQueued {
		return rt.owner.slackDisposition(ctx, rec, assignment.EventQueued, reason)
	}
	return nil
}

func roleReleaseBaseline(row assignment.Assignment, proof selectedExecutionProof, binding assignment.PRBinding, err error) error {
	if err != nil {
		return err
	}
	auth, decision := reconpolicy.Validate(proof.member, proof.grant, proof.request, proof.facts)
	if decision.Outcome != reconpolicy.Allowed {
		return fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	revision := assignment.Revision{Head: proof.request.Head, Base: proof.request.Base, Plan: assignment.Digest(proof.request.Proposal)}
	source := row.Authority
	if row.Parent != (assignment.PlanParent{}) {
		if proof.request.Trigger != reconpolicy.LinkedPlan || proof.roleApproval != row.Authority {
			return assignment.ErrStale
		}
		source = row.SlackAuthority
	}
	if row.Revision != revision || row.Binding != binding || row.Grant != assignment.GrantRevision(auth.GrantRevision()) ||
		source != slackReviewEvent(row.Key.Member, auth.Source()) {
		return assignment.ErrStale
	}
	return nil
}

func matchRoleCheckout(proof selectedExecutionProof, grant SessionGrant, evidence nativeRoleEvidence) error {
	auth, decision := reconpolicy.Validate(proof.member, proof.grant, proof.request, proof.facts)
	if decision.Outcome != reconpolicy.Allowed || !freshRoleRead(proof.facts.ReadAt, time.Now()) ||
		evidence.Native.State != reconpolicy.Verified ||
		!sessionUUID.MatchString(evidence.Boot) {
		return errExecutionProfile
	}
	if evidence.TeamRelease == (reconpolicy.TeamReleaseRead{}) {
		if evidence.Execution.State != reconpolicy.Verified || evidence.Execution.Capabilities != auth.Capabilities() {
			return errExecutionProfile
		}
	} else if grant.Scope != "team" || evidence.TeamRelease.State != reconpolicy.Verified ||
		evidence.TeamRelease.Kind != teamIssueRelease(proof.request.Action) ||
		evidence.Execution != (reconpolicy.ExecutionRead{}) || !sha.MatchString(evidence.TreeHead) {
		return errExecutionProfile
	}
	revision := proof.request.Base
	if proof.request.Head != "" {
		revision = proof.request.Head
	}
	tree := evidence.Checkout
	if tree.State != reconpolicy.Verified || tree.Root != grant.Workdir || tree.Revision != revision ||
		tree.Branch != proof.request.Branch || tree.Repo != proof.request.Target.Repo {
		return assignment.ErrStale
	}
	return nil
}

func (rt *selectedRuntime) readPlanApproval(ctx context.Context, s service, live issue, token reconstore.ReadToken) (assignment.PlanApproval, error) {
	var approval assignment.PlanApproval
	if live.Number <= 0 || live.State != "open" || len(live.Pull) != 0 {
		return approval, nil
	}
	k := assignment.AssignmentKey{Member: rt.owner.member(s.Handle), Role: assignment.Reviewer, Phase: assignment.Plan,
		Target: assignment.Subject{Repo: rt.config.Repositories[s.Repo], Kind: assignment.Issue, Number: uint64(live.Number)}}
	if !k.Valid() {
		return approval, changed
	}
	state, _, err := rt.owner.writer.Snapshot(ctx, executionScope(k))
	if err != nil {
		return approval, err
	}
	row := state.Assignments[k]
	if row.Generation == 0 || row.Retired || !row.Subscription {
		return approval, nil
	}
	f := rt.members[s.Handle]
	if f == nil {
		return approval, badHandoff
	}
	review, _, binding, err := rt.readRoleProof(ctx, f, k, row.Authority)
	if err != nil {
		return approval, err
	}
	return rt.observeCurrentPlan(ctx, row, review, binding, token)
}

func (rt *selectedRuntime) planApproval(ctx context.Context, row assignment.Assignment, plan selectedPlanRead) assignment.PlanApproval {
	if row.Retired || roleAction(row.Key) != reconpolicy.PlanReviewer || row.Generation == 0 ||
		!freshRoleRead(plan.ReadAt, time.Now()) || plan.State != reconpolicy.Verified ||
		plan.TurnChain != reconpolicy.Verified || plan.Approval != reconpolicy.Verified ||
		plan.Issue != executionSubject(row.Key.Target) ||
		plan.Base != row.Revision.Base || assignment.Digest(plan.Digest) != row.Revision.Plan ||
		plan.ObjectID == 0 || plan.Sequence == 0 || plan.Evidence == (assignment.Digest{}) ||
		plan.Author.Login == "" || plan.Reviewer.Login == "" || strings.EqualFold(plan.Author.Login, plan.Reviewer.Login) ||
		plan.Author.ID != 0 && plan.Author.ID == plan.Reviewer.ID {
		return assignment.PlanApproval{}
	}
	approval := assignment.PlanApproval{Parent: assignment.PlanParent{Assignment: row.Key, Generation: row.Generation},
		Base: plan.Base, Proposal: assignment.Digest(plan.Digest), Sequence: plan.Sequence,
		Approval: planApprovalDigest(row, plan), WaitingReason: "implementation-grant-unverified"}
	if rt.additionalRoles.readChild == nil {
		return approval
	}
	child, err := rt.additionalRoles.readChild(ctx, row, plan)
	if err != nil {
		return approval
	}
	approval.Implementation = selectedPlanChild(row, plan, approval.Approval, child)
	if approval.Implementation != nil {
		approval.ChildReadOrder = child.Read.Sequence
		approval.WaitingReason = ""
	}
	return approval
}

func planApprovalDigest(row assignment.Assignment, plan selectedPlanRead) assignment.Digest {
	return reconciliationDigest("plan-approval", fmt.Sprintf("%x", row.Key.ID()), fmt.Sprint(row.Generation),
		fmt.Sprint(plan.ObjectID), fmt.Sprintf("%x", plan.Evidence))
}

func selectedPlanChild(parent assignment.Assignment, plan selectedPlanRead, approval assignment.Digest, child selectedChildProof) *assignment.Request {
	proof := child.Proof
	req := proof.request
	k := assignment.AssignmentKey{Member: assignment.MemberKey{Installation: req.Member.Installation, Member: req.Member.Member},
		Role: assignment.Author, Phase: assignment.Implementation, Target: parent.Key.Target}
	if !k.Valid() || k.Member == parent.Key.Member || k.Member.Installation != parent.Key.Member.Installation ||
		req.Action != reconpolicy.ImplementationAuthor || req.Mode != reconpolicy.Native || req.Stage != reconpolicy.Intake ||
		req.Trigger != reconpolicy.LinkedPlan || req.Target != plan.Issue || req.Base != plan.Base || req.Proposal != plan.Digest ||
		req.ReviewerPin != plan.Reviewer || proof.facts.Proposal != plan.ProposalRead ||
		!freshRoleRead(proof.facts.ReadAt, time.Now()) ||
		child.Binding != (assignment.PRBinding{}) && (executionSubject(child.Binding.Subject) != req.BoundPR ||
			child.Binding.Head != req.Head || child.Binding.Author != proof.facts.Pull.Author.Login || child.Binding.Evidence == (assignment.Digest{})) ||
		child.Binding == (assignment.PRBinding{}) && req.BoundPR != (reconpolicy.Subject{}) {
		return nil
	}
	auth, decision := reconpolicy.Validate(proof.member, proof.grant, req, proof.facts)
	if decision.Outcome != reconpolicy.Allowed {
		return nil
	}
	// The approved comment triggers implementation. Its evidence is separate
	// from the original Slack request that establishes the author's freshness.
	ref := linkedPlanEvent(k, plan.ObjectID, approval)
	fresh := slackReviewEvent(k.Member, auth.Source()).Recipient.Source.Slack
	order := child.Read.Sequence
	if order == 0 {
		order = plan.Sequence
	}
	request := selectedRoleRequest(k, ref, fresh, auth, proof, child.Binding, plan.Sequence, order)
	request.SlackAuthority = slackReviewEvent(k.Member, auth.Source())
	return &request
}

// An installed Slack-only driver enforces exactly the scoped thread read and
// reply profile for the named member. Start uses the durable effect ID as a
// correlation key for a bounded local handoff under the member gate and
// returns without waiting for the model. Recover is read-only and requires
// exact positive evidence.
type selectedSlackOnlyExecutor interface {
	Attest(context.Context, assignment.ThreadKey, assignment.EventRef) (selectedSlackProfile, error)
	Start(context.Context, assignment.EffectID, assignment.ThreadKey, message) (selectedSlackReceipt, error)
	Recover(context.Context, assignment.EffectID, assignment.ThreadKey) (selectedSlackReceipt, error)
}

type selectedSlackProfile struct {
	Thread   assignment.ThreadKey
	Source   assignment.EventRef
	Applied  reconpolicy.ExecutionRead
	Evidence assignment.Digest
	ReadAt   time.Time
}

type selectedSlackReceipt struct {
	ID      assignment.EffectID
	Thread  assignment.ThreadKey
	Start   assignment.Digest
	Outcome assignment.Digest
}

func (rt *selectedRuntime) executeSlackOnly(ctx context.Context, f *subscription, state reconstore.State) error {
	if rt.selector.Mode != "active" || !rt.selector.Dirty {
		return nil
	}
	member := rt.owner.member(f.policy.Handle)
	var pending []reconstore.Recipient
	for _, row := range state.Records {
		rec, ok := row.Value.(reconstore.Recipient)
		if ok && rec.Member == member && rec.State == assignment.EventPending && (rec.Reason == "slack-only" || rec.Reason == nativeThreadRoute) &&
			rec.Delivery.Source.Slack.Valid() && rec.Delivery.Source.Forge == (assignment.ForgeKey{}) {
			pending = append(pending, rec)
		}
	}
	slices.SortFunc(pending, func(a, b reconstore.Recipient) int {
		x, y := a.Key().ID, b.Key().ID
		return slices.Compare(x[:], y[:])
	})
	var problems error
	for _, rec := range pending {
		if ctx.Err() != nil {
			return errors.Join(problems, ctx.Err())
		}
		stop, err := rt.executeSlackRecipient(ctx, f, rec)
		problems = errors.Join(problems, err)
		if stop {
			return problems
		}
	}
	return errors.Join(problems, rt.executeNativeThreadWakes(ctx, f, state))
}

func (rt *selectedRuntime) executeSlackRecipient(ctx context.Context, f *subscription, rec reconstore.Recipient) (bool, error) {
	// Read only the primary member and Slack enrollment. A broken forge reader
	// and a missing repository-specific review enrollment do not block Slack.
	p, cfg, err := rt.currentSlackRole(f, rec.Member)
	if err != nil {
		return false, err
	}
	s := rt.client(f.dir, p)
	source := rec.Delivery.Source.Slack
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: rec.Member, Source: rec.Delivery.Source}, Revision: rec.Delivery.Revision}
	thread := assignment.ThreadKey{Member: rec.Member, Workspace: source.Workspace, Channel: source.Channel, Root: source.RootTS}
	if rec.Reason == nativeThreadRoute {
		return rt.executeNativeThread(ctx, f, rec, ref, thread)
	}
	if rt.slackOnly == nil {
		return false, errSlackRoleProof
	}
	effect := slackRoleEffect(thread, ref)
	driver := rt.slackOnly
	lock, err := sessionLock(f.dir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	scope := reconstore.Scope{Members: []assignment.MemberKey{rec.Member}, Records: []reconstore.RecordKey{rec.Key(), effect.Key()}}
	state, versions, err := rt.owner.writer.Snapshot(ctx, scope)
	if err != nil {
		return false, err
	}
	prior, ok := state.Records[rec.Key()].Value.(reconstore.Recipient)
	if !ok || prior != rec {
		return false, reconstore.ErrConflict
	}
	if !memberFreeOfAssignmentAttempts(state, rec.Member, assignment.LaunchID{}) {
		return false, assignment.ErrHeld
	}
	for key, row := range state.Records {
		other, ok := row.Value.(reconstore.ThreadEffect)
		if ok && key != effect.Key() && other.Effect.Key.Thread.Member == rec.Member &&
			(other.Effect.State == assignment.EffectDispatched || other.Effect.State == assignment.EffectAmbiguous) {
			return false, assignment.ErrHeld
		}
	}
	if prior, ok := state.Records[effect.Key()].Value.(reconstore.ThreadEffect); ok &&
		(prior.Effect.State == assignment.EffectDispatched || prior.Effect.State == assignment.EffectAmbiguous) {
		receipt, err := driver.Recover(ctx, prior.Effect.Key.ID(), thread)
		if err != nil {
			return true, err
		}
		return true, rt.confirmSlackRole(ctx, state, versions, rec, prior, receipt)
	}
	if err := checkGenericThread(ctx, s, cfg, state, rec, f.dir); err != nil {
		return false, err
	}
	readAt := time.Now()
	live, err := s.reviewSlackRead(ctx, ref)
	if err != nil {
		return false, err
	}
	if live.Message == reconpolicy.Rejected || live.Membership == reconpolicy.Rejected || live.Addressed == reconpolicy.Rejected {
		return false, rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "slack-evidence-changed")
	}
	input, found, err := exactSlackInput(ctx, s, source.RootTS, source.MessageTS)
	if err != nil {
		return false, err
	}
	target, reason := slackAssociation(p, input)
	if !found || !addressed(input, p.Bot) || slackReviewEvent(rec.Member, slackSource(p, input)) != ref ||
		target.number != 0 || reason != "" || len(input.Text) > 8000 || sensitive.MatchString(input.Text) {
		return false, rt.owner.slackDisposition(ctx, rec, assignment.EventRejected, "slack-evidence-changed")
	}
	profile, err := driver.Attest(ctx, thread, ref)
	now := time.Now()
	if err != nil || profile.Thread != thread || profile.Source != ref || profile.Evidence == (assignment.Digest{}) ||
		!freshRoleRead(profile.ReadAt, now) {
		return false, errors.Join(errSlackRoleProof, err)
	}
	request := reconpolicy.Request{Assignment: reconpolicy.Assignment{
		Member: reconpolicy.MemberKey{Installation: rec.Member.Installation, Member: rec.Member.Member}, Action: reconpolicy.Conversation},
		Stage: reconpolicy.Release, Mode: reconpolicy.Bounded, Trigger: reconpolicy.SlackIntake, Source: live.Source, Now: now}
	_, decision := reconpolicy.Validate(rt.roleMemberPolicy(p, cfg, nil, reconpolicy.SlackSource{}), reconpolicy.RepoGrant{}, request,
		reconpolicy.Evidence{Slack: live, Execution: profile.Applied, ReadAt: readAt})
	if decision.Outcome != reconpolicy.Allowed {
		return false, fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	if state.Records[effect.Key()].Version == 0 {
		if err := rt.writeSlackRole(ctx, versions, effect, nil); err != nil {
			return false, err
		}
		state, versions, err = rt.owner.writer.Snapshot(ctx, scope)
		if err != nil {
			return false, err
		}
	}
	if state.Records[rec.Key()].Value != rec {
		return false, assignment.ErrHeld
	}
	start, cancel := context.WithDeadline(ctx, readAt.Add(launchWindow))
	defer cancel()
	gate, err := authorizationGate(start, f.dir)
	if err != nil {
		return false, err
	}
	defer gate.Close()
	current, currentConfig, err := rt.currentSlackRole(f, rec.Member)
	if err != nil || current != p || currentConfig.Since != cfg.Since || !slices.Equal(currentConfig.Senders, cfg.Senders) ||
		start.Err() != nil || slackRolePaused(f.dir) {
		return false, errors.Join(assignment.ErrHeld, err)
	}
	if err := checkGenericSource(f.dir, current, input.User, input.Ts); err != nil {
		return false, err
	}
	effect.Effect.State, effect.Effect.Proof = assignment.EffectDispatched, profile.Evidence
	if err := rt.writeSlackRole(start, versions, effect, nil); err != nil {
		return true, err
	}
	if start.Err() != nil {
		return true, assignment.ErrHeld
	}
	// There is no replay of a dispatched effect. A lost response is held
	// until the broker can correlate its start and read back its outcome.
	receipt, err := driver.Start(start, effect.Effect.Key.ID(), thread, input)
	_ = gate.Close()
	if err == nil && receipt.Outcome == (assignment.Digest{}) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	state, versions, err = rt.owner.writer.Snapshot(ctx, scope)
	if err != nil {
		return true, err
	}
	return true, rt.confirmSlackRole(ctx, state, versions, rec, effect, receipt)
}

func slackRoleEffect(thread assignment.ThreadKey, ref assignment.EventRef) reconstore.ThreadEffect {
	k := assignment.EffectKey{Thread: thread, Action: "slack-only-turn", Events: []assignment.EventRef{ref},
		Destination: assignment.Destination{Member: thread.Member, Provider: "slack", Target: thread.Root}}
	return reconstore.ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: ref,
		EffectIntent: assignment.EffectIntent{Key: k, Payload: reconciliationDigest("slack-only-input", fmt.Sprintf("%x", ref.ID()))}}}
}

func (rt *selectedRuntime) currentSlackRole(f *subscription, member assignment.MemberKey) (Policy, mentionConfig, error) {
	var p Policy
	if member != rt.owner.member(f.policy.Handle) || readPrivate(filepath.Join(f.dir, "policy.json"), &p) != nil ||
		!p.valid() || !p.GuestAPI || p.Handle != member.Member || !rt.config.Members[p.Handle].matches(p) {
		return p, mentionConfig{}, invalid
	}
	cfg, err := readMentionConfig(f.dir, p)
	return p, cfg, err
}

func (rt *selectedRuntime) confirmSlackRole(ctx context.Context, state reconstore.State, versions reconstore.VersionSet, rec reconstore.Recipient,
	effect reconstore.ThreadEffect, receipt selectedSlackReceipt) error {
	if receipt.ID != effect.Effect.Key.ID() || receipt.Thread != effect.Effect.Key.Thread ||
		receipt.Start == (assignment.Digest{}) || receipt.Outcome == (assignment.Digest{}) {
		return assignment.ErrHeld
	}
	effect.Effect.State, effect.Effect.Proof = assignment.EffectConfirmed, reconciliationDigest("slack-only-readback",
		fmt.Sprintf("%x", receipt.ID), fmt.Sprintf("%x", receipt.Start), fmt.Sprintf("%x", receipt.Outcome))
	var complete *reconstore.Recipient
	if current, ok := state.Records[rec.Key()].Value.(reconstore.Recipient); ok && current == rec {
		rec.State, rec.Reason, rec.Proof = assignment.EventDelivered, "", effect.Effect.Proof
		complete = &rec
	}
	return rt.writeSlackRole(ctx, versions, effect, complete)
}

func (rt *selectedRuntime) writeSlackRole(ctx context.Context, versions reconstore.VersionSet, effect reconstore.ThreadEffect, rec *reconstore.Recipient) error {
	k := effect.Key()
	delta := reconstore.Delta{Records: []reconstore.Row{{Value: effect, Version: versions.Records[k] + 1}}}
	if rec != nil {
		delta.Records = append(delta.Records, reconstore.Row{Value: *rec, Version: versions.Records[rec.Key()] + 1})
	}
	return rt.owner.write(ctx, reconciliationDigest("slack-only-effect", fmt.Sprintf("%x", k.ID), string(effect.Effect.State),
		fmt.Sprintf("%x", effect.Effect.Proof), fmt.Sprint(versions.Records[k])), reconstore.Expect{VersionSet: versions}, delta)
}

// An outcome reader positively associates a provider outcome with the owned
// runtime attempt. A native marker or same-actor same-head comment is only an
// observation when it cannot identify that attempt.
type selectedRoleTurn struct {
	Launch   assignment.LaunchID
	Native   string
	Key      assignment.AssignmentKey
	Revision assignment.Revision
	Turn     assignment.TurnState
	Evidence assignment.Digest
	ReadAt   time.Time
}

func (rt *selectedRuntime) verifyAdditionalRoleTurn(ctx context.Context, a assignment.Reservation, native string, turn assignment.TurnState, started time.Time) (assignment.Digest, error) {
	if roleAction(a.Assignment) == 0 || rt.additionalRoles.readTurn == nil {
		return assignment.Digest{}, nil
	}
	got, err := rt.additionalRoles.readTurn(ctx, a, native, turn, started)
	if err != nil {
		return assignment.Digest{}, err
	}
	if got.Launch != a.LaunchID() || got.Native != native || !sessionUUID.MatchString(native) || got.Key != a.Assignment ||
		got.Revision != a.Revision || got.Turn != turn || got.Evidence == (assignment.Digest{}) ||
		got.ReadAt.Before(started) || !freshRoleRead(got.ReadAt, time.Now()) {
		return assignment.Digest{}, assignment.ErrHeld
	}
	return reconciliationDigest("role-terminal-outcome", fmt.Sprintf("%x", got.Launch), got.Native, string(got.Turn),
		fmt.Sprintf("%x", got.Evidence)), nil
}

func slackRolePaused(dir string) bool {
	for _, name := range []string{"paused", "drain"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			return true
		}
	}
	return false
}
