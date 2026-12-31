package policy

import (
	"strings"
	"testing"
	"time"
)

type fixture struct {
	member  MemberPolicyInput
	grant   RepoGrantInput
	request Request
	live    Evidence
}

func reviewFixture(t *testing.T) fixture {
	t.Helper()
	floor, ok := LegacyEnrollmentCutoff("1970-01-01T00:00:10Z")
	if !ok {
		t.Fatal("invalid fixture floor")
	}
	member := MemberKey{"test-install", "test-member"}
	slack := SlackPrincipal{"TTEST", "UBOT"}
	primary := RepoKey{"github.com", 101}
	repo := RepoIdentity{RepoKey{"github.com", 102}, "example/secondary"}
	native := NativeBinding{"guest", "sandbox", "codex"}
	reader := ForgePrincipal{ForgeIdentity{"reviewer", 2}, 10, 11}
	author := AuthorBinding{ForgeIdentity{"author", 3}, "UAUTHOR"}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := Subject{repo.Key, PullRequest, 7}
	source := SlackSource{Key: SlackKey{slack.Workspace, "CTEST", "10.1", "12.3"}, Actor: author.Sender, Digest: Digest{1}}
	now := time.Unix(20, 0)
	return fixture{
		member: MemberPolicyInput{Config: PrivateReady, Pin: MemberPin{member, slack, "CTEST", primary},
			Epoch: 1, Enrollment: floor, MentionSince: "10.1", Chief: "UCHIEF", Peers: []AuthorBinding{author}, Native: native,
			ForgeActor: reader.Actor, ForgeApp: reader.App},
		grant: RepoGrantInput{Config: PrivateReady, Member: member, Repo: repo, Action: ImplementationReviewer,
			Epoch: 1, Reader: reader, Root: "/reviews/secondary", Branch: "main", LegacySince: "10.2", Native: native,
			Secondary: true, Authors: []AuthorBinding{author}, Scope: Team},
		request: Request{Assignment: Assignment{member, ImplementationReviewer, target},
			Reference: WorkReference{ResolvedReference, target}, Stage: Release, Mode: Native,
			Trigger: SlackIntake, Source: source, Branch: "main", Base: base, Head: head, Now: now},
		live: Evidence{
			Slack: SlackRead{Message: Verified, Membership: Verified, Addressed: Verified, Principal: slack, Source: source},
			Repo:  RepoRead{Verified, repo, reader},
			Pull: PullRead{State: Verified, Subject: target, Open: true, Author: author.Author, Head: head,
				ReviewerAssigned: Verified, Reviewer: reader.Actor},
			Checkout:  CheckoutRead{Verified, repo.Key, "/reviews/secondary", "main", head},
			Native:    NativeRead{Verified, native},
			Execution: ExecutionRead{Verified, ReadSlack | ReplySlack | ReadRepository | PublishReview},
			ReadAt:    now.Add(-time.Second),
		},
	}
}

func (f fixture) validate() (Authorization, Decision) {
	member, _ := LoadMemberPolicy(f.member)
	grant, _ := LoadRepoGrant(f.grant)
	return Validate(member, grant, f.request, f.live)
}

