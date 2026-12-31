package policy

import (
	"regexp"
	"strings"
	"time"
)

type Action uint8

const (
	Conversation Action = iota + 1
	NativeHandoff
	Investigation
	PlanAuthor
	PlanReviewer
	ImplementationAuthor
	ImplementationReviewer
	ManagedLifecycle
)

func (a Action) forgeScoped() bool { return a >= Investigation && a <= ManagedLifecycle }

type SubjectKind uint8

const (
	Issue SubjectKind = iota + 1
	PullRequest
)

type Subject struct {
	Repo   RepoKey
	Kind   SubjectKind
	Number uint64
}

func (s Subject) valid() bool {
	return s.Repo.valid() && (s.Kind == Issue || s.Kind == PullRequest) && s.Number > 0
}

type ReferenceState uint8

const (
	NoWorkReference ReferenceState = iota
	ResolvedReference
	IneligibleReference
	AmbiguousReference
)

type WorkReference struct {
	State  ReferenceState
	Target Subject
}

// ResolveAction validates role/target classification before any generic routing.
func ResolveAction(action Action, ref WorkReference) (Action, Decision) {
	switch ref.State {
	case IneligibleReference:
		return 0, denied(ReferenceIneligible)
	case AmbiguousReference:
		return 0, denied(ReferenceAmbiguous)
	}
	switch action {
	case Conversation, NativeHandoff:
		if ref.State == NoWorkReference && ref.Target == (Subject{}) {
			return action, allowed()
		}
	case Investigation:
		if ref.State == ResolvedReference && ref.Target.valid() {
			return action, allowed()
		}
	case PlanAuthor, PlanReviewer, ImplementationAuthor, ManagedLifecycle:
		if ref.State == ResolvedReference && ref.Target.valid() && ref.Target.Kind == Issue {
			return action, allowed()
		}
	case ImplementationReviewer:
		if ref.State == ResolvedReference && ref.Target.valid() && ref.Target.Kind == PullRequest {
			return action, allowed()
		}
	}
	return 0, denied(ReferenceMismatch)
}

type SlackKey struct {
	Workspace, Channel, RootTS, MessageTS string
}

type Digest [32]byte

type SlackSource struct {
	Key    SlackKey
	Actor  string
	Digest Digest
	EditTS string
}

func (s SlackSource) valid() bool {
	root, rootOK := ParseSlackStamp(s.Key.RootTS)
	message, messageOK := ParseSlackStamp(s.Key.MessageTS)
	if !rootOK || !messageOK || !workspaceID.MatchString(s.Key.Workspace) || !channelID.MatchString(s.Key.Channel) ||
		!slackUserID.MatchString(s.Actor) || s.Digest == (Digest{}) || message.instant().Before(root.instant()) {
		return false
	}
	if s.EditTS == "" {
		return true
	}
	edit, ok := ParseSlackStamp(s.EditTS)
	return ok && !edit.instant().Before(message.instant())
}

type SlackRead struct {
	Message, Membership, Addressed FactState
	Principal                      SlackPrincipal
	Source                         SlackSource
}

type RepoRead struct {
	State  FactState
	Repo   RepoIdentity
	Reader ForgePrincipal
}

type BranchRead struct {
	State            FactState
	Repo             RepoKey
	Branch, Revision string
}

type IssueRead struct {
	State          FactState
	Subject        Subject
	Open           bool
	Owner          ForgeIdentity
	ExclusiveOwner bool
}

type PullRead struct {
	State              FactState
	Subject, LinkedTo  Subject
	Open               bool
	Author             ForgeIdentity
	Head               string
	HeadRepository     RepoKey
	HeadBranch         string
	ReviewerAssigned   FactState
	UniqueIssueBinding FactState
	Reviewer           ForgeIdentity
}

