package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestRuntimeRolesFreshIssueMembership(t *testing.T) {
	for _, test := range []struct {
		name  string
		role  assignment.Role
		phase assignment.Phase
		verb  string
	}{
		{"plan-author", assignment.Author, assignment.Plan, "plan"},
		{"plan-reviewer", assignment.Reviewer, assignment.Plan, "review plan"},
		{"implementation-author", assignment.Author, assignment.Implementation, "implement"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			writer := newReconciliationFixtureWriter()
			rt, x := runtimeFixture(t, writer, "active")
			member := rt.owner.member(x.Policy.Handle)
			target := assignment.Subject{Repo: rt.config.Repositories[x.Policy.Repo], Kind: assignment.Issue, Number: 7}
			k := assignment.AssignmentKey{Member: member, Role: test.role, Phase: test.phase, Target: target}
			readScope := observation.ScanScope{Provider: observation.GitHub, Member: member, Reader: rt.owner.repositoryReader(x.svc),
				Repo: target.Repo, Subject: target, Endpoint: "detail"}
			grant := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: string(test.role), Phase: string(test.phase),
				Workdir: "/work", TeamDir: "/team", Head: base, Sender: x.Policy.Sender, Since: "10.0", Issue: 7, Scope: "local"}
			x.write("session.json", grant)
			rt.owner.clockProfiles = map[string]reconpolicy.ClockProfile{
				x.Policy.Workspace: {Workspace: x.Policy.Workspace, Issuer: "fixture", Reference: "fixture-origin"},
			}
			owner, reviewer := x.Policy.Handle, x.Policy.Reviewer
			if test.role == assignment.Reviewer {
				owner = "proposal-author"
				author := reconpolicy.ForgeIdentity{Login: x.Policy.Author}
				rt.config.Members[owner] = runtimeMemberPin{Primary: x.Policy.Repo,
					Readers: map[string]reconpolicy.ForgePrincipal{x.Policy.Repo: {Actor: author}}}
				rt.additionalRoles.readPlan = func(_ context.Context, _ service, _ assignment.AssignmentKey, _ string) (selectedPlanRead, error) {
					return selectedPlanRead{ProposalRead: reconpolicy.ProposalRead{
						State: reconpolicy.Verified, TurnChain: reconpolicy.Verified,
						Issue: executionSubject(k.Target), Base: base, Digest: reconpolicy.Digest{1},
						Author: author, Reviewer: reconpolicy.ForgeIdentity{Login: x.Policy.Reviewer},
					}, ReadAt: time.Now()}, nil
				}
			}
			input := message{User: grant.Sender, Text: fmt.Sprintf("<@%s> %s https://github.com/%s/issues/7", x.Policy.Bot, test.verb, x.Policy.Repo)}
			issueAvailable, issueComplete := true, true
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/api/auth.test":
					res := response(`{"ok":true,"team_id":"T1","user_id":"U2"}`)
					res.Header = http.Header{"Date": {time.Unix(110, 0).UTC().Format(http.TimeFormat)}}
					return res, nil
				case "/api/conversations.replies":
					if req.URL.Query().Get("ts") != input.Ts {
						t.Fatalf("unexpected Slack source %s", req.URL.Query().Get("ts"))
					}
					raw, err := json.Marshal(map[string]any{"ok": true, "messages": []message{input}})
					return response(string(raw)), err
				case "/repos/sample/service/issues/7":
					if !issueAvailable {
						return nil, unavailable
					}
					if !issueComplete {
						return response(`{"number":7}`), nil
					}
					return response(fmt.Sprintf(`{"number":7,"state":"open","labels":[{"name":%q}],"body":%q}`,
						"owner:"+owner, "Reviewers: @"+reviewer)), nil
				case "/repos/sample/service/git/ref/heads/main":
					return response(fmt.Sprintf(`{"object":{"sha":%q}}`, base)), nil
				default:
					return transport.RoundTrip(req)
				}
			})
			e := rt.slackEngine(x.f)
			admit := func() (reconstore.Recipient, error) {
				t.Helper()
				rec, err := e.captureSlack(ctx, x.svc, input)
				if err != nil {
					t.Fatal(err)
				}
				matched, err := rt.admitSelectedRole(ctx, x.f, x.svc, input, rec)
				if !matched {
					t.Fatal("issue role was not matched", err)
				}
				return writer.state.Records[rec.Key()].Value.(reconstore.Recipient), err
			}
			input.Ts = "102.1"
			for range 2 {
				rec, err := admit()
				if err != nil || rec.State != assignment.EventQueued {
					t.Fatalf("unchanged authority did not queue: %+v, %v", rec, err)
				}
			}
			initial := writer.state.Assignments[k]
			if initial.Generation != 1 || !initial.Subscription || len(initial.Events) != 1 {
				t.Fatalf("initial generation did not converge: %+v", initial)
			}

			originalOwner, originalReviewer := owner, reviewer
			if test.role == assignment.Reviewer {
				reviewer = "other"
			} else {
				owner = "other"
			}
			if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
				t.Fatal(err)
			}
			retired := writer.state.Assignments[k]
			if !retired.Retired || retired.Subscription {
				t.Fatalf("scheduled role loss did not retire the generation: %+v", retired)
			}
			fence := writer.state.Fences[k.Fence()]
			if fence.Epoch != 1 || len(fence.Barriers) != 1 {
				t.Fatalf("scheduled role loss did not add one barrier: %+v", fence)
			}
			var loss assignment.ObservationKey
			for key := range fence.Barriers {
				loss = key
			}
			observations := len(fence.Observations)
			if fact := fence.Observations[loss]; fact.Status != assignment.Removed || fact.OrderDomain != readScope.Stream() {
				t.Fatalf("unexpected scheduled loss: %+v", fact)
			}

			input.Ts = "112.1"
			rec, _ := admit()
			if rec.State != assignment.EventPending {
				t.Fatalf("ineligible role queued: %+v", rec)
			}
			owner, reviewer = originalOwner, originalReviewer
			issueAvailable = false
			rec, err := admit()
			if !errors.Is(err, unavailable) || rec.State != assignment.EventPending {
				t.Fatalf("failed issue detail admitted authority: %+v, %v", rec, err)
			}
			issueAvailable, issueComplete = true, false
			rec, err = admit()
			fence = writer.state.Fences[k.Fence()]
			barrier := fence.Barriers[loss]
			if err == nil || rec.State != assignment.EventPending || len(fence.Observations) != observations ||
				barrier.Cutoff.Upper.Raw != "111.000000000" || writer.state.Assignments[k].Generation != 1 {
				t.Fatalf("uncertain detail changed authority: %+v, %v, fence=%+v", rec, err, fence)
			}
			issueComplete = true

			// A positive read can commit even if the request outcome is unknown.
			// The retired generation must remain inert until request application.
			writer.fault = func(delta reconstore.Delta) error {
				if delta.Assignments[k].Generation == 2 {
					return reconstore.ErrUnknownCommit
				}
				return nil
			}
			rec, err = admit()
			fence = writer.state.Fences[k.Fence()]
			row := writer.state.Assignments[k]
			if !errors.Is(err, reconstore.ErrUnknownCommit) || rec.State != assignment.EventPending ||
				row.Generation != 1 || !row.Retired || row.Subscription || len(fence.Observations) != observations+1 {
				t.Fatalf("verified re-entry never reached a separate request: recipient=%+v err=%v row=%+v fence=%+v", rec, err, row, fence)
			}
			present := fence.Observations[assignment.ObservationKey{Stream: loss.Stream, Sequence: writer.state.Records[reconciliationScope(readScope).Key()].Value.(reconstore.ScanCursor).Allocated}]
			if present.Status != assignment.Present || present.OrderDomain != readScope.Stream() || present.Order <= fence.Observations[loss].Order {
				t.Fatalf("verified membership was outside the retirement read stream: %+v", present)
			}
			writer.fault = nil
			fresh := input.Ts
			input.Ts = "111.0"
			rec, err = admit()
			if err != nil || rec.State != assignment.EventRejected || rec.Reason != "before-retirement-cutoff" || writer.state.Assignments[k].Generation != 1 {
				t.Fatalf("delayed receipt crossed the original boundary: %+v, %v", rec, err)
			}
			input.Ts = fresh
			for range 2 {
				rec, err = admit()
				if err != nil || rec.State != assignment.EventQueued {
					t.Fatalf("fresh authority did not queue: %+v, %v", rec, err)
				}
			}
			row = writer.state.Assignments[k]
			fence = writer.state.Fences[k.Fence()]
			if row.Generation != 2 || row.Retired || !row.Subscription || row.Authority.Recipient.Source.Slack.MessageTS != fresh ||
				row.Events[initial.Authority].State != assignment.EventRejected || len(row.Events) != 3 ||
				fence.Epoch != 1 || len(fence.Barriers) != 1 || fence.Barriers[loss] != barrier {
				t.Fatalf("fresh authority did not preserve the retirement: row=%+v fence=%+v", row, fence)
			}
		})
	}
}