func TestNativeTeamReviewUsesEnrolledBoundary(t *testing.T) {
	tests := []struct {
		name string
		edit func(*fixture)
		want Decision
	}{
		{"secondary team review", func(*fixture) {}, allowed()},
		{"no substitution for a local review", func(f *fixture) { f.grant.Scope = Local }, denied(IsolationMismatch)},
		{"no substitution for bounded review", func(f *fixture) {
			f.member.Pin.Primary, f.grant.Secondary = f.grant.Repo.Key, false
			f.request.Mode, f.grant.Native = Bounded, NativeBinding{}
		}, denied(IsolationMismatch)},
		{"no substitution for plan or author", func(f *fixture) { f.request.Action = PlanAuthor }, denied(ReferenceMismatch)},
		{"no simultaneous isolation proof", func(f *fixture) {
			f.live.Execution.State = Verified
		}, denied(IsolationMismatch)},
		{"fresh inventory required", func(f *fixture) { f.live.Native.State = Unknown }, pending(NativeEnrollmentMissing, RetryExecution)},
		{"fresh exact checkout required", func(f *fixture) { f.live.Checkout.Revision = f.request.Base }, denied(CheckoutMismatch)},
		{"fresh window required", func(f *fixture) { f.live.ReadAt = f.request.Now.Add(-5 * time.Second) }, pending(IsolationUnavailable, RetryExecution)},
		{"primary sender required", func(f *fixture) { f.member.Peers = nil }, denied(SenderIneligible)},
		{"secondary mapping required", func(f *fixture) { f.grant.Authors = nil }, pending(RepoGrantInvalid, RetryEnrollment)},
		{"reviewer cannot be the PR author", func(f *fixture) { f.live.Pull.Author = f.grant.Reader.Actor }, denied(ReviewAssignmentChanged)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := reviewFixture(t)
			original, decision := f.validate()
			if decision != allowed() {
				t.Fatal(decision)
			}
			f.live.Execution, f.live.TeamReview = ExecutionRead{}, Verified
			tt.edit(&f)
			got, decision := f.validate()
			if decision != tt.want {
				t.Fatalf("got %+v, want %+v", decision, tt.want)
			}
			if got.NativeTeamReview() != (tt.want.Outcome == Allowed) || got.Capabilities() != 0 {
				t.Fatal("team release was confused with an applied isolation mask")
			}
			if got.NativeTeamReview() && got.GrantRevision() != original.GrantRevision() {
				t.Fatal("the enrolled review grant changed with its release evidence")
			}
		})
	}
}

func TestSameRepositoryReviewDestination(t *testing.T) {
	pull := reviewFixture(t).live.Pull
	pull.HeadRepository, pull.HeadBranch = pull.Subject.Repo, "feature/review"
	if got := pull.SameRepositoryHeadRef(); got != "refs/heads/feature/review" {
		t.Fatal(got)
	}
	fork := pull
	fork.HeadRepository.ID++
	if fork.SameRepositoryHeadRef() != "" {
		t.Fatal("foreign head repository inherited this repo's review destination")
	}
	for _, branch := range []string{"", "refs/../heads/main", "feature/.hidden", "feature/review.lock", "feature/review\nnew line"} {
		pull.HeadBranch = branch
		if got := pull.SameRepositoryHeadRef(); got != "" {
			t.Fatalf("invalid branch %q yielded %q", branch, got)
		}
	}
}

func verify(t *testing.T, f fixture, want Decision) Authorization {
	t.Helper()
	proof, decision := f.validate()
	if decision != want {
		t.Fatalf("got %+v, want %+v", decision, want)
	}
	if decision.Outcome != Allowed && proof != (Authorization{}) {
		t.Fatalf("unexpected proof %+v", proof)
	}
	return proof
}