// SameRepositoryHeadRef supplies destination context for a native review.
// The team's existing credential and branch policy determine publication access.
func (p PullRead) SameRepositoryHeadRef() string {
	if p.State != Verified || !p.Subject.valid() || p.Subject.Kind != PullRequest ||
		p.HeadRepository != p.Subject.Repo || !gitSHA.MatchString(p.Head) || !validBranch(p.HeadBranch) {
		return ""
	}
	for _, part := range strings.Split(p.HeadBranch, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return ""
		}
	}
	return "refs/heads/" + p.HeadBranch
}

type ProposalRead struct {
	State               FactState
	Issue               Subject
	Base                string
	Digest              Digest
	Author              ForgeIdentity
	Reviewer            ForgeIdentity
	TurnChain, Approval FactState
}

type CheckoutRead struct {
	State    FactState
	Repo     RepoKey
	Root     string
	Branch   string
	Revision string
}

type NativeRead struct {
	State   FactState
	Binding NativeBinding
}

type Capability uint16

const (
	ReadSlack Capability = 1 << iota
	ReplySlack
	ReadRepository
	WriteCheckout
	PublishIssue
	PublishReview
	PublishCode
	MergePull
)

type TeamReleaseKind uint8

const (
	TeamIssueAuthor TeamReleaseKind = iota + 1
	TeamPlanAuthor
	TeamPlanReviewer
	TeamThread
)

type TeamReleaseRead struct {
	Kind  TeamReleaseKind
	State FactState
}

type ExecutionRead struct {
	State        FactState
	Capabilities Capability
}

type ManagedRead struct {
	Issue                                    Subject
	OptIn, HumanAuthorization, Lease, Budget FactState
	IndependentApproval, MergePolicy         FactState
	ApprovedHead                             string
}

type ForgeObjectKind uint8

const (
	IssueComment ForgeObjectKind = iota + 1
	Review
	InlineReviewReply
)

type ForgeSource struct {
	Kind     ForgeObjectKind
	Subject  Subject
	ObjectID uint64
	Digest   Digest
	Head     string
}

type ForgeEventRead struct {
	State  FactState
	Source ForgeSource
}

// Evidence contains independently observed facts for one decision.
type Evidence struct {
	Slack     SlackRead
	Repo      RepoRead
	Base      BranchRead
	Issue     IssueRead
	Operator  OperatorRead
	Pull      PullRead
	Proposal  ProposalRead
	Checkout  CheckoutRead
	Native    NativeRead
	Execution ExecutionRead
	// TeamReview is observed through the enrolled native boundary. It
	// conveys no claim about the guest's effective capability mask.
	TeamReview  FactState
	TeamRelease TeamReleaseRead
	Managed     ManagedRead
	ForgeEvent  ForgeEventRead
	ReadAt      time.Time
}

// Assignment names the exact role and target for a particular recipient.
type Assignment struct {
	Member MemberKey
	Action Action
	Target Subject
}

// OperatorGrant is a private authorization for one identified Slack request.
// Its header digest must also appear in the freshly verified provider evidence.
type OperatorGrant struct {
	Assignment Assignment
	Source     SlackSource
	Header     Digest
}

type OperatorRead struct {
	State      FactState
	Assignment Assignment
	Source     SlackSource
	Header     Digest
}

type Retirement struct {
	Assignment Assignment
	Barrier    string
	Cutoff     Cutoff
}

type Trigger uint8

const (
	SlackIntake Trigger = iota + 1
	DirectEvent
	ReviewAlert
	ForgeWake
	LinkedPlan
	ManagedIssue
)

type Stage uint8

const (
	Intake Stage = iota + 1
	Release
)

type Mode uint8

const (
	Bounded Mode = iota + 1
	Native
	Managed
)

// Request binds trusted private pins and the source expected for one action.
type Request struct {
	Assignment
	Reference     WorkReference
	Stage         Stage
	Mode          Mode
	Trigger       Trigger
	Source        SlackSource
	SourcePin     SlackSource
	Event         ForgeSource
	Retirement    *Retirement
	Delegation    *OperatorGrant
	Branch        string
	Base          string
	Head          string
	AcceptedGrant Digest
	BoundPR       Subject
	Proposal      Digest
	ReviewerPin   ForgeIdentity
	Now           time.Time
}

