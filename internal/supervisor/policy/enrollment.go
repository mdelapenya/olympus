// Package policy verifies enrolled authority and provider evidence for supervisor work.
// Callers supply fresh facts and private configuration. The package performs no IO.
package policy

import (
	"crypto/sha256"
	"encoding/json"
	"path"
	"regexp"
	"strings"
)

type Outcome string

const (
	Allowed Outcome = "allowed"
	Pending Outcome = "pending"
	Denied  Outcome = "denied"
)

type Reason string

const (
	MemberPolicyMissing          Reason = "member-policy-missing"
	MemberPolicyUnreadable       Reason = "member-policy-unreadable"
	MemberPolicyInvalid          Reason = "member-policy-invalid"
	MentionSinceMissing          Reason = "mention-since-missing"
	MentionSinceInvalid          Reason = "mention-since-invalid"
	MentionSinceBeforeEnrollment Reason = "mention-since-before-enrollment"
	RepoGrantMissing             Reason = "repo-grant-missing"
	RepoGrantUnreadable          Reason = "repo-grant-unreadable"
	RepoGrantInvalid             Reason = "repo-grant-invalid"
	GrantScopeMismatch           Reason = "grant-scope-mismatch"
	NativeEnrollmentMissing      Reason = "native-enrollment-missing"
	NativeEnrollmentMismatch     Reason = "native-enrollment-mismatch"
	SenderIneligible             Reason = "sender-ineligible"
	SecondaryAuthorIneligible    Reason = "secondary-author-ineligible"
	ReferenceIneligible          Reason = "reference-ineligible"
	ReferenceAmbiguous           Reason = "reference-ambiguous"
	ReferenceMismatch            Reason = "reference-mismatch"
	SlackEvidenceMissing         Reason = "slack-evidence-missing"
	SlackEvidenceChanged         Reason = "slack-evidence-changed"
	SlackIdentityMismatch        Reason = "slack-identity-mismatch"
	ClockUnavailable             Reason = "clock-unavailable"
	RequestTooOld                Reason = "request-too-old"
	ForgeEvidenceMissing         Reason = "forge-evidence-missing"
	ForgeIdentityMismatch        Reason = "forge-identity-mismatch"
	IssueUnavailable             Reason = "issue-unavailable"
	PullUnavailable              Reason = "pull-unavailable"
	IssueOwnerChanged            Reason = "issue-owner-changed"
	ReviewAssignmentChanged      Reason = "review-assignment-changed"
	RevisionMismatch             Reason = "revision-mismatch"
	ProposalUnavailable          Reason = "proposal-unavailable"
	ProposalChanged              Reason = "proposal-changed"
	CheckoutUnavailable          Reason = "checkout-unavailable"
	CheckoutMismatch             Reason = "checkout-mismatch"
	IsolationUnavailable         Reason = "isolation-unavailable"
	IsolationMismatch            Reason = "isolation-mismatch"
	ManagedEvidenceMissing       Reason = "managed-evidence-missing"
	ManagedEvidenceRejected      Reason = "managed-evidence-rejected"
)

type RetryScope string

const (
	RetryEnrollment RetryScope = "enrollment"
	RetrySlack      RetryScope = "slack"
	RetryForge      RetryScope = "forge"
	RetryClock      RetryScope = "slack-clock"
	RetryCheckout   RetryScope = "checkout"
	RetryExecution  RetryScope = "execution"
)

type Decision struct {
	Outcome Outcome
	Reason  Reason
	Retry   RetryScope
}

func allowed() Decision                                { return Decision{Outcome: Allowed} }
func pending(reason Reason, scope RetryScope) Decision { return Decision{Pending, reason, scope} }
func denied(reason Reason) Decision                    { return Decision{Outcome: Denied, Reason: reason} }

type FactState uint8

const (
	Unknown FactState = iota
	Verified
	Rejected
)

// PrivateInput states whether the adapter read a supported regular private file.
type PrivateInput uint8

const (
	PrivateMissing PrivateInput = iota
	PrivateUnavailable
	PrivateInvalid
	PrivateReady
)

type MemberKey struct{ Installation, Member string }

type SlackPrincipal struct{ Workspace, Bot string }

type MemberPin struct {
	Key       MemberKey
	Principal SlackPrincipal
	Channel   string
	Primary   RepoKey
}