func TestRuntimeRolesAuthorRequiresExactCurrentEvidence(t *testing.T) {
	for _, phase := range []assignment.Phase{assignment.Plan, assignment.Implementation} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := t.Context()
			writer := newReconciliationFixtureWriter()
			rt, x := runtimeFixture(t, writer, "active")
			g := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: string(phase), Workdir: "/work",
				TeamDir: "/team", Head: base, Sender: "U1", Request: slackReviewTS, Issue: 7, Scope: "local"}
			x.write("session.json", g)
			input := message{Ts: slackReviewTS, User: "U1", Text: "<@U2> Please continue issue #7"}
			x.text = input.Text
			owner := x.Policy.Handle
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/repos/sample/service/issues/7":
					return response(fmt.Sprintf(`{"number":7,"state":"open","labels":[{"name":%q}]}`, "owner:"+owner)), nil
				case "/repos/sample/service/git/ref/heads/main":
					return response(fmt.Sprintf(`{"object":{"sha":%q}}`, base)), nil
				default:
					return transport.RoundTrip(req)
				}
			})
			e := rt.slackEngine(x.f)
			rec, err := e.captureSlack(ctx, x.svc, input)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				matched, err := rt.admitSelectedRole(ctx, x.f, x.svc, input, rec)
				if err != nil || !matched {
					t.Fatalf("admission %t, %v", matched, err)
				}
			}
			k := assignment.AssignmentKey{Member: rec.Member, Role: assignment.Author, Phase: phase,
				Target: assignment.Subject{Repo: rt.config.Repositories[x.Policy.Repo], Kind: assignment.Issue, Number: 7}}
			row := writer.state.Assignments[k]
			if row.Generation != 1 || len(row.Events) != 1 || row.Authority.Revision != rec.Delivery.Revision {
				t.Fatalf("exact request was lost or duplicated: %+v", row)
			}
			proof, grant, binding, err := rt.readRoleProof(ctx, x.f, k, row.Authority)
			if err := roleReleaseBaseline(row, proof, binding, err); err != nil {
				t.Fatal(err)
			}
			auth, _ := reconpolicy.Validate(proof.member, proof.grant, proof.request, proof.facts)
			exec := nativeRoleEvidence{
				Boot: nativeID, Native: reconpolicy.NativeRead{State: reconpolicy.Verified},
				Execution: reconpolicy.ExecutionRead{State: reconpolicy.Verified, Capabilities: auth.Capabilities()},
				Checkout: reconpolicy.CheckoutRead{State: reconpolicy.Verified, Repo: proof.request.Target.Repo,
					Root: grant.Workdir, Branch: "main", Revision: base},
			}
			if err := matchRoleCheckout(proof, grant, exec); err != nil {
				t.Fatal(err)
			}
			exec.Checkout.Revision = head
			if err := matchRoleCheckout(proof, grant, exec); !errors.Is(err, assignment.ErrStale) {
				t.Fatalf("changed checkout released: %v", err)
			}
			if started, err := rt.executeAdditional(ctx, x.f, row, row.Authority); started || !errors.Is(err, errExecutionProfile) {
				t.Fatalf("unsupported native launch: started=%t err=%v", started, err)
			}
			owner = "another"
			read, _, bound, readErr := rt.readRoleProof(ctx, x.f, k, row.Authority)
			if err := roleReleaseBaseline(row, read, bound, readErr); err == nil {
				t.Fatal("ownership changed but release stayed valid")
			}
			owner = x.Policy.Handle
			x.text = "<@U2> Request withdrawn"
			read, _, bound, readErr = rt.readRoleProof(ctx, x.f, k, row.Authority)
			if err := roleReleaseBaseline(row, read, bound, readErr); err == nil {
				t.Fatal("withdrawal edited the original request but was accepted")
			}
			held := writer.state.Assignments[k]
			if len(held.Attempts) != 0 || held.Authority != row.Authority || held.Events[row.Authority].State != assignment.EventQueued {
				t.Fatalf("failed release advanced or erased evidence: %+v", held)
			}
			// Withdraw after preflight but before the final release read.
			x.text = input.Text
			exec.Checkout.Revision = base
			mutateSource := true
			rt.additionalRoles.attest = func(_ context.Context, p Policy, _ SessionGrant) (nativeRoleEvidence, error) {
				if mutateSource {
					x.text = "<@U2> Withdrawn during preparation"
				}
				exec.Native.Binding = reconpolicy.NativeBinding{Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime}
				return exec, nil
			}
			if stop, err := rt.executeAdditional(ctx, x.f, held, held.Authority); stop || !errors.Is(err, errSelectedNoStart) {
				t.Fatalf("post-prepare withdrawal was not a settled rejection: stop=%t err=%v", stop, err)
			}
			calls := filepath.Join(x.f.dir, "calls")
			if _, err := os.Stat(calls); !os.IsNotExist(err) {
				t.Fatalf("withdrawn event reached native start: %v", err)
			}
			mutateSource = false
			x.text = input.Text
			rt.additionalRoles.readTurn = func(_ context.Context, a assignment.Reservation, native string, turn assignment.TurnState, _ time.Time) (selectedRoleTurn, error) {
				return selectedRoleTurn{Launch: a.LaunchID(), Native: native, Key: a.Assignment, Revision: a.Revision, Turn: turn,
					Evidence: assignment.Digest{4}, ReadAt: time.Now()}, nil
			}
			rt.owner.verifyTurn = rt.verifyAdditionalRoleTurn
			row = writer.state.Assignments[k]
			if entered, err := rt.executeAdditional(ctx, x.f, row, row.Authority); !entered || err != nil {
				t.Fatalf("fresh role release failed: entered=%t err=%v", entered, err)
			}
			raw, err := os.ReadFile(calls)
			if err != nil || strings.Count(string(raw), "ran") != 1 || writer.state.Assignments[k].Events[row.Authority].State != assignment.EventDelivered {
				t.Fatalf("expected one positively verified turn, calls=%q err=%v", raw, err)
			}
		})
	}
}