// Authorization is the successful proof for one exact source and current grant.
type Authorization struct {
	assignment   Assignment
	source       SlackSource
	grant        Digest
	capabilities Capability
	expires      time.Time
	teamReview   bool
	teamRelease  TeamReleaseKind
	scope        PublicationScope
}

func (a Authorization) Assignment() Assignment       { return a.assignment }
func (a Authorization) Source() SlackSource          { return a.source }
func (a Authorization) GrantRevision() Digest        { return a.grant }
func (a Authorization) Capabilities() Capability     { return a.capabilities }
func (a Authorization) ExpiresAt() time.Time         { return a.expires }
func (a Authorization) NativeTeamReview() bool       { return a.teamReview }
func (a Authorization) TeamRelease() TeamReleaseKind { return a.teamRelease }
func (a Authorization) Scope() PublicationScope      { return a.scope }

var gitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validBranch(branch string) bool {
	return branch != "" && branch != "@" && !strings.HasPrefix(branch, "-") &&
		!strings.ContainsAny(branch, " ~^:?*[\\\x00\r\n\t") && !strings.Contains(branch, "..") &&
		!strings.Contains(branch, "@{") && !strings.HasPrefix(branch, "/") &&
		!strings.HasSuffix(branch, "/") && !strings.HasSuffix(branch, ".") &&
		!strings.Contains(branch, "//")
}

// Validate applies the same enrollment and source checks at intake and release.
// Release also requires recent evidence from the applicable execution boundary.
func Validate(member MemberPolicy, grant RepoGrant, req Request, evidence Evidence) (Authorization, Decision) {
	if decision := member.currentDecision(); decision.Outcome != Allowed {
		return Authorization{}, decision
	}
	if _, decision := ResolveAction(req.Action, req.Reference); decision.Outcome != Allowed {
		return Authorization{}, decision
	}
	if req.Member != member.input.Pin.Key || req.Reference.Target != req.Target || !req.validMode() {
		return Authorization{}, denied(GrantScopeMismatch)
	}
	if decision := member.validateSource(req, evidence.Slack); decision.Outcome != Allowed {
		return Authorization{}, decision
	}
	if decision := member.validateNative(grant, req, evidence.Native); decision.Outcome != Allowed {
		return Authorization{}, decision
	}

	grantRevision := Digest(member.revision)
	if req.Action.forgeScoped() {
		if decision := member.validateForge(grant, req, evidence); decision.Outcome != Allowed {
			return Authorization{}, decision
		}
		grantRevision = member.grantRevision(grant, req, evidence.Pull.Author)
	}

	caps := req.capabilities(grant.input)
	var expires time.Time
	var teamReview bool
	var teamRelease TeamReleaseKind
	if req.Stage == Release {
		if req.Now.IsZero() || evidence.ReadAt.IsZero() || req.Now.Before(evidence.ReadAt) ||
			req.Now.Sub(evidence.ReadAt) >= 5*time.Second {
			return Authorization{}, pending(IsolationUnavailable, RetryExecution)
		}
		switch {
		case evidence.TeamReview != Unknown:
			if evidence.TeamReview != Verified || req.Mode != Native || req.Action != ImplementationReviewer ||
				grant.input.Scope != Team || evidence.Execution != (ExecutionRead{}) || evidence.TeamRelease != (TeamReleaseRead{}) {
				return Authorization{}, denied(IsolationMismatch)
			}
			teamReview = true
			caps = 0
		case evidence.TeamRelease != (TeamReleaseRead{}):
			if evidence.TeamRelease.State != Verified || req.Mode != Native || evidence.Execution != (ExecutionRead{}) ||
				!validTeamRelease(evidence.TeamRelease.Kind, req, grant) {
				return Authorization{}, denied(IsolationMismatch)
			}
			teamRelease = evidence.TeamRelease.Kind
			caps = 0
		case evidence.Execution.State == Unknown:
			return Authorization{}, pending(IsolationUnavailable, RetryExecution)
		case evidence.Execution.State != Verified || evidence.Execution.Capabilities != caps:
			return Authorization{}, denied(IsolationMismatch)
		}
		expires = evidence.ReadAt.Add(5 * time.Second)
	}
	return Authorization{req.Assignment, req.Source, grantRevision, caps, expires, teamReview, teamRelease, grant.input.Scope}, allowed()
}