func TestSecondaryReviewRequiresPrimaryAndRepositoryAuthority(t *testing.T) {
	tests := []struct {
		name string
		edit func(*fixture)
		want Decision
	}{
		{"both_bindings_at_intake", func(f *fixture) { f.request.Stage = Intake }, allowed()},
		{"both_bindings_at_release", func(*fixture) {}, allowed()},
		{"removed_primary_at_intake", func(f *fixture) { f.member.Peers = nil; f.request.Stage = Intake }, denied(SenderIneligible)},
		{"removed_primary_at_release", func(f *fixture) { f.member.Peers = nil }, denied(SenderIneligible)},
		{"removed_secondary_mapping", func(f *fixture) { f.grant.Authors[0].Sender = "UOTHER" }, denied(SecondaryAuthorIneligible)},
		{"changed_secondary_author_id", func(f *fixture) { f.live.Pull.Author.ID++ }, denied(SecondaryAuthorIneligible)},
		{"reader_not_enrolled_member", func(f *fixture) { f.member.ForgeApp++ }, denied(ForgeIdentityMismatch)},
		{"wrong_installed_reader", func(f *fixture) { f.live.Repo.Reader.Installation++ }, denied(ForgeIdentityMismatch)},
		{"wrong_repo_id", func(f *fixture) { f.live.Repo.Repo.Key.ID++ }, denied(ForgeIdentityMismatch)},
		{"wrong_repo_name", func(f *fixture) { f.live.Repo.Repo.FullName = "example/renamed" }, denied(ForgeIdentityMismatch)},
		{"missing_provider_detail", func(f *fixture) { f.live.Pull.State = Unknown }, pending(ForgeEvidenceMissing, RetryForge)},
		{"removed_reviewer", func(f *fixture) { f.live.Pull.ReviewerAssigned = Rejected }, denied(ReviewAssignmentChanged)},
		{"wrong_native_binding", func(f *fixture) { f.live.Native.Binding.Sandbox = "other" }, denied(NativeEnrollmentMismatch)},
		{"missing_native_enrollment", func(f *fixture) { f.member.Native = NativeBinding{} }, pending(NativeEnrollmentMissing, RetryEnrollment)},
		{"wrong_checkout", func(f *fixture) { f.live.Checkout.Root = "/reviews/other" }, denied(CheckoutMismatch)},
		{"wrong_live_head", func(f *fixture) { f.live.Pull.Head = f.request.Base }, denied(RevisionMismatch)},
		{"extra_merge_permission", func(f *fixture) { f.live.Execution.Capabilities |= MergePull }, denied(IsolationMismatch)},
		{"same_identity_as_pr_author", func(f *fixture) { f.live.Pull.Author.ID = f.grant.Reader.Actor.ID }, denied(ReviewAssignmentChanged)},
		{"secondary_cannot_accept_primary_alerts", func(f *fixture) { f.request.Trigger = ReviewAlert; f.member.EventSince = "10.2" }, denied(GrantScopeMismatch)},
		{"secondary_cannot_claim_primary_scope", func(f *fixture) { f.grant.Secondary = false }, denied(GrantScopeMismatch)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := reviewFixture(t)
			tt.edit(&f)
			verify(t, f, tt.want)
		})
	}
}

func TestMalformedPrimaryPolicyHoldsEveryReviewPath(t *testing.T) {
	tests := []struct {
		name string
		edit func(*MemberPolicyInput)
		code Reason
	}{
		{"missing_config", func(p *MemberPolicyInput) { p.Config = PrivateMissing }, MemberPolicyMissing},
		{"unreadable_config", func(p *MemberPolicyInput) { p.Config = PrivateUnavailable }, MemberPolicyUnreadable},
		{"invalid_file", func(p *MemberPolicyInput) { p.Config = PrivateInvalid }, MemberPolicyInvalid},
		{"empty_decoded_config", func(p *MemberPolicyInput) { p.MentionSince = "" }, MentionSinceMissing},
		{"bad_since", func(p *MemberPolicyInput) { p.MentionSince = "10.bad" }, MentionSinceInvalid},
		{"pre_floor_since", func(p *MemberPolicyInput) { p.MentionSince = "9.999999999" }, MentionSinceBeforeEnrollment},
		{"invalid_roster", func(p *MemberPolicyInput) { p.Roster = []RosterEntry{{"external", NativeAccess}} }, MemberPolicyInvalid},
	}
	paths := []struct {
		name    string
		stage   Stage
		trigger Trigger
	}{
		{"scheduled", Intake, SlackIntake},
		{"targeted", Intake, ForgeWake},
		{"alert", Intake, ReviewAlert},
		{"runner", Release, SlackIntake},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					f := reviewFixture(t)
					f.request.Stage, f.request.Trigger = p.stage, p.trigger
					tt.edit(&f.member)
					verify(t, f, pending(tt.code, RetryEnrollment))
					f.request.Trigger = SlackIntake
					f.member = reviewFixture(t).member
					verify(t, f, allowed())
				})
			}
		})
	}
}