func TestRuntimeRolesPlanApprovalSeparateGrantAndDuplicate(t *testing.T) {
	ctx := t.Context()
	writer := newReconciliationFixtureWriter()
	rt := &selectedRuntime{owner: &reconciliationOwner{installation: "fixture", epoch: 1, writer: writer}}
	member := assignment.MemberKey{Installation: "fixture", Member: "reviewer"}
	repo := assignment.RepoKey{Host: "github.com", ID: 11}
	k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Plan,
		Target: assignment.Subject{Repo: repo, Kind: assignment.Issue, Number: 7}}
	plan := selectedPlanRead{ProposalRead: reconpolicy.ProposalRead{
		State: reconpolicy.Verified, TurnChain: reconpolicy.Verified, Approval: reconpolicy.Verified,
		Issue: executionSubject(k.Target), Base: base, Digest: reconpolicy.Digest{1},
		Author: reconpolicy.ForgeIdentity{Login: "author", ID: 11}, Reviewer: reconpolicy.ForgeIdentity{Login: "reviewer", ID: 12},
	}, ObjectID: 21, Evidence: assignment.Digest{2}, Sequence: 5, ReadAt: time.Now()}
	row := assignment.Assignment{Key: k, Generation: 1, Version: 1, Subscription: true, Grant: assignment.GrantRevision{3},
		Revision: assignment.Revision{Base: base, Plan: assignment.Digest(plan.Digest)}}
	writer.state.Assignments[k] = row
	held := rt.planApproval(ctx, row, plan)
	if held.Implementation != nil || held.WaitingReason != "implementation-grant-unverified" || held.Approval == (assignment.Digest{}) {
		t.Fatalf("approval inferred a grant: %+v", held)
	}
	if err := rt.owner.linkApprovedPlan(ctx, held, reconstore.ReadToken{}); err != nil {
		t.Fatal(err)
	}
	child := runtimeRoleChildProof(t, k, plan)
	rt.additionalRoles.readChild = func(context.Context, assignment.Assignment, selectedPlanRead) (selectedChildProof, error) {
		return child, nil
	}
	for range 2 {
		approved := rt.planApproval(ctx, row, plan)
		if approved.Implementation == nil || approved.Approval != held.Approval {
			t.Fatalf("separate grant failed: %+v", approved)
		}
		if err := rt.owner.linkApprovedPlan(ctx, approved, reconstore.ReadToken{}); err != nil {
			t.Fatal(err)
		}
		childKey := approved.Implementation.Authority.Assignment
		childRow := writer.state.Assignments[childKey]
		if childRow.Generation != 1 || len(childRow.Events) != 1 || childRow.Parent.Assignment != k ||
			childRow.Authority.Recipient.Source.Forge.ID != plan.ObjectID {
			t.Fatalf("duplicate approval produced extra work: %+v", childRow)
		}
	}
	stale := plan
	stale.ReadAt = time.Now().Add(-launchWindow)
	if approved := rt.planApproval(ctx, row, stale); approved.Approval != (assignment.Digest{}) {
		t.Fatal("stale plan evidence authorized")
	}
	child.Proof.facts.Slack.Message = reconpolicy.Rejected
	if approved := rt.planApproval(ctx, row, plan); approved.Implementation != nil {
		t.Fatal("withdrawn author source authorized")
	}
}