func validTeamRelease(kind TeamReleaseKind, req Request, grant RepoGrant) bool {
	if kind == TeamThread {
		return req.Action == NativeHandoff && req.Trigger == DirectEvent && grant.decision.Outcome == ""
	}
	if grant.input.Scope != Team || grant.input.Secondary {
		return false
	}
	switch kind {
	case TeamIssueAuthor:
		return req.Action == ImplementationAuthor && (req.Trigger == SlackIntake || req.Trigger == LinkedPlan)
	case TeamPlanAuthor:
		return req.Action == PlanAuthor && req.Trigger == SlackIntake
	case TeamPlanReviewer:
		return req.Action == PlanReviewer && req.Trigger == SlackIntake
	default:
		return false
	}
}

func (r Request) validMode() bool {
	if (r.Stage != Intake && r.Stage != Release) || r.Mode < Bounded || r.Mode > Managed ||
		(r.Mode == Managed) != (r.Action == ManagedLifecycle) || (r.Trigger == ManagedIssue) != (r.Mode == Managed) ||
		r.Action == NativeHandoff && r.Mode != Native || r.Action == Conversation && r.Mode != Bounded {
		return false
	}
	switch r.Trigger {
	case SlackIntake:
		return true
	case DirectEvent:
		return r.Action == NativeHandoff
	case ReviewAlert:
		return r.Action == ImplementationReviewer && r.Mode == Native
	case ForgeWake:
		return r.Action == ImplementationAuthor || r.Action == ImplementationReviewer
	case LinkedPlan:
		return r.Action == ImplementationAuthor && r.Proposal != (Digest{})
	case ManagedIssue:
		return r.Action == ManagedLifecycle && r.Source == (SlackSource{})
	default:
		return false
	}
}

func (m MemberPolicy) validateSource(req Request, live SlackRead) Decision {
	if req.Trigger == ManagedIssue {
		if req.Retirement != nil || req.SourcePin != (SlackSource{}) || req.Delegation != nil {
			return denied(GrantScopeMismatch)
		}
		return allowed()
	}
	pin := m.input.Pin
	source := req.Source
	if !source.valid() || source.Key.Workspace != pin.Principal.Workspace || source.Key.Channel != pin.Channel ||
		source.Actor == pin.Principal.Bot {
		return denied(SlackIdentityMismatch)
	}
	access := ConversationAccess
	if req.Mode == Native {
		access |= NativeAccess
	}
	if req.Action.forgeScoped() {
		access |= SourceAccess
	}
	if m.roster[source.Actor]&access != access {
		return denied(SenderIneligible)
	}
	if live.Message == Rejected || live.Membership == Rejected || live.Addressed == Rejected {
		return denied(SlackEvidenceChanged)
	}
	if live.Message != Verified || live.Membership != Verified || live.Addressed != Verified {
		return pending(SlackEvidenceMissing, RetrySlack)
	}
	if live.Principal != pin.Principal {
		return denied(SlackIdentityMismatch)
	}
	if live.Source != source || req.SourcePin != (SlackSource{}) && req.SourcePin != source {
		return denied(SlackEvidenceChanged)
	}
	stamp, _ := ParseSlackStamp(source.Key.MessageTS)
	if !m.input.Enrollment.admits(stamp) || !m.mention.admits(stamp) {
		return denied(RequestTooOld)
	}
	if req.Trigger == DirectEvent || req.Trigger == ReviewAlert {
		if m.event.kind == 0 {
			return pending(MemberPolicyInvalid, RetryEnrollment)
		}
		if !m.event.admits(stamp) && m.input.RecoverEvent != source {
			return denied(RequestTooOld)
		}
	}
	if barrier := req.Retirement; barrier != nil {
		if barrier.Assignment != req.Assignment || barrier.Barrier == "" ||
			barrier.Cutoff.kind != verifiedSlack || barrier.Cutoff.principal != pin.Principal ||
			barrier.Barrier != barrier.Cutoff.barrier {
			return pending(ClockUnavailable, RetryClock)
		}
		if !barrier.Cutoff.admits(stamp) {
			return denied(RequestTooOld)
		}
	}
	return allowed()
}