type RepoKey struct {
	Host string
	ID   uint64
}

type RepoIdentity struct {
	Key      RepoKey
	FullName string
}

type ForgeIdentity struct {
	Login string
	ID    uint64
}

type ForgePrincipal struct {
	Actor             ForgeIdentity
	App, Installation uint64
}

type NativeBinding struct {
	Guest, Sandbox, Runtime string
}

type RosterAccess uint8

const (
	ConversationAccess RosterAccess = 1 << iota
	NativeAccess
	SourceAccess
)

type RosterEntry struct {
	Sender string
	Access RosterAccess
}

type AuthorBinding struct {
	Author ForgeIdentity
	Sender string
}

type MemberPolicyInput struct {
	Config          PrivateInput
	Pin             MemberPin
	Epoch           uint64
	Enrollment      Cutoff
	MentionSince    string
	EventSince      string
	RecoverEvent    SlackSource
	Chief, Operator string
	Peers           []AuthorBinding
	Roster          []RosterEntry // Legacy additional conversation senders receive ConversationAccess only.
	Native          NativeBinding
	ForgeActor      ForgeIdentity
	ForgeApp        uint64
}

type MemberPolicy struct {
	input          MemberPolicyInput
	roster         map[string]RosterAccess
	mention        Cutoff
	event          Cutoff
	revision       [32]byte
	reviewRevision [32]byte
	decision       Decision
}

var (
	localID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	workspaceID = regexp.MustCompile(`^T[A-Z0-9]+$`)
	channelID   = regexp.MustCompile(`^[CGD][A-Z0-9]+$`)
	slackUserID = regexp.MustCompile(`^[UWB][A-Z0-9]+$`)
	forgeLogin  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*(\[bot\])?$`)
	repoName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)
	utcStamp    = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|\+00:00)$`)
)

func (k MemberKey) valid() bool {
	return localID.MatchString(k.Installation) && localID.MatchString(k.Member)
}

func (p SlackPrincipal) valid() bool {
	return workspaceID.MatchString(p.Workspace) && slackUserID.MatchString(p.Bot)
}

func (r RepoKey) valid() bool {
	return r.Host == "github.com" && r.ID > 0
}

func (r RepoIdentity) valid() bool {
	return r.Key.valid() && repoName.MatchString(r.FullName) && path.Clean(r.FullName) == r.FullName
}

func (i ForgeIdentity) valid() bool { return forgeLogin.MatchString(i.Login) }
func (i ForgeIdentity) matches(observed ForgeIdentity) bool {
	return i.valid() && i.Login == observed.Login && (i.ID == 0 || i.ID == observed.ID)
}

func (p ForgePrincipal) valid() bool {
	return p.Actor.valid() && p.App > 0 && p.Installation > 0
}

func (p ForgePrincipal) matches(observed ForgePrincipal) bool {
	return p.valid() && p.Actor.matches(observed.Actor) && p.App == observed.App && p.Installation == observed.Installation
}

func (n NativeBinding) valid() bool {
	return localID.MatchString(n.Guest) && localID.MatchString(n.Sandbox) && (n.Runtime == "codex" || n.Runtime == "claude")
}

func (m MemberPolicy) currentDecision() Decision {
	if m.decision.Outcome == "" {
		return pending(MemberPolicyMissing, RetryEnrollment)
	}
	return m.decision
}

// LoadMemberPolicy validates primary Slack authorization independently of repository grants.
func LoadMemberPolicy(input MemberPolicyInput) (MemberPolicy, Decision) {
	member, decision := loadMember(input)
	member.decision = decision
	return member, decision
}

