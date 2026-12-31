package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
)

func authorBindings(p Policy) []reconpolicy.AuthorBinding {
	var bindings []reconpolicy.AuthorBinding
	for _, peer := range append([]Candidate{{Login: p.Author, Bot: p.Sender}}, p.AdditionalAuthors[:]...) {
		if peer != (Candidate{}) {
			bindings = append(bindings, reconpolicy.AuthorBinding{Author: reconpolicy.ForgeIdentity{Login: peer.Login}, Sender: peer.Bot})
		}
	}
	return bindings
}

func (rt *selectedRuntime) reviewProof(ctx context.Context, requested service, event assignment.EventRef, prior Pull) (reviewProof, error) {
	return rt.loadReviewProof(ctx, requested.Handle, requested.Repo, event, prior)
}

func (rt *selectedRuntime) loadReviewProof(ctx context.Context, handle, repo string, event assignment.EventRef, prior Pull) (reviewProof, error) {
	var proof reviewProof
	now := time.Now()
	s, primary, native, cfg, err := rt.current(handle, repo)
	if err != nil {
		return proof, err
	}
	if native == nil || prior.Number <= 0 || event.Recipient.Member != rt.owner.member(handle) {
		return proof, badHandoff
	}
	pin, err := rt.owner.verifyRepository(ctx, s)
	if err != nil {
		return proof, err
	}
	memberPin := rt.config.Members[handle]
	reader := memberPin.Readers[repo]
	// The installed host bridge pins the App and installation to the guest
	// and repository. The authenticated viewer and repository ID are
	// independently read through that bridge on every check.
	repoID := reconpolicy.RepoIdentity{Key: reconpolicy.RepoKey{Host: pin.key.Host, ID: pin.key.ID}, FullName: repo}
	key := reconpolicy.MemberKey{Installation: rt.owner.installation, Member: handle}
	principal := reconpolicy.SlackPrincipal{Workspace: primary.Workspace, Bot: primary.Bot}
	binding := reconpolicy.NativeBinding{Guest: primary.Guest, Sandbox: primary.SandboxID, Runtime: primary.Runtime}
	floor, ok := reconpolicy.LegacyEnrollmentCutoff(primary.Since.UTC().Format(time.RFC3339Nano))
	if !ok {
		return proof, invalid
	}
	primaryRepo := rt.config.Repositories[primary.Repo]
	enrollment := reconpolicy.MemberPolicyInput{
		Config: reconpolicy.PrivateReady, Epoch: memberPin.Epoch, Enrollment: floor, MentionSince: cfg.Since,
		Pin:   reconpolicy.MemberPin{Key: key, Principal: principal, Channel: primary.Channel, Primary: reconpolicy.RepoKey{Host: primaryRepo.Host, ID: primaryRepo.ID}},
		Chief: primary.Chief, Peers: authorBindings(primary), Native: binding,
		ForgeActor: memberPin.Readers[primary.Repo].Actor, ForgeApp: memberPin.Readers[primary.Repo].App,
	}
	for _, sender := range cfg.Senders {
		enrollment.Roster = append(enrollment.Roster, reconpolicy.RosterEntry{Sender: sender, Access: reconpolicy.ConversationAccess})
	}
	target := reconpolicy.Subject{Repo: repoID.Key, Kind: reconpolicy.PullRequest, Number: uint64(prior.Number)}
	proof.grant, _ = reconpolicy.LoadRepoGrant(reconpolicy.RepoGrantInput{
		Config: reconpolicy.PrivateReady, Member: key, Repo: repoID, Action: reconpolicy.ImplementationReviewer, Epoch: memberPin.Epoch,
		Reader: reader, Root: native.Root, Branch: "main", Target: target, LegacySince: native.Since, Native: binding,
		Secondary: s.secondary, Authors: authorBindings(s.Policy), Scope: reconpolicy.Team,
	})
	var input message
	slackRead, err := s.reviewSlackMessage(ctx, event, &input)
	if err != nil {
		return proof, err
	}
	snap := newSnapshot()
	row, err := s.pullFact(ctx, prior.Number, snap)
	if err != nil {
		return proof, err
	}
	p := snap.Pulls[prior.Number]
	assigned := reconpolicy.Rejected
	if p.Assigned && !p.Empty {
		assigned = reconpolicy.Verified
	}
	proof.request = reconpolicy.Request{
		Assignment: reconpolicy.Assignment{Member: key, Action: reconpolicy.ImplementationReviewer, Target: target},
		Reference:  reconpolicy.WorkReference{State: reconpolicy.ResolvedReference, Target: target},
		Stage:      reconpolicy.Intake, Mode: reconpolicy.Native, Trigger: reconpolicy.SlackIntake,
		Source: slackRead.Source, Branch: "main", Base: p.Base, Head: p.Head,
	}
	proof.facts = reconpolicy.Evidence{
		Slack: slackRead, Repo: reconpolicy.RepoRead{State: reconpolicy.Verified, Repo: repoID, Reader: reader},
		Pull: reconpolicy.PullRead{State: reconpolicy.Verified, Subject: target, Open: p.Open, ReviewerAssigned: assigned,
			Author: reconpolicy.ForgeIdentity{Login: row.User.Login}, Reviewer: reader.Actor, Head: p.Head},
		ReadAt: now,
	}
	if !s.secondary && native.Operator.Bot == input.User && cfg.allowed(primary, input.User) &&
		native.operatorPing(primary, input) == prior.Number && slackRead.Message == reconpolicy.Verified {
		enrollment.Operator = input.User
		enrollment.Roster = append(enrollment.Roster, reconpolicy.RosterEntry{
			Sender: input.User, Access: reconpolicy.ConversationAccess | reconpolicy.NativeAccess | reconpolicy.SourceAccess,
		})
		if s.senderFor(p.Author) != "" && operatorHeader(row.Body, native.Operator.Login) {
			header := reconpolicy.Digest(reconciliationDigest("review-operator-header", native.Operator.Login))
			source := proof.request.Source
			action := proof.request.Assignment
			proof.request.Delegation = &reconpolicy.OperatorGrant{Assignment: action, Source: source, Header: header}
			proof.facts.Operator = reconpolicy.OperatorRead{State: reconpolicy.Verified, Assignment: action, Source: source, Header: header}
		}
	}
	proof.member, _ = reconpolicy.LoadMemberPolicy(enrollment)
	if row.Head.Repo.ID == pin.key.ID && row.Head.Repo.Name == repo {
		proof.facts.Pull.HeadBranch = row.Head.Ref
		proof.facts.Pull.HeadRepository = repoID.Key
	}
	return proof, nil
}