func authorFixture(t *testing.T) fixture {
	t.Helper()
	f := reviewFixture(t)
	target := Subject{f.member.Pin.Primary, Issue, 8}
	f.grant.Action, f.grant.Target, f.grant.Secondary = ImplementationAuthor, target, false
	f.grant.Repo = RepoIdentity{target.Repo, "example/primary"}
	f.grant.Reader.Actor = ForgeIdentity{"engineer", 6}
	f.member.ForgeActor = f.grant.Reader.Actor
	f.grant.Sender = f.request.Source.Actor
	f.grant.Scope = Local
	f.request.Action, f.request.Target = f.grant.Action, target
	f.request.Reference.Target = target
	f.request.Head = ""
	f.live.Repo = RepoRead{Verified, f.grant.Repo, f.grant.Reader}
	f.live.Base = BranchRead{Verified, target.Repo, f.request.Branch, f.request.Base}
	f.live.Issue = IssueRead{State: Verified, Subject: target, Open: true, Owner: f.grant.Reader.Actor, ExclusiveOwner: true}
	f.live.Pull = PullRead{}
	f.live.Checkout.Repo, f.live.Checkout.Revision = target.Repo, f.request.Base
	f.live.Execution.Capabilities = ReadSlack | ReplySlack | ReadRepository | WriteCheckout
	return f
}

func handoffFixture(t *testing.T) fixture {
	t.Helper()
	f := reviewFixture(t)
	f.request.Assignment = Assignment{Member: f.request.Member, Action: NativeHandoff}
	f.request.Reference = WorkReference{}
	f.request.Branch, f.request.Base, f.request.Head = "", "", ""
	f.grant = RepoGrantInput{}
	f.live.Repo, f.live.Pull = RepoRead{}, PullRead{}
	f.live.Execution.Capabilities = ReadSlack | ReplySlack
	return f
}

func TestNativeReleaseRevalidatesSourceOwnerAndCheckout(t *testing.T) {
	tests := []struct {
		name        string
		makeFixture func(*testing.T) fixture
		edit        func(*fixture)
		want        Decision
	}{
		{"author_control", authorFixture, func(*fixture) {}, allowed()},
		{"slack_only_during_forge_outage", handoffFixture, func(*fixture) {}, allowed()},
		{"author_slack_edit", authorFixture, func(f *fixture) { f.live.Slack.Source.EditTS = "13.1"; f.live.Slack.Source.Digest[0]++ }, denied(SlackEvidenceChanged)},
		{"handoff_slack_delete", handoffFixture, func(f *fixture) { f.live.Slack.Message = Rejected }, denied(SlackEvidenceChanged)},
		{"handoff_sender_removed", handoffFixture, func(f *fixture) { f.member.Peers = nil }, denied(SenderIneligible)},
		{"handoff_current_membership_unknown", handoffFixture, func(f *fixture) { f.live.Slack.Membership = Unknown }, pending(SlackEvidenceMissing, RetrySlack)},
		{"handoff_forge_scope_cannot_widen", handoffFixture, func(f *fixture) { f.live.Execution.Capabilities |= ReadRepository }, denied(IsolationMismatch)},
		{"handoff_recognized_rejected_ref", handoffFixture, func(f *fixture) { f.request.Reference.State = IneligibleReference }, denied(ReferenceIneligible)},
		{"handoff_ambiguous_ref", handoffFixture, func(f *fixture) { f.request.Reference.State = AmbiguousReference }, denied(ReferenceAmbiguous)},
		{"conversation_only_sender", handoffFixture, func(f *fixture) {
			f.member.Peers = nil
			f.member.Roster = []RosterEntry{{f.request.Source.Actor, ConversationAccess}}
		}, denied(SenderIneligible)},
		{"conversation_only_allowed", handoffFixture, func(f *fixture) {
			f.request.Action, f.request.Mode = Conversation, Bounded
			f.member.Peers = nil
			f.member.Roster = []RosterEntry{{f.request.Source.Actor, ConversationAccess}}
		}, allowed()},
		{"author_owner_removed", authorFixture, func(f *fixture) { f.live.Issue.Owner.ID++ }, denied(IssueOwnerChanged)},
		{"author_owner_not_exclusive", authorFixture, func(f *fixture) { f.live.Issue.ExclusiveOwner = false }, denied(IssueOwnerChanged)},
		{"author_forge_outage", authorFixture, func(f *fixture) { f.live.Repo.State = Unknown }, pending(ForgeEvidenceMissing, RetryForge)},
		{"author_issue_closed", authorFixture, func(f *fixture) { f.live.Issue.Open = false }, denied(IssueUnavailable)},
		{"author_base_changed", authorFixture, func(f *fixture) { f.live.Base.Revision = strings.Repeat("c", 40) }, denied(RevisionMismatch)},
		{"author_checkout_changed", authorFixture, func(f *fixture) { f.live.Checkout.Revision = strings.Repeat("c", 40) }, denied(CheckoutMismatch)},
		{"stale_release_evidence", handoffFixture, func(f *fixture) { f.live.ReadAt = f.request.Now.Add(-5 * time.Second) }, pending(IsolationUnavailable, RetryExecution)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.makeFixture(t)
			tt.edit(&f)
			verify(t, f, tt.want)
		})
	}
}