func runtimeRoleChildProof(t *testing.T, parent assignment.AssignmentKey, plan selectedPlanRead) selectedChildProof {
	t.Helper()
	member := reconpolicy.MemberKey{Installation: parent.Member.Installation, Member: "author"}
	principal := reconpolicy.SlackPrincipal{Workspace: "T1", Bot: "U3"}
	native := reconpolicy.NativeBinding{Guest: "author", Sandbox: "author-id", Runtime: "codex"}
	reader := reconpolicy.ForgePrincipal{Actor: plan.Author, App: 7, Installation: 8}
	repo := reconpolicy.RepoIdentity{Key: plan.Issue.Repo, FullName: "sample/service"}
	floor, _ := reconpolicy.LegacyEnrollmentCutoff("1970-01-01T00:00:10Z")
	policy, decision := reconpolicy.LoadMemberPolicy(reconpolicy.MemberPolicyInput{
		Config: reconpolicy.PrivateReady, Pin: reconpolicy.MemberPin{Key: member, Principal: principal, Channel: "C1", Primary: repo.Key},
		Epoch: 1, Enrollment: floor, MentionSince: "10.1", Chief: "U1", Native: native, ForgeActor: reader.Actor, ForgeApp: reader.App,
	})
	if decision.Outcome != reconpolicy.Allowed {
		t.Fatal(decision)
	}
	grant, decision := reconpolicy.LoadRepoGrant(reconpolicy.RepoGrantInput{
		Config: reconpolicy.PrivateReady, Member: member, Repo: repo, Action: reconpolicy.ImplementationAuthor,
		Epoch: 1, Reader: reader, Root: "/work", Branch: "main", Target: plan.Issue, Sender: "U1", LegacySince: "10.1",
		Native: native, Scope: reconpolicy.Local, NeedsApproval: true,
	})
	if decision.Outcome != reconpolicy.Allowed {
		t.Fatal(decision)
	}
	source := reconpolicy.SlackSource{Key: reconpolicy.SlackKey{Workspace: "T1", Channel: "C1", RootTS: "11.1", MessageTS: "12.1"},
		Actor: "U1", Digest: reconpolicy.Digest{5}}
	forge := reconpolicy.ForgeSource{Kind: reconpolicy.IssueComment, Subject: plan.Issue, ObjectID: plan.ObjectID, Digest: reconpolicy.Digest(plan.Evidence)}
	return selectedChildProof{Proof: selectedExecutionProof{member: policy, grant: grant, request: reconpolicy.Request{
		Assignment: reconpolicy.Assignment{Member: member, Action: reconpolicy.ImplementationAuthor, Target: plan.Issue},
		Reference:  reconpolicy.WorkReference{State: reconpolicy.ResolvedReference, Target: plan.Issue},
		Stage:      reconpolicy.Intake, Mode: reconpolicy.Native, Trigger: reconpolicy.LinkedPlan, Source: source,
		Branch: "main", Base: plan.Base, Proposal: plan.Digest, ReviewerPin: plan.Reviewer, Event: forge,
	}, facts: reconpolicy.Evidence{
		Slack: reconpolicy.SlackRead{Message: reconpolicy.Verified, Membership: reconpolicy.Verified,
			Addressed: reconpolicy.Verified, Principal: principal, Source: source},
		Repo:     reconpolicy.RepoRead{State: reconpolicy.Verified, Repo: repo, Reader: reader},
		Base:     reconpolicy.BranchRead{State: reconpolicy.Verified, Repo: repo.Key, Branch: "main", Revision: plan.Base},
		Issue:    reconpolicy.IssueRead{State: reconpolicy.Verified, Subject: plan.Issue, Open: true, Owner: reader.Actor, ExclusiveOwner: true},
		Proposal: plan.ProposalRead, ForgeEvent: reconpolicy.ForgeEventRead{State: reconpolicy.Verified, Source: forge}, ReadAt: time.Now(),
	}}}
}