func loadMember(in MemberPolicyInput) (MemberPolicy, Decision) {
	switch in.Config {
	case PrivateMissing:
		return MemberPolicy{}, pending(MemberPolicyMissing, RetryEnrollment)
	case PrivateUnavailable:
		return MemberPolicy{}, pending(MemberPolicyUnreadable, RetryEnrollment)
	case PrivateReady:
	default:
		return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
	}
	pin := in.Pin
	if !pin.Key.valid() || !pin.Principal.valid() || !channelID.MatchString(pin.Channel) || !pin.Primary.valid() || in.Epoch == 0 ||
		!slackUserID.MatchString(in.Chief) || in.Chief == pin.Principal.Bot || in.Native != (NativeBinding{}) && !in.Native.valid() ||
		(in.ForgeActor != (ForgeIdentity{}) || in.ForgeApp != 0) && (!in.ForgeActor.valid() || in.ForgeApp == 0) {
		return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
	}
	if in.MentionSince == "" {
		return MemberPolicy{}, pending(MentionSinceMissing, RetryEnrollment)
	}
	mention, ok := legacyDirectCutoff(in.MentionSince)
	if !ok {
		return MemberPolicy{}, pending(MentionSinceInvalid, RetryEnrollment)
	}
	if decision := checkEnrollment(in.Enrollment, pin.Principal); decision.Outcome != Allowed {
		return MemberPolicy{}, decision
	}
	if mention.upper.Before(in.Enrollment.upper) {
		return MemberPolicy{}, pending(MentionSinceBeforeEnrollment, RetryEnrollment)
	}
	var event Cutoff
	if in.EventSince != "" {
		event, ok = legacyDirectCutoff(in.EventSince)
		if !ok || event.upper.Before(in.Enrollment.upper) {
			return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
		}
	}
	if in.RecoverEvent != (SlackSource{}) && (event.kind == 0 || !in.RecoverEvent.valid() ||
		in.RecoverEvent.Key.Workspace != pin.Principal.Workspace || in.RecoverEvent.Key.Channel != pin.Channel) {
		return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
	}
	const teamAccess = ConversationAccess | NativeAccess | SourceAccess
	roster := map[string]RosterAccess{in.Chief: teamAccess}
	peers, ok := authorMap(in.Peers, pin.Principal.Bot)
	if !ok {
		return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
	}
	for sender := range peers {
		roster[sender] = teamAccess
	}
	for _, entry := range in.Roster {
		if !slackUserID.MatchString(entry.Sender) || entry.Sender == pin.Principal.Bot ||
			entry.Access&ConversationAccess == 0 || entry.Access & ^teamAccess != 0 {
			return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
		}
		roster[entry.Sender] |= entry.Access
	}
	if in.Operator != "" && roster[in.Operator]&NativeAccess == 0 {
		return MemberPolicy{}, pending(MemberPolicyInvalid, RetryEnrollment)
	}
	fields := []any{pin, in.Epoch, in.Enrollment.inputDigest(), in.MentionSince, in.EventSince, in.RecoverEvent, in.Chief, in.Operator, in.Native, in.ForgeActor, in.ForgeApp}
	revision := fingerprint(append(fields, peers, roster)...)
	reviewRevision := fingerprint(fields...)
	in.Peers, in.Roster = nil, nil
	return MemberPolicy{input: in, roster: roster, mention: mention, event: event, revision: revision, reviewRevision: reviewRevision}, allowed()
}

func checkEnrollment(cutoff Cutoff, principal SlackPrincipal) Decision {
	switch cutoff.kind {
	case legacyInclusive, legacyDirect:
		return allowed()
	case verifiedSlack:
		if cutoff.principal == principal {
			return allowed()
		}
	}
	return pending(ClockUnavailable, RetryClock)
}

func (c Cutoff) inputDigest() [32]byte {
	return fingerprint(c.lower, c.upper, c.kind, c.principal, c.barrier, c.issuer, c.proof, c.profile)
}

func authorMap(entries []AuthorBinding, bot string) (map[string]ForgeIdentity, bool) {
	authors := make(map[string]ForgeIdentity)
	for _, entry := range entries {
		if !entry.Author.valid() || !slackUserID.MatchString(entry.Sender) || entry.Sender == bot {
			return nil, false
		}
		for sender, author := range authors {
			if sender == entry.Sender || strings.EqualFold(author.Login, entry.Author.Login) || author.ID != 0 && author.ID == entry.Author.ID {
				return nil, false
			}
		}
		authors[entry.Sender] = entry.Author
	}
	return authors, true
}

type PublicationScope uint8

const (
	Local PublicationScope = iota + 1
	Team
)