func TestAuthorPRBindingAndLinkedPlanApproval(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*fixture)
		want Decision
	}{
		{"exact_linked_pr_and_feedback", func(*fixture) {}, allowed()},
		{"unverified_inventory", func(f *fixture) { f.live.Pull.UniqueIssueBinding = Unknown }, pending(ForgeEvidenceMissing, RetryForge)},
		{"foreign_pr_author", func(f *fixture) { f.live.Pull.Author = ForgeIdentity{"stranger", 22} }, denied(GrantScopeMismatch)},
		{"changed_pr_feedback", func(f *fixture) { f.live.ForgeEvent.Source.Digest[0]++ }, denied(RevisionMismatch)},
		{"changed_pr_checkout", func(f *fixture) { f.live.Checkout.Revision = f.request.Base }, denied(CheckoutMismatch)},
		{"linked_plan_current_approval", func(f *fixture) { f.request.Trigger = LinkedPlan }, allowed()},
		{"linked_plan_changed_bytes", func(f *fixture) { f.request.Trigger = LinkedPlan; f.live.Proposal.Digest[0]++ }, denied(ProposalChanged)},
		{"linked_plan_wrong_reviewer", func(f *fixture) { f.request.Trigger = LinkedPlan; f.live.Proposal.Reviewer.ID++ }, denied(ProposalChanged)},
		{"approval_without_author_grant", func(f *fixture) { f.request.Trigger = LinkedPlan; f.grant.Config = PrivateMissing }, pending(RepoGrantMissing, RetryEnrollment)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := authorFixture(t)
			head := strings.Repeat("c", 40)
			pr := Subject{f.request.Target.Repo, PullRequest, 9}
			f.request.BoundPR, f.request.Head = pr, head
			f.request.Trigger = ForgeWake
			f.request.Event = ForgeSource{Kind: Review, Subject: pr, ObjectID: 1, Digest: Digest{3}, Head: head}
			f.request.Proposal, f.request.ReviewerPin = Digest{4}, ForgeIdentity{"peer", 7}
			f.live.Pull = PullRead{State: Verified, Subject: pr, LinkedTo: f.request.Target, Open: true,
				Author: f.grant.Reader.Actor, Head: head, UniqueIssueBinding: Verified}
			f.live.ForgeEvent = ForgeEventRead{Verified, f.request.Event}
			f.live.Checkout.Revision = head
			f.live.Proposal = ProposalRead{State: Verified, Issue: f.request.Target, Base: f.request.Base,
				Digest: f.request.Proposal, Author: f.grant.Reader.Actor, Reviewer: f.request.ReviewerPin,
				TurnChain: Verified, Approval: Verified}
			tt.edit(&f)
			if f.request.Trigger == LinkedPlan {
				f.request.Event = ForgeSource{Kind: IssueComment, Subject: f.request.Target, ObjectID: 2, Digest: Digest{5}}
				f.live.ForgeEvent = ForgeEventRead{Verified, f.request.Event}
			}
			verify(t, f, tt.want)
		})
	}
}