func reviewIDs(ctx context.Context, s service, number int) map[int64]bool {
	reviews, err := pages[feedback](ctx, s, fmt.Sprintf("%s/%d/reviews", s.pulls(), number))
	if err != nil {
		return nil
	}
	ids := make(map[int64]bool, len(reviews))
	for _, review := range reviews {
		if review.ID <= 0 || ids[review.ID] {
			return nil
		}
		ids[review.ID] = true
	}
	return ids
}

func (rt *selectedRuntime) verifyReviewTurn(ctx context.Context, a assignment.Reservation, native string, turn assignment.TurnState, started time.Time, baseline map[int64]bool) (assignment.Digest, error) {
	if turn != assignment.TurnFinished || baseline == nil {
		return assignment.Digest{}, nil
	}
	repo := rt.repositoryName(a.Assignment.Target.Repo)
	s, _, enrollment, _, err := rt.current(a.Assignment.Member.Member, repo)
	if err != nil {
		return assignment.Digest{}, err
	}
	if enrollment == nil {
		return assignment.Digest{}, nil
	}
	pull := Pull{Number: int(a.Assignment.Target.Number), Head: a.Revision.Head, Base: a.Revision.Base}
	reviews, err := pages[feedback](ctx, s, fmt.Sprintf("%s/%d/reviews", s.pulls(), pull.Number))
	if err != nil {
		return assignment.Digest{}, err
	}
	var verdict feedback
	for _, review := range reviews {
		if review.ID <= 0 || baseline[review.ID] || review.User.Login != s.Reviewer || review.Commit != a.Revision.Head ||
			review.Submitted.Before(started.Truncate(time.Second)) || review.State != "APPROVED" && review.State != "CHANGES_REQUESTED" {
			continue
		}
		if verdict.ID != 0 {
			return assignment.Digest{}, nil
		}
		verdict = review
	}
	if verdict.ID == 0 {
		return assignment.Digest{}, nil
	}
	// Head observation follows the ordinary reconciler. Neither the
	// terminal marker nor a verdict on a superseded head credits a push.
	proof, err := rt.reviewProof(ctx, s, a.Source, pull)
	if err != nil {
		return assignment.Digest{}, err
	}
	if proof.facts.Pull.State == reconpolicy.Verified && proof.facts.Pull.Subject == executionSubject(a.Assignment.Target) &&
		(!proof.facts.Pull.Open || proof.request.Head != pull.Head || proof.request.Base != pull.Base) {
		return assignment.Digest{}, nil
	}
	pull.Author = proof.facts.Pull.Author.Login
	auth, decision := proof.validateReview(a.Assignment, pull, a.Grant)
	if decision.Outcome == reconpolicy.Pending {
		return assignment.Digest{}, fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	if decision.Outcome != reconpolicy.Allowed || assignment.GrantRevision(auth.GrantRevision()) != a.Grant ||
		slackReviewEvent(a.Assignment.Member, auth.Source()) != a.Source {
		return assignment.Digest{}, nil
	}
	if _, err := rt.verifyReviewTriggers(ctx, s, pull, proof, a); err != nil {
		if errors.Is(err, errReviewTriggerInvalid) {
			return assignment.Digest{}, nil
		}
		return assignment.Digest{}, err
	}
	return reviewVerdictDigest(a, native, verdict), nil
}

func (rt *selectedRuntime) repositoryName(key assignment.RepoKey) string {
	for name, repo := range rt.config.Repositories {
		if repo == key {
			return name
		}
	}
	return ""
}

func reviewCheckoutRoot(root, checkout string) bool {
	return strings.HasPrefix(checkout, root+"/") && !strings.Contains(strings.TrimPrefix(checkout, root+"/"), "/")
}

func reviewVerdictDigest(a assignment.Reservation, native string, verdict feedback) assignment.Digest {
	return reconciliationDigest("verified-review-turn", fmt.Sprintf("%x", a.LaunchID()), native,
		fmt.Sprint(verdict.ID), verdict.Commit, verdict.State, verdict.Submitted.UTC().Format(time.RFC3339Nano))
}