// RepoGrantInput grants one action in a repository independently of Slack intake.
// A secondary grant is restricted to native implementation review.
type RepoGrantInput struct {
	Config        PrivateInput
	Member        MemberKey
	Repo          RepoIdentity
	Action        Action
	Epoch         uint64
	Reader        ForgePrincipal
	Root, Branch  string
	Target, PRPin Subject
	Sender        string
	SourcePin     SlackSource
	HeadPin       string
	Enrollment    Cutoff
	LegacySince   string
	Native        NativeBinding
	Secondary     bool
	Authors       []AuthorBinding
	Scope         PublicationScope
	NeedsApproval bool
	AllowMerge    bool
}

type RepoGrant struct {
	input          RepoGrantInput
	floor          Cutoff
	authors        map[string]ForgeIdentity
	revision       [32]byte
	reviewRevision [32]byte
	decision       Decision
}

// LoadRepoGrant validates a private repository grant without consulting the primary roster.
func LoadRepoGrant(input RepoGrantInput) (RepoGrant, Decision) {
	grant, decision := loadGrant(input)
	grant.decision = decision
	return grant, decision
}

func loadGrant(in RepoGrantInput) (RepoGrant, Decision) {
	switch in.Config {
	case PrivateMissing:
		return RepoGrant{}, pending(RepoGrantMissing, RetryEnrollment)
	case PrivateUnavailable:
		return RepoGrant{}, pending(RepoGrantUnreadable, RetryEnrollment)
	case PrivateReady:
	default:
		return RepoGrant{}, pending(RepoGrantInvalid, RetryEnrollment)
	}
	if !in.Member.valid() || !in.Repo.valid() || !in.Action.forgeScoped() || in.Epoch == 0 || !in.Reader.valid() ||
		!path.IsAbs(in.Root) || path.Clean(in.Root) != in.Root || in.Root == "/" || strings.ContainsAny(in.Root, "\r\n\x00") || !validBranch(in.Branch) ||
		(in.Target == (Subject{}) && in.Action != ImplementationReviewer || in.Target != (Subject{}) && (!in.Target.valid() || in.Target.Repo != in.Repo.Key)) ||
		(in.Sender != "" && !slackUserID.MatchString(in.Sender)) ||
		(in.SourcePin != (SlackSource{}) && !in.SourcePin.valid()) ||
		(in.HeadPin != "" && (in.Action != ImplementationReviewer || !gitSHA.MatchString(in.HeadPin))) ||
		!in.validRolePins() || in.Scope != Local && in.Scope != Team || in.Native != (NativeBinding{}) && !in.Native.valid() ||
		in.NeedsApproval && in.Action != ImplementationAuthor ||
		in.Secondary && (in.Action != ImplementationReviewer || len(in.Authors) == 0 || !in.Native.valid()) {
		return RepoGrant{}, pending(RepoGrantInvalid, RetryEnrollment)
	}
	floor := in.Enrollment
	if in.LegacySince != "" {
		var ok bool
		floor, ok = legacyDirectCutoff(in.LegacySince)
		if !ok || in.Enrollment.kind != 0 {
			return RepoGrant{}, pending(RepoGrantInvalid, RetryEnrollment)
		}
	}
	if floor.kind != legacyDirect && floor.kind != verifiedSlack {
		return RepoGrant{}, pending(RepoGrantInvalid, RetryEnrollment)
	}
	authors, ok := authorMap(in.Authors, "")
	if !ok {
		return RepoGrant{}, pending(RepoGrantInvalid, RetryEnrollment)
	}
	in.Authors = nil
	return RepoGrant{input: in, floor: floor, authors: authors,
		revision: fingerprint(in, floor.inputDigest(), authors), reviewRevision: fingerprint(in, floor.inputDigest())}, allowed()
}

func fingerprint(fields ...any) [32]byte {
	data, err := json.Marshal(fields)
	if err != nil {
		// All input forms are closed, serializable configuration values.
		panic(err)
	}
	return sha256.Sum256(data)
}

func (in RepoGrantInput) validRolePins() bool {
	if in.Target != (Subject{}) {
		if _, decision := ResolveAction(in.Action, WorkReference{ResolvedReference, in.Target}); decision.Outcome != Allowed {
			return false
		}
	}
	if in.PRPin != (Subject{}) && (in.Action != ImplementationAuthor || !in.PRPin.valid() ||
		in.PRPin.Kind != PullRequest || in.PRPin.Repo != in.Repo.Key) {
		return false
	}
	return !in.AllowMerge || in.Action == ManagedLifecycle && in.Scope == Team
}