func TestReviewHeadPinAndAcceptedGrantRevision(t *testing.T) {
	f := reviewFixture(t)
	f.grant.HeadPin = f.request.Head
	first := verify(t, f, allowed())
	for _, tt := range []struct {
		name        string
		accepted    Digest
		changeGrant bool
		want        Decision
	}{
		{"initial_pin_must_match", Digest{}, false, denied(RevisionMismatch)},
		{"accepted_revision_allows_current_head", first.GrantRevision(), false, allowed()},
		{"new_grant_epoch_needs_initial_pin", first.GrantRevision(), true, denied(RevisionMismatch)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := f
			f.request.AcceptedGrant = tt.accepted
			f.request.Head = strings.Repeat("d", 40)
			f.live.Pull.Head, f.live.Checkout.Revision = f.request.Head, f.request.Head
			if tt.changeGrant {
				f.grant.Epoch++
			}
			verify(t, f, tt.want)
		})
	}
}

func TestPlanReviewAndManagedAuthorityRemainScoped(t *testing.T) {
	tests := []struct {
		name   string
		action Action
		edit   func(*fixture)
		want   Decision
	}{
		{"independent_plan_review", PlanReviewer, func(*fixture) {}, allowed()},
		{"plan_reviewer_cannot_review_own_plan", PlanReviewer, func(f *fixture) {
			f.live.Proposal.Author = f.live.Proposal.Reviewer
		}, denied(ProposalChanged)},
		{"plan_can_publish_its_issue_feedback_only", PlanReviewer, func(f *fixture) {
			f.live.Execution.Capabilities |= PublishCode
		}, denied(IsolationMismatch)},
		{"plan_cannot_use_native_review_release", PlanReviewer, func(f *fixture) {
			f.live.Execution, f.live.TeamReview = ExecutionRead{}, Verified
		}, denied(IsolationMismatch)},
		{"managed_explicit_human_authorization", ManagedLifecycle, func(*fixture) {}, allowed()},
		{"managed_without_human_authorization", ManagedLifecycle, func(f *fixture) {
			f.live.Managed.HumanAuthorization = Unknown
		}, pending(ManagedEvidenceMissing, RetryForge)},
		{"managed_cannot_use_slack_handoff", ManagedLifecycle, func(f *fixture) {
			f.request.Trigger = SlackIntake
		}, denied(GrantScopeMismatch)},
		{"managed_merge_needs_distinct_grant", ManagedLifecycle, func(f *fixture) {
			f.live.Execution.Capabilities |= MergePull
		}, denied(IsolationMismatch)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := authorFixture(t)
			f.request.Action, f.grant.Action = tt.action, tt.action
			switch tt.action {
			case PlanReviewer:
				f.grant.Scope = Team
				f.live.Execution.Capabilities = ReadSlack | ReplySlack | ReadRepository | PublishIssue
				f.request.Proposal = Digest{4}
				f.live.Proposal = ProposalRead{State: Verified, Issue: f.request.Target, Base: f.request.Base,
					Digest: f.request.Proposal, Author: f.grant.Authors[0].Author, Reviewer: f.grant.Reader.Actor, TurnChain: Verified}
			case ManagedLifecycle:
				f.grant.Scope = Team
				f.grant.Native, f.grant.Sender = NativeBinding{}, ""
				f.request.Mode, f.request.Trigger, f.request.Source = Managed, ManagedIssue, SlackSource{}
				f.live.Execution.Capabilities |= PublishIssue | PublishReview | PublishCode
				f.live.Managed = ManagedRead{Issue: f.request.Target, OptIn: Verified,
					HumanAuthorization: Verified, Lease: Verified, Budget: Verified}
			}
			tt.edit(&f)
			verify(t, f, tt.want)
		})
	}
}