type runtimeRolesSlackDriver struct {
	starts, reads int
	lost          bool
}

func (d *runtimeRolesSlackDriver) Attest(_ context.Context, thread assignment.ThreadKey, source assignment.EventRef) (selectedSlackProfile, error) {
	return selectedSlackProfile{Thread: thread, Source: source, Applied: reconpolicy.ExecutionRead{
		State: reconpolicy.Verified, Capabilities: reconpolicy.ReadSlack | reconpolicy.ReplySlack,
	}, Evidence: assignment.Digest{1}, ReadAt: time.Now()}, nil
}

func (d *runtimeRolesSlackDriver) Start(_ context.Context, id assignment.EffectID, thread assignment.ThreadKey, _ message) (selectedSlackReceipt, error) {
	d.starts++
	if d.lost {
		return selectedSlackReceipt{}, unavailable
	}
	return runtimeRolesSlackReceipt(id, thread), nil
}

func (d *runtimeRolesSlackDriver) Recover(_ context.Context, id assignment.EffectID, thread assignment.ThreadKey) (selectedSlackReceipt, error) {
	d.reads++
	return runtimeRolesSlackReceipt(id, thread), nil
}

func runtimeRolesSlackReceipt(id assignment.EffectID, thread assignment.ThreadKey) selectedSlackReceipt {
	return selectedSlackReceipt{ID: id, Thread: thread, Start: assignment.Digest{2}, Outcome: assignment.Digest{3}}
}