func (m MemberPolicy) validateNative(grant RepoGrant, req Request, live NativeRead) Decision {
	if req.Mode != Native {
		return allowed()
	}
	binding := m.input.Native
	if !binding.valid() {
		return pending(NativeEnrollmentMissing, RetryEnrollment)
	}
	if req.Action.forgeScoped() {
		if grant.decision.Outcome == "" {
			return pending(RepoGrantMissing, RetryEnrollment)
		}
		if grant.decision.Outcome != Allowed {
			return grant.decision
		}
		if grant.input.Native != binding {
			return denied(NativeEnrollmentMismatch)
		}
	}
	if live.State == Rejected || live.State == Verified && live.Binding != binding {
		return denied(NativeEnrollmentMismatch)
	}
	if req.Stage == Release && live.State != Verified {
		return pending(NativeEnrollmentMissing, RetryExecution)
	}
	return allowed()
}

func (r Request) capabilities(grant RepoGrantInput) Capability {
	// Native authors and reviewers receive only the publication rights in their current grant.
	caps := ReadSlack | ReplySlack
	switch r.Action {
	case Investigation, PlanAuthor, PlanReviewer, ImplementationAuthor, ImplementationReviewer, ManagedLifecycle:
		caps |= ReadRepository
	}
	if r.Action == ImplementationAuthor || r.Action == ManagedLifecycle {
		caps |= WriteCheckout
	}
	if grant.Scope == Team {
		switch r.Action {
		case PlanAuthor, PlanReviewer:
			caps |= PublishIssue
		case ImplementationAuthor:
			caps |= PublishIssue | PublishCode
		case ImplementationReviewer:
			caps |= PublishReview
		case ManagedLifecycle:
			caps |= PublishIssue | PublishReview | PublishCode
			if grant.AllowMerge {
				caps |= MergePull
			}
		}
	}
	return caps
}

func (m MemberPolicy) validateForge(grant RepoGrant, req Request, live Evidence) Decision {
	if grant.decision.Outcome == "" {
		return pending(RepoGrantMissing, RetryEnrollment)
	}
	if grant.decision.Outcome != Allowed {
		return grant.decision
	}
	g := grant.input
	if !m.input.ForgeActor.valid() || m.input.ForgeApp == 0 {
		return pending(MemberPolicyInvalid, RetryEnrollment)
	}
	if !m.input.ForgeActor.matches(g.Reader.Actor) || m.input.ForgeApp != g.Reader.App {
		return denied(ForgeIdentityMismatch)
	}
	if g.Member != req.Member || g.Repo.Key != req.Target.Repo || g.Action != req.Action ||
		g.Target != (Subject{}) && g.Target != req.Target ||
		g.Secondary != (g.Repo.Key != m.input.Pin.Primary) ||
		g.Secondary && (req.Mode != Native || req.Trigger == ReviewAlert || req.Delegation != nil) ||
		g.Native.valid() != (req.Mode == Native) {
		return denied(GrantScopeMismatch)
	}
	if g.SourcePin != (SlackSource{}) && g.SourcePin != req.Source {
		return denied(SlackEvidenceChanged)
	}
	if decision := checkEnrollment(grant.floor, m.input.Pin.Principal); decision.Outcome != Allowed {
		return decision
	}
	if grant.floor.upper.Before(m.input.Enrollment.upper) {
		return pending(RepoGrantInvalid, RetryEnrollment)
	}
	if req.Trigger != ManagedIssue {
		stamp, _ := ParseSlackStamp(req.Source.Key.MessageTS)
		if !grant.floor.admits(stamp) {
			return denied(RequestTooOld)
		}
	}
	if live.Repo.State == Rejected || live.Repo.State == Verified &&
		(live.Repo.Repo != g.Repo || !g.Reader.matches(live.Repo.Reader)) {
		return denied(ForgeIdentityMismatch)
	}
	if live.Repo.State != Verified {
		return pending(ForgeEvidenceMissing, RetryForge)
	}
	if req.Branch != g.Branch || !gitSHA.MatchString(req.Base) {
		return denied(RevisionMismatch)
	}
	if req.Action != ImplementationReviewer {
		if live.Base.State == Unknown {
			return pending(ForgeEvidenceMissing, RetryForge)
		}
		if live.Base.State != Verified || live.Base.Repo != g.Repo.Key ||
			live.Base.Branch != req.Branch || live.Base.Revision != req.Base {
			return denied(RevisionMismatch)
		}
	}
	operator, decision := m.checkOperator(req, live.Operator)
	if decision.Outcome != Allowed {
		return decision
	}
	if g.Sender != "" && g.Sender != req.Source.Actor && !operator {
		return denied(SenderIneligible)
	}
	if req.Trigger == ForgeWake || req.Trigger == LinkedPlan || req.Action == Investigation && req.Event != (ForgeSource{}) {
		if decision := checkForgeEvent(req, live.ForgeEvent); decision.Outcome != Allowed {
			return decision
		}
	}
	revision, decision := m.checkRole(grant, req, live, operator)
	if decision.Outcome != Allowed {
		return decision
	}
	if req.Stage == Release && (req.Action == Investigation || req.Action >= ImplementationAuthor || live.TeamRelease.Kind == TeamPlanAuthor || live.TeamRelease.Kind == TeamPlanReviewer) {
		return checkCheckout(g, revision, live.Checkout)
	}
	return allowed()
}

func (m MemberPolicy) checkOperator(req Request, live OperatorRead) (bool, Decision) {
	delegation := req.Delegation
	if delegation == nil {
		return false, allowed()
	}
	if m.input.Operator != req.Source.Actor || delegation.Assignment != req.Assignment ||
		delegation.Source != req.Source || delegation.Header == (Digest{}) {
		return false, denied(SenderIneligible)
	}
	if live.State == Unknown {
		return false, pending(ForgeEvidenceMissing, RetryForge)
	}
	if live.State != Verified || live.Assignment != req.Assignment ||
		live.Source != req.Source || live.Header != delegation.Header {
		return false, denied(SenderIneligible)
	}
	return true, allowed()
}

func checkForgeEvent(req Request, live ForgeEventRead) Decision {
	subject := req.Target
	if req.Action == ImplementationAuthor && req.BoundPR != (Subject{}) && req.Trigger != LinkedPlan {
		subject = req.BoundPR
	}
	if req.Event.Subject != subject || req.Event.Kind < IssueComment || req.Event.Kind > InlineReviewReply ||
		subject.Kind == Issue && req.Event.Kind != IssueComment || req.Event.ObjectID == 0 || req.Event.Digest == (Digest{}) ||
		subject.Kind == PullRequest && req.Event.Head != req.Head {
		return denied(RevisionMismatch)
	}
	if live.State == Unknown {
		return pending(ForgeEvidenceMissing, RetryForge)
	}
	if live.State != Verified || live.Source != req.Event {
		return denied(RevisionMismatch)
	}
	return allowed()
}