func TestRuntimeRolesSlackProgressIsIndependentAndRecoverable(t *testing.T) {
	ctx := t.Context()
	writer := newReconciliationFixtureWriter()
	rt, x := runtimeFixture(t, writer, "active")
	ordinary := message{Ts: "102.2", User: "U1", Text: "<@U2> Can we talk about tomorrow?"}
	withdrawn := message{Ts: "102.3", User: "U1", Text: "<@U2> This request was deleted"}
	held := message{Ts: "102.4", User: "U1", Text: "<@U2> Continue issue #7"}
	forgeReads := 0
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/auth.test":
			return response(`{"ok":true,"team_id":"T1","user_id":"U2"}`), nil
		case "/api/conversations.info":
			return response(`{"ok":true,"channel":{"id":"C1","is_member":true}}`), nil
		case "/api/conversations.replies":
			m := ordinary
			if req.URL.Query().Get("ts") == withdrawn.Ts {
				m = message{Ts: withdrawn.Ts, User: withdrawn.User, Text: "Withdrawn"}
			}
			raw, err := json.Marshal(map[string]any{"ok": true, "messages": []message{m}})
			return response(string(raw)), err
		default:
			forgeReads++
			return nil, unavailable
		}
	})
	e := rt.slackEngine(x.f)
	var recs []reconstore.Recipient
	for _, m := range []message{ordinary, withdrawn, held} {
		rec, err := e.captureSlack(ctx, x.svc, m)
		if err != nil {
			t.Fatal(err)
		}
		reason := "slack-only"
		if m == held {
			reason = "work-association-unverified"
		}
		if err := rt.owner.slackDisposition(ctx, rec, assignment.EventPending, reason); err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
	if err := rt.executeSlackOnly(ctx, x.f, writer.state); !errors.Is(err, errSlackRoleProof) {
		t.Fatalf("expected a pending unsupported profile: %v", err)
	}
	driver := &runtimeRolesSlackDriver{lost: true}
	rt.slackOnly = driver
	if err := rt.executeSlackOnly(ctx, x.f, writer.state); !errors.Is(err, unavailable) {
		t.Fatalf("expected interrupted start: %v", err)
	}
	if rec := writer.state.Records[recs[0].Key()].Value.(reconstore.Recipient); rec.State != assignment.EventPending {
		t.Fatal("uncertain Slack effect acknowledged prematurely")
	}
	for range 3 {
		if err := rt.executeSlackOnly(ctx, x.f, writer.state); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []assignment.EventState{assignment.EventDelivered, assignment.EventRejected, assignment.EventPending} {
		if got := writer.state.Records[recs[i].Key()].Value.(reconstore.Recipient).State; got != want {
			t.Fatalf("recipient %d is %q, want %q", i, got, want)
		}
	}
	if driver.starts != 1 || driver.reads != 1 || forgeReads != 0 {
		t.Fatalf("starts=%d receipts=%d forge reads=%d", driver.starts, driver.reads, forgeReads)
	}
}