func (m MemberPolicy) checkRole(grant RepoGrant, req Request, live Evidence, operator bool) (string, Decision) {
	g := grant.input
	actor := live.Repo.Reader.Actor
	if req.Action == ImplementationReviewer {
		return req.Head, m.checkReviewer(grant, req, live.Pull, actor, operator)
	}
	if req.Target.Kind == Issue {
		if decision := checkIssue(req, live.Issue); decision.Outcome != Allowed {
			return "", decision
		}
	} else if decision := checkPull(req.Target, live.Pull, false); decision.Outcome != Allowed {
		return "", decision
	}

	switch req.Action {
	case PlanAuthor, ImplementationAuthor:
		if !live.Issue.Owner.matches(actor) || !live.Issue.ExclusiveOwner {
			return "", denied(IssueOwnerChanged)
		}
		if g.Sender == "" && !operator {
			return "", denied(SenderIneligible)
		}
	case PlanReviewer:
		if decision := checkPlan(req, live.Proposal, actor, false); decision.Outcome != Allowed {
			return "", decision
		}
		if !operator && !grant.authors[req.Source.Actor].matches(live.Proposal.Author) {
			return "", denied(SenderIneligible)
		}
	case ManagedLifecycle:
		if decision := checkManaged(req, g.AllowMerge, live.Managed); decision.Outcome != Allowed {
			return "", decision
		}
	}
	if req.Action == ManagedLifecycle && g.AllowMerge {
		return req.Head, allowed()
	}
	if req.Action != ImplementationAuthor {
		return req.Base, allowed()
	}
	if g.NeedsApproval || req.Trigger == LinkedPlan {
		if decision := checkPlan(req, live.Proposal, actor, true); decision.Outcome != Allowed {
			return "", decision
		}
	}
	if g.PRPin != (Subject{}) && g.PRPin != req.BoundPR {
		return "", denied(GrantScopeMismatch)
	}
	if req.BoundPR != (Subject{}) {
		if req.BoundPR.Kind != PullRequest || req.BoundPR.Repo != req.Target.Repo {
			return "", denied(GrantScopeMismatch)
		}
		if decision := checkPull(req.BoundPR, live.Pull, true); decision.Outcome != Allowed {
			return "", decision
		}
		if !live.Pull.Author.matches(actor) || live.Pull.LinkedTo != req.Target {
			return "", denied(GrantScopeMismatch)
		}
		if !gitSHA.MatchString(req.Head) || live.Pull.Head != req.Head {
			return "", denied(RevisionMismatch)
		}
		if g.PRPin == (Subject{}) && live.Pull.UniqueIssueBinding != Verified {
			return "", pending(ForgeEvidenceMissing, RetryForge)
		}
		return req.Head, allowed()
	}
	if req.Head != "" {
		return "", denied(RevisionMismatch)
	}
	return req.Base, allowed()
}

func checkIssue(req Request, issue IssueRead) Decision {
	if issue.State == Unknown {
		return pending(ForgeEvidenceMissing, RetryForge)
	}
	if issue.State != Verified || issue.Subject != req.Target || !issue.Open && req.Action != Investigation {
		return denied(IssueUnavailable)
	}
	return allowed()
}

func checkPull(subject Subject, pull PullRead, open bool) Decision {
	if pull.State == Unknown {
		return pending(ForgeEvidenceMissing, RetryForge)
	}
	if pull.State != Verified || pull.Subject != subject || open && !pull.Open {
		return denied(PullUnavailable)
	}
	return allowed()
}

func (m MemberPolicy) checkReviewer(grant RepoGrant, req Request, pull PullRead, reader ForgeIdentity, operator bool) Decision {
	if decision := checkPull(req.Target, pull, true); decision.Outcome != Allowed {
		return decision
	}
	if pull.ReviewerAssigned == Unknown {
		return pending(ForgeEvidenceMissing, RetryForge)
	}
	if pull.ReviewerAssigned != Verified || !pull.Reviewer.matches(reader) ||
		!pull.Author.valid() || sameForgeIdentity(pull.Author, reader) {
		return denied(ReviewAssignmentChanged)
	}
	if operator && grant.authorBinding(pull.Author) == (AuthorBinding{}) {
		return denied(SenderIneligible)
	}
	if !operator && !grant.authors[req.Source.Actor].matches(pull.Author) {
		if grant.input.Secondary {
			return denied(SecondaryAuthorIneligible)
		}
		return denied(SenderIneligible)
	}
	if !gitSHA.MatchString(req.Head) || pull.Head != req.Head ||
		grant.input.HeadPin != "" && grant.input.HeadPin != req.Head &&
			req.AcceptedGrant != m.grantRevision(grant, req, pull.Author) {
		return denied(RevisionMismatch)
	}
	return allowed()
}

func (m MemberPolicy) grantRevision(grant RepoGrant, req Request, author ForgeIdentity) Digest {
	legacy := Digest(fingerprint(m.revision, grant.revision))
	if req.Action != ImplementationReviewer || req.Mode != Native {
		return legacy
	}
	current := Digest(fingerprint(m.reviewRevision, grant.reviewRevision, grant.authorBinding(author)))
	if req.Delegation != nil {
		return fingerprint(current, req.Delegation.Header)
	}
	// Previously accepted reviews can keep an exact legacy fingerprint
	// when all of the policy inputs used to issue it still agree.
	if req.AcceptedGrant == legacy {
		return legacy
	}
	return current
}

func (g RepoGrant) authorBinding(observed ForgeIdentity) AuthorBinding {
	for sender, actor := range g.authors {
		if actor.matches(observed) {
			return AuthorBinding{Author: actor, Sender: sender}
		}
	}
	return AuthorBinding{}
}

func sameForgeIdentity(a, b ForgeIdentity) bool {
	return strings.EqualFold(a.Login, b.Login) || a.ID > 0 && a.ID == b.ID
}

func checkPlan(req Request, plan ProposalRead, reader ForgeIdentity, approval bool) Decision {
	if plan.State == Unknown || plan.TurnChain == Unknown || approval && plan.Approval == Unknown {
		return pending(ProposalUnavailable, RetryForge)
	}
	if plan.State != Verified || plan.TurnChain != Verified || plan.Issue != req.Target ||
		plan.Base != req.Base || plan.Digest != req.Proposal || req.Proposal == (Digest{}) ||
		!plan.Author.valid() || !plan.Reviewer.valid() || sameForgeIdentity(plan.Author, plan.Reviewer) ||
		approval && (!plan.Author.matches(reader) || !req.ReviewerPin.matches(plan.Reviewer) || plan.Approval != Verified) ||
		!approval && !plan.Reviewer.matches(reader) {
		return denied(ProposalChanged)
	}
	return allowed()
}

func checkCheckout(g RepoGrantInput, revision string, tree CheckoutRead) Decision {
	if tree.State == Unknown {
		return pending(CheckoutUnavailable, RetryCheckout)
	}
	if tree.State != Verified || tree.Repo != g.Repo.Key || tree.Root != g.Root ||
		tree.Branch != g.Branch || tree.Revision != revision {
		return denied(CheckoutMismatch)
	}
	return allowed()
}

func checkManaged(req Request, merge bool, managed ManagedRead) Decision {
	if managed.Issue != req.Target {
		return denied(ManagedEvidenceRejected)
	}
	checks := []FactState{managed.OptIn, managed.HumanAuthorization, managed.Lease, managed.Budget}
	if merge {
		if !gitSHA.MatchString(req.Head) || managed.ApprovedHead != req.Head {
			return denied(ManagedEvidenceRejected)
		}
		checks = append(checks, managed.IndependentApproval, managed.MergePolicy)
	}
	for _, check := range checks {
		if check == Unknown {
			return pending(ManagedEvidenceMissing, RetryForge)
		}
		if check != Verified {
			return denied(ManagedEvidenceRejected)
		}
	}
	return allowed()
}
