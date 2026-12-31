package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestNativeRoleStockLinkedIssueApproval(t *testing.T) {
	exerciseLinkNativePlan(t, "legacy", "")
}

func TestReceiptLinkedFirstPullBinding(t *testing.T) {
	exerciseLinkNativePlan(t, "author-first", "first-pull")
}

func TestReceiptLinkedOriginalSource(t *testing.T) {
	exerciseLinkNativePlan(t, "author-first", "withdraw-approval")
}

func TestLinkedEditActivation(t *testing.T) {
	for _, scenario := range []string{"queued", "reserved", "ineligible", "substituted", "missing", "withdrawn", "ambiguous", "started"} {
		t.Run(scenario, func(t *testing.T) { exerciseLinkNativePlan(t, "author-first", "linked-edit-"+scenario) })
	}
}

func TestSinceEditActivation(t *testing.T) {
	for _, scenario := range []string{"queued", "reserved", "delivered", "cutoff"} {
		t.Run(scenario, func(t *testing.T) { exerciseLinkNativePlan(t, "author-first", "since-edit-"+scenario) })
	}
}

func TestLinkedEditApplicationStreams(t *testing.T) {
	for _, scenario := range []string{"fresh", "legacy"} {
		t.Run(scenario, func(t *testing.T) { exerciseLinkNativePlan(t, "author-first", "linked-cursor-"+scenario) })
	}
}

func TestLinkImplementationArrivalOrders(t *testing.T) {
	for _, order := range []string{"author-first", "reviewer-first", "reciprocal-author-first", "direct"} {
		t.Run(order, func(t *testing.T) { exerciseLinkNativePlan(t, order, "") })
	}
}

func TestLinkStockContinuationAfterRestart(t *testing.T) {
	for _, result := range []string{"resume", "edit-approval", "withdraw-approval"} {
		t.Run(result, func(t *testing.T) { exerciseLinkNativePlan(t, "author-first", result) })
	}
}

func exerciseLinkNativePlan(t *testing.T, order, continuation string) {
	t.Helper()
	ctx := t.Context()
	writer := newReconciliationFixtureWriter()
	original, x := runtimeFixture(t, writer, "active")
	nativeRoleCheckoutFixture(t, x.f.dir)
	reviewer := x.Policy
	reviewer.Sender = "U4"
	x.write("policy.json", reviewer)
	x.f.policy = reviewer
	reviewGrant := SessionGrant{Repo: reviewer.Repo, Member: reviewer.Handle, Role: "reviewer", Phase: "plan",
		Scope: "team", Issue: 7, Workdir: "/work/review", TeamDir: "/team", Sender: reviewer.Sender, Request: slackReviewTS, Head: base}
	if order != "direct" && order != "author-first" {
		x.write("session.json", reviewGrant)
	}
	author := reviewer
	author.Handle, author.Reviewer, author.Bot = "writer", reviewer.Author, reviewer.Sender
	author.Author, author.Sender = reviewer.Reviewer, reviewer.Bot
	author.Guest, author.SandboxID, author.Runtime = "author-box", "author-pin", "claude"
	authorDir := t.TempDir()
	write := func(name string, v any) {
		t.Helper()
		if err := privatejson.Write(filepath.Join(authorDir, name), v, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("policy.json", author)
	write("mentions.json", mentionConfig{Since: "2.0"})
	const implementationTS = "103.1"
	authorGrant := SessionGrant{Repo: author.Repo, Member: author.Handle, Role: "author", Phase: "implementation",
		Scope: "team", Issue: 7, Workdir: "/work/author", TeamDir: "/team", Sender: author.Sender, Request: implementationTS, Head: base}
	if order == "author-first" || order == "reviewer-first" {
		authorGrant.PlanReviewer = reviewer.Handle
	}
	sinceGrant := strings.HasPrefix(continuation, "since-edit-")
	if sinceGrant {
		authorGrant.Request, authorGrant.Since = "", "100.1"
	}
	write("session.json", authorGrant)
	authorFeed := &subscription{dir: authorDir, policy: author, audience: []Policy{reviewer, author}}
	x.f.audience = []Policy{reviewer, author}
	cfg := original.config
	cfg.Members[author.Handle] = runtimeMemberPin{
		Epoch: 1, Workspace: author.Workspace, Channel: author.Channel, Bot: author.Bot, Guest: author.Guest,
		Sandbox: author.SandboxID, Runtime: author.Runtime, Primary: author.Repo,
		Readers: map[string]reconpolicy.ForgePrincipal{author.Repo: {
			Actor: reconpolicy.ForgeIdentity{Login: author.Reviewer}, App: 8, Installation: 31,
		}},
	}
	groups := map[string]*channelGroup{"fixture": {members: []*subscription{x.f, authorFeed}}}
	rt, err := newSelectedRuntime(x.f.dir, original.selector, cfg, groups, writer)
	if err != nil {
		t.Fatal(err)
	}
	setupSecondNativeRoleGuest(t, x, reviewer, author)
	proposalURL := "https://github.com/sample/service/issues/7#issuecomment-81"
	reviewInput := message{Ts: slackReviewTS, User: reviewer.Sender, Text: "<@U2> Please review the plan at " + proposalURL}
	authorInput := message{Ts: implementationTS, User: author.Sender, Text: "<@U4> implement https://github.com/sample/service/issues/7"}
	followup := message{Ts: "107.1", Thread: implementationTS, User: author.Sender, Text: "<@U4> Add a regression for the issue."}
	wrongSender := message{Ts: "108.1", Thread: implementationTS, User: "U8", Text: followup.Text}
	wrongThread := message{Ts: "109.1", User: author.Sender, Text: followup.Text}
	var extra []message
	planTime := time.Unix(99, 0).UTC()
	proposal := feedback{ID: 81, URL: proposalURL, Body: "A plan for issue seven.", Created: planTime, Updated: planTime}
	proposal.User.Login = author.Reviewer
	approval := feedback{ID: 82, URL: "https://github.com/sample/service/issues/7#issuecomment-82",
		Body:    planStatus("APPROVE") + proposalURL + "\n\nReady under the team rules.",
		Created: time.Unix(104, 0).UTC(), Updated: time.Unix(104, 0).UTC()}
	approval.User.Login = reviewer.Reviewer
	if strings.HasPrefix(continuation, "linked-cursor-") {
		approval.ID = 1 << 40
		approval.URL = fmt.Sprintf("https://github.com/sample/service/issues/7#issuecomment-%d", approval.ID)
	}
	approved := false
	planUnavailable, slackUnavailable := false, false
	var pulls []remotePR
	pullDetails := map[int]remotePR{}
	pullsUnavailable := false
	rt.client = func(_ string, p Policy) service {
		s := x.svc
		s.Policy = p
		s.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Path {
			case "/graphql":
				return response(fmt.Sprintf(`{"data":{"viewer":{"login":%q}}}`, p.Reviewer)), nil
			case "/api/auth.test":
				return response(fmt.Sprintf(`{"ok":true,"team_id":%q,"user_id":%q}`, p.Workspace, p.Bot)), nil
			case "/api/conversations.replies":
				if slackUnavailable && p.Handle == author.Handle {
					return response(`{"ok":false,"error":"temporarily_unavailable"}`), nil
				}
				rows := []message{reviewInput}
				switch req.URL.Query().Get("ts") {
				case authorInput.Ts:
					rows = append([]message{authorInput}, extra...)
				case wrongThread.Ts:
					rows = []message{wrongThread}
				}
				encoded := make([]any, 0, len(rows))
				for _, row := range rows {
					encoded = append(encoded, struct {
						message
						Edited any `json:"edited,omitempty"`
					}{row, followupTestEdit(row.EditTS)})
				}
				raw, err := json.Marshal(map[string]any{"ok": true, "messages": encoded})
				return response(string(raw)), err
			case "/repos/sample/service/issues/7":
				return response(`{"number":7,"state":"open","body":"Reviewers: @reader","labels":[{"name":"owner:writer"}]}`), nil
			case "/repos/sample/service/issues/7/comments":
				if planUnavailable {
					return response(`{"message":"temporarily unavailable"}`), nil
				}
				rows := []feedback{proposal}
				if approved {
					rows = append(rows, approval)
				}
				raw, err := json.Marshal(rows)
				return response(string(raw)), err
			case "/repos/sample/service/git/ref/heads/main":
				return response(fmt.Sprintf(`{"object":{"sha":%q}}`, base)), nil
			case "/repos/sample/service/pulls":
				if pullsUnavailable {
					return response(`{"message":"temporarily unavailable"}`), nil
				}
				if len(pulls) == 0 {
					return response(`[]`), nil
				}
				raw, err := json.Marshal(pulls)
				return response(string(raw)), err
			case "/repos/sample/service/pulls/31", "/repos/sample/service/pulls/32":
				n := 31
				if strings.HasSuffix(req.URL.Path, "/32") {
					n = 32
				}
				pr := pullDetails[n]
				raw, err := json.Marshal(pr)
				return response(string(raw)), err
			default:
				return x.svc.client.Transport.RoundTrip(req)
			}
		})}
		return s
	}
	restart := func() {
		t.Helper()
		client := rt.client
		freshFeed := func(f *subscription) *subscription {
			return &subscription{dir: f.dir, path: f.path, policy: f.policy, audience: f.audience}
		}
		x.f, authorFeed = freshFeed(x.f), freshFeed(authorFeed)
		groups["fixture"] = &channelGroup{members: []*subscription{x.f, authorFeed}}
		rt, err = newSelectedRuntime(x.f.dir, original.selector, cfg, groups, writer)
		if err != nil {
			t.Fatal(err)
		}
		rt.client = client
	}
	capture := func(feed *subscription, m message) reconstore.Recipient {
		t.Helper()
		s := rt.client(feed.dir, feed.policy)
		e := rt.slackEngine(feed)
		rec, err := e.captureSlack(ctx, s, m)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	admit := func(feed *subscription) {
		t.Helper()
		if err := rt.slackPending(ctx, rt.slackEngine(feed), rt.client(feed.dir, feed.policy), feed); err != nil {
			t.Fatal(err)
		}
	}
	calls := func() string {
		raw, _ := os.ReadFile(filepath.Join(x.f.dir, "calls"))
		return string(raw)
	}
	s := rt.client(x.f.dir, reviewer)
	var authorRec reconstore.Recipient
	authorFirst := order == "author-first" || order == "reciprocal-author-first"
	if authorFirst || order == "direct" {
		authorRec = capture(authorFeed, authorInput)
		admit(authorFeed)
		if authorFirst && len(writer.state.Assignments) != 0 {
			t.Fatal("direct admission created an assignment before any plan existed")
		}
		if err := rt.executeMember(ctx, authorFeed); err != nil {
			t.Fatal(err)
		}
		if order == "direct" {
			if err := rt.executeMember(ctx, authorFeed); err != nil {
				t.Fatal(err)
			}
			if got := writer.state.Records[authorRec.Key()].Value.(reconstore.Recipient); got.State != assignment.EventDelivered || strings.Count(calls(), "ran") != 1 {
				t.Fatalf("expected one direct author launch, receipt=%+v calls=%q", got, calls())
			}
			x.write("session.json", reviewGrant)
			capture(x.f, reviewInput)
			admit(x.f)
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			pin, err := rt.owner.verifyRepository(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			approved = true
			target := assignment.Subject{Kind: assignment.Issue, Repo: pin.key, Number: 7}
			if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
				t.Fatal(err)
			}
			parent := assignment.AssignmentKey{Member: rt.owner.member(reviewer.Handle), Role: assignment.Reviewer, Phase: assignment.Plan, Target: target}
			child := assignment.AssignmentKey{Member: rt.owner.member(author.Handle), Role: assignment.Author, Phase: assignment.Implementation, Target: target}
			if reason := writer.state.Assignments[parent].PlanLinks[1].WaitingReason; reason != "implementation-already-linked" ||
				writer.state.Assignments[child].Parent != (assignment.PlanParent{}) || len(writer.state.Assignments[child].Attempts) != 1 {
				t.Fatalf("approval repurposed an already-started direct assignment, reason=%q", reason)
			}
			return
		}
		if len(writer.state.Assignments) != 0 || calls() != "" {
			t.Fatal("author started before any plan existed")
		}
		x.write("session.json", reviewGrant)
		restart()
	}
	capture(x.f, reviewInput)
	admit(x.f)
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal("reviewer turn", err)
	}
	pin, err := rt.owner.verifyRepository(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	target := assignment.Subject{Kind: assignment.Issue, Repo: pin.key, Number: 7}
	parent := assignment.AssignmentKey{Member: rt.owner.member(reviewer.Handle), Role: assignment.Reviewer, Phase: assignment.Plan, Target: target}
	if !authorFirst {
		approved = true
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal("apply plan without child authority", err)
		}
		if wait := writer.state.Assignments[parent].PlanLinks[1].WaitingReason; wait != "implementation-grant-unverified" {
			t.Fatalf("approval inferred separate Slack authority: %q", wait)
		}
		authorRec = capture(authorFeed, authorInput)
		if order == "reviewer-first" {
			wrongGrant := authorGrant
			wrongGrant.Sender = "U8"
			write("session.json", wrongGrant)
			if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
				t.Fatal(err)
			}
			if len(writer.state.Assignments) != 1 {
				t.Fatal("approval triggered implementation with a mismatching author grant")
			}
			write("session.json", authorGrant)
		}
	} else {
		planUnavailable = true
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err == nil {
			t.Fatal("expected the temporary plan-read failure")
		}
	}
	admit(authorFeed)
	if len(writer.state.Assignments) != 1 || strings.Count(calls(), "ran") != 1 {
		t.Fatal("author source became runnable through direct Slack intake")
	}
	if err := rt.executeMember(ctx, authorFeed); err != nil || strings.Count(calls(), "ran") != 1 {
		t.Fatalf("direct author release during plan wait, calls=%q, err=%v", calls(), err)
	}
	planUnavailable, approved = false, true
	restart()
	if replay := capture(authorFeed, authorInput); replay.Key() != authorRec.Key() {
		t.Fatal("replay changed author source identity")
	}
	admit(authorFeed)
	for range 2 {
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal("apply plan decision", err)
		}
	}
	childKey := assignment.AssignmentKey{Member: rt.owner.member(author.Handle), Role: assignment.Author, Phase: assignment.Implementation, Target: target}
	child := writer.state.Assignments[childKey]
	if child.Generation != 1 || child.SlackAuthority.Revision != authorRec.Delivery.Revision ||
		child.Authority.Recipient.Source.Forge.ID != uint64(approval.ID) || len(child.Events) != 1 {
		t.Fatalf("child lacks distinct current evidence: %+v", child)
	}
	admit(authorFeed)
	reserve := func(row assignment.Assignment, ref assignment.EventRef) assignment.Reservation {
		t.Helper()
		res, err := rt.owner.reserveSelected(ctx, row.Key, ref, author.SandboxID, nativeID, authorGrant.Workdir, assignment.Digest{5})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	commitLaunch := func(res assignment.Reservation) error {
		return rt.owner.update(ctx, executionScope(res.Assignment), assignment.Launch{Reservation: res,
			Version: writer.state.Assignments[res.Assignment].Version, FenceVersion: writer.state.Fences[res.Assignment.Fence()].Version,
			Proof: assignment.Digest{6}}, reconstore.ReadToken{})
	}
	authorize := func(res assignment.Reservation) {
		t.Helper()
		if err := commitLaunch(res); err != nil {
			t.Fatal(err)
		}
	}
	scenario, linkedEdit := strings.CutPrefix(continuation, "linked-edit-")
	if sinceGrant {
		scenario, linkedEdit = strings.CutPrefix(continuation, "since-edit-")
	}
	if linkedEdit {
		old := child
		var reservation assignment.Reservation
		if scenario == "reserved" || scenario == "ambiguous" || scenario == "started" || scenario == "delivered" {
			reservation = reserve(old, old.Authority)
			if scenario != "reserved" {
				authorize(reservation)
				status, reason, native, turn := assignment.AttemptAmbiguous, "fixture-native-result-unavailable", "", assignment.TurnState("")
				if scenario == "started" {
					status, reason, native = assignment.AttemptRunning, "", nativeID
				}
				if scenario == "delivered" {
					status, reason, native, turn = assignment.AttemptFinished, "", nativeID, assignment.TurnWaiting
				}
				if err := rt.owner.launchUpdate(ctx, reservation, status, reason, "", native, turn, scenario == "delivered"); err != nil {
					t.Fatal(err)
				}
			}
		}
		before := writer.state.Records[authorRec.Key()]
		if sinceGrant {
			authorInput.Text = "<@U4> implement <https://github.com/sample/service/issues/7>"
		} else {
			authorInput.Text += " Include a revised fixture."
		}
		if scenario == "cutoff" {
			authorGrant.Since = implementationTS
			write("session.json", authorGrant)
		}
		authorInput.EditTS = "110.1"
		if scenario == "ineligible" {
			authorInput.Text = "<@U4> work on https://github.com/sample/service/issues/9"
		}
		if scenario == "substituted" {
			authorInput.Ts, authorInput.EditTS = "110.1", ""
			authorGrant.Request = authorInput.Ts
			write("session.json", authorGrant)
		}
		edited := capture(authorFeed, authorInput)
		admit(authorFeed)
		approved, slackUnavailable = scenario != "withdrawn", scenario == "missing"
		restart()
		for range 2 {
			if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
				t.Fatal("apply unchanged decision after source edit", err)
			}
		}
		current := writer.state.Assignments[childKey]
		if scenario != "queued" && scenario != "reserved" {
			_ = rt.executeMember(ctx, authorFeed)
			if strings.Count(calls(), "ran") != 1 || current.SlackAuthority != old.SlackAuthority ||
				writer.state.Records[authorRec.Key()] != before ||
				writer.state.Records[edited.Key()].Value.(reconstore.Recipient).State == assignment.EventDelivered {
				t.Fatalf("%s changed or launched the old activation: %+v", scenario, current)
			}
			if scenario == "ambiguous" {
				if err := rt.owner.launchUpdate(ctx, reservation, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); err != nil {
					t.Fatal(err)
				}
				settleRecipientState(t, writer.state, authorRec, assignment.EventDelivered)
				if writer.state.Records[edited.Key()].Value.(reconstore.Recipient).State == assignment.EventDelivered {
					t.Fatal("historical outcome credited the edited authority")
				}
			}
			return
		}
		if current.Generation != old.Generation || current.Authority != old.Authority ||
			current.SlackAuthority.Revision != edited.Delivery.Revision || (current.Grant == old.Grant) != sinceGrant ||
			current.RevisionOrder <= old.RevisionOrder || current.Events[current.Authority].Sequence != old.Events[old.Authority].Sequence ||
			current.Events[current.Authority].State != assignment.EventQueued {
			t.Fatalf("eligible edit did not replace the exact unstarted source: %+v", current)
		}
		if scenario == "reserved" {
			if current.Attempts[reservation.LaunchID()].State != assignment.AttemptRejected ||
				!errors.Is(commitLaunch(reservation), assignment.ErrStale) {
				t.Fatal("pre-edit reservation remained eligible")
			}
		}
		if sinceGrant {
			assertSinceEditArchive(t, writer, current, reservation)
		}
		rejection := settleRecipientState(t, writer.state, authorRec, assignment.EventRejected)
		for range 2 {
			if err := rt.executeMember(ctx, authorFeed); err != nil {
				t.Fatal(err)
			}
		}
		restart()
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal(err)
		}
		current = writer.state.Assignments[childKey]
		settleRecipientState(t, writer.state, edited, assignment.EventDelivered)
		if strings.Count(calls(), "ran") != 2 || writer.state.Records[authorRec.Key()] != rejection {
			t.Fatal("edit replay launched again or rewrote the displaced receipt")
		}
		for id, attempt := range current.Attempts {
			if id != reservation.LaunchID() && (attempt.Reservation.SlackAuthority != current.SlackAuthority || attempt.State != assignment.AttemptFinished) {
				t.Fatal("activation used different exact Slack evidence")
			}
		}
		return
	}
	approval.Updated = approval.Updated.Add(time.Second)
	if err := rt.executeMember(ctx, authorFeed); err == nil {
		t.Fatal("edited approval released the child")
	}
	oldApproval := child.Authority
	proposal.Body += " Revised."
	proposal.Updated = approval.Updated.Add(time.Second)
	if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
		t.Fatal("invalidate superseded plan", err)
	}
	child = writer.state.Assignments[childKey]
	if child.Subscription || child.Events[oldApproval].State != assignment.EventRejected {
		t.Fatalf("superseded child remained runnable: %+v", child)
	}
	approval.ID++
	approval.URL = fmt.Sprintf("https://github.com/sample/service/issues/7#issuecomment-%d", approval.ID)
	approval.Created = proposal.Updated.Add(time.Second)
	approval.Updated = approval.Created
	for range 2 {
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal("apply revised plan decision", err)
		}
	}
	child = writer.state.Assignments[childKey]
	if child.Generation != 1 || child.SlackAuthority.Revision != authorRec.Delivery.Revision ||
		child.Authority.Recipient.Source.Forge.ID != uint64(approval.ID) || child.Events[oldApproval].State != assignment.EventRejected {
		t.Fatalf("new decision lost the exact child binding: %+v", child)
	}
	decisionRecipient := assignmentRecipient(child.Authority)
	decisionRecipient.State, decisionRecipient.Reason = assignment.EventQueued, "fixture-verified-decision"
	decisionBatch := reconstore.Fanout{Delivery: reconstore.Delivery{Delivery: decisionRecipient.Delivery,
		Proof: child.Authority.Revision, Recipients: []assignment.MemberKey{childKey.Member}},
		Recipients: []reconstore.Recipient{decisionRecipient}}
	if _, err := writer.ObserveAndFanout(ctx, reconstore.ChangeID(child.Authority.ID()), 1, decisionBatch); err != nil {
		t.Fatal(err)
	}
	editedRecipient := authorRec
	editedRecipient.Delivery.Revision = assignment.Digest{99}
	editedRecipient.State, editedRecipient.Reason = assignment.EventPending, "fixture-edited-source"
	sibling := authorRec
	sibling.Member = rt.owner.member("another")
	sibling.State, sibling.Reason = assignment.EventQueued, "fixture-other-addressee"
	for _, other := range []reconstore.Recipient{editedRecipient, sibling} {
		writer.state.Records[other.Key()] = reconstore.Row{Value: other, Version: 1}
	}
	if got := writer.state.Records[authorRec.Key()].Value.(reconstore.Recipient); got.State == assignment.EventDelivered {
		t.Fatal("proof or queueing delivered the original source before start")
	}
	for range 2 {
		if err := rt.executeMember(ctx, authorFeed); err != nil {
			t.Fatal("author turn", err)
		}
	}
	child = writer.state.Assignments[childKey]
	raw, _ := os.ReadFile(filepath.Join(x.f.dir, "calls"))
	prompts, _ := os.ReadFile(filepath.Join(x.f.dir, "prompts"))
	if strings.Count(string(raw), "ran") != 2 || child.Events[child.Authority].State != assignment.EventDelivered ||
		writer.state.Records[authorRec.Key()].Value.(reconstore.Recipient).State != assignment.EventDelivered ||
		writer.state.Records[decisionRecipient.Key()].Value.(reconstore.Recipient).State != assignment.EventDelivered ||
		!strings.Contains(string(prompts), approval.URL) || !strings.Contains(string(prompts), "Slack request "+implementationTS) {
		t.Fatalf("expected exact child delivery and two stock turns, calls=%q child=%+v", raw, child)
	}
	for _, other := range []reconstore.Recipient{editedRecipient, sibling} {
		if got := writer.state.Records[other.Key()]; got != (reconstore.Row{Value: other, Version: 1}) {
			t.Fatalf("linked turn credited another exact recipient: %+v", got)
		}
	}
	if continuation == "" {
		return
	}
	restart()
	if scenario, ok := strings.CutPrefix(continuation, "linked-cursor-"); ok {
		forge := assignmentSubscription(child).Stream
		forgeCursor := reconstore.ApplicationCursor{Stream: forge}
		mixed := writer.state.Records[forgeCursor.Key()]
		if got, ok := mixed.Value.(reconstore.ApplicationCursor); !ok || got.Covered != uint64(approval.ID) {
			t.Fatal("missing high approval cursor")
		}
		slack := forge
		slack.Stream = "linked-slack"
		slackCursor := reconstore.ApplicationCursor{Stream: slack}
		later := followup
		later.Ts, later.Text = "108.1", "<@U4> Also verify the release."
		extra = []message{followup, later}
		earlyRec := capture(authorFeed, followup)
		admit(authorFeed)
		laterRec := capture(authorFeed, later)
		admit(authorFeed)
		row := writer.state.Assignments[childKey]
		early := slackReviewEvent(childKey.Member, slackSource(author, followup))
		late := slackReviewEvent(childKey.Member, slackSource(author, later))
		if row.Events[early].State != assignment.EventQueued || row.Events[late].State != assignment.EventQueued ||
			row.Events[early].Sequence >= row.Events[late].Sequence || row.Events[late].Sequence >= uint64(approval.ID) ||
			writer.state.Records[slackCursor.Key()].Value != nil {
			t.Fatalf("queued replies were not independently ordered: %+v %+v", row.Events[early], row.Events[late])
		}
		reservation := reserve(row, late)
		authorize(reservation)
		if err := rt.owner.launchUpdate(ctx, reservation, assignment.AttemptFinished, "", "", nativeID, assignment.TurnWaiting, true); err != nil {
			t.Fatal(err)
		}
		settleRecipientState(t, writer.state, laterRec, assignment.EventDelivered)
		if writer.state.Records[slackCursor.Key()].Value != nil {
			t.Fatal("later delivery skipped the open earlier reply")
		}
		lateAck := reconstore.WorkAck{Stream: slack, Event: late}
		lateRow := writer.state.Records[lateAck.Key()]
		if got, ok := lateRow.Value.(reconstore.WorkAck); !ok || got.State != assignment.EventDelivered {
			t.Fatal("Slack delivery lacked exact acknowledgment in its own stream")
		}
		var historical reconstore.WorkAck
		if scenario == "legacy" {
			// Restore the earlier store format with a high mixed cursor and an
			// exact Slack acknowledgment filed under the forge stream.
			historical = lateRow.Value.(reconstore.WorkAck)
			historical.Stream = forge
			writer.state.Records[historical.Key()] = reconstore.Row{Value: historical, Version: 1}
			delete(writer.state.Records, lateAck.Key())
		}
		restart()
		for range 2 {
			if err := rt.executeMember(ctx, authorFeed); err != nil {
				t.Fatal(err)
			}
		}
		settleRecipientState(t, writer.state, earlyRec, assignment.EventDelivered)
		if got, ok := writer.state.Records[slackCursor.Key()].Value.(reconstore.ApplicationCursor); !ok ||
			got.Covered != row.Events[late].Sequence || got.Ack != lateAck.Key().ID ||
			writer.state.Records[forgeCursor.Key()] != mixed || writer.state.Records[lateAck.Key()] != lateRow {
			t.Fatalf("exact Slack progress did not recover independently: %+v", got)
		}
		if scenario == "legacy" && writer.state.Records[historical.Key()].Value != historical {
			t.Fatal("legacy exact acknowledgment was modified")
		}
		return
	}
	if continuation == "first-pull" {
		// Restore an on-disk child order from the old comment-ID domain.
		legacy := writer.state.Assignments[childKey]
		legacy.RevisionOrder = uint64(approval.ID)
		writer.state.Assignments[childKey] = legacy
		parentRow := writer.state.Assignments[parent]
		link := parentRow.PlanLinks[1]
		link.ChildReadOrder = 0
		parentRow.PlanLinks[1] = link
		writer.state.Assignments[parent] = parentRow

		pr := remotePR{Number: 31, State: "open", Body: "Issue: Closes #7"}
		pr.Head.SHA, pr.Base.SHA, pr.User.Login = head, base, author.Reviewer
		changedFiles := 1
		pr.ChangedFiles = &changedFiles
		pullDetails[31] = pr
		other := pr
		other.Number = 32
		pullDetails[32] = other
		for _, scenario := range []string{"incomplete", "ambiguous", "mismatched detail"} {
			pulls = []remotePR{pr}
			pullDetails[31] = pr
			pullsUnavailable = scenario == "incomplete"
			switch scenario {
			case "ambiguous":
				pulls = append(pulls, other)
			case "mismatched detail":
				wrong := pr
				wrong.Body = "Issue: Closes #9"
				pullDetails[31] = wrong
			}
			if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
				t.Fatal(scenario, err)
			}
			if current := writer.state.Assignments[childKey]; current.Binding != (assignment.PRBinding{}) ||
				current.Authority != legacy.Authority || len(current.Attempts) != 1 {
				t.Fatalf("%s changed the linked child: %+v", scenario, current)
			}
		}
		pullsUnavailable = false
		pulls, pullDetails[31] = []remotePR{pr}, pr
		parentRow = writer.state.Assignments[parent]
		parentProof, _, _, err := rt.readRoleProof(ctx, x.f, parent, parentRow.Authority)
		if err != nil {
			t.Fatal(err)
		}
		older := rt.planApproval(ctx, parentRow, parentProof.plan)
		if older.Implementation == nil || older.ChildReadOrder == 0 {
			t.Fatal("expected a complete child binding proof before the overlap")
		}
		// A later overlapping child read supersedes the older result even
		// when the newer one cannot prove a positive binding.
		pullsUnavailable = true
		if newer := rt.planApproval(ctx, parentRow, parentProof.plan); newer.Implementation != nil {
			t.Fatal("incomplete discovery unexpectedly verified a child binding")
		}
		if err := rt.owner.linkApprovedPlan(ctx, older, reconstore.ReadToken{}); !errors.Is(err, reconstore.ErrConflict) {
			t.Fatalf("older overlapping child read changed the binding: %v", err)
		}
		pullsUnavailable = false
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal("bind newly discovered pull", err)
		}
		child = writer.state.Assignments[childKey]
		retainedLink := writer.state.Assignments[parent].PlanLinks[1]
		if child.Key != legacy.Key || child.Generation != legacy.Generation || child.Authority != legacy.Authority ||
			child.Binding.Subject.Number != 31 || child.Binding.Head != head ||
			child.RevisionOrder == legacy.RevisionOrder || retainedLink.ChildReadOrder != child.RevisionOrder ||
			retainedLink.Sequence != link.Sequence || len(child.Attempts) != 1 {
			t.Fatalf("verified child binding was not applied independently of the approval: %+v %+v", child, retainedLink)
		}
		restart()
		extra = []message{followup}
		followupRec := capture(authorFeed, followup)
		admit(authorFeed)
		if err := rt.executeMember(ctx, authorFeed); err == nil || !errors.Is(err, changed) || strings.Count(calls(), "ran") != 2 {
			t.Fatalf("wrong checkout head released linked follow-up, err=%v calls=%q", err, calls())
		}
		sbx := filepath.Join(x.f.dir, "sbx")
		script, err := os.ReadFile(sbx)
		if err != nil {
			t.Fatal(err)
		}
		updated := strings.Replace(string(script), " "+base+" ;;", " "+head+" ;;", 1)
		if updated == string(script) {
			t.Fatal("expected to install a fake checkout head for the author")
		}
		if err := os.WriteFile(sbx, []byte(updated), 0700); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := rt.executeMember(ctx, authorFeed); err != nil {
				t.Fatal("exact-head linked follow-up", err)
			}
		}
		if got := writer.state.Records[followupRec.Key()].Value.(reconstore.Recipient); got.State != assignment.EventDelivered ||
			strings.Count(calls(), "ran") != 3 || len(writer.state.Assignments[childKey].Attempts) != 2 {
			t.Fatalf("expected one new exact-head launch, recipient=%+v calls=%q", got, calls())
		}
		return
	}
	extra = []message{followup, wrongSender}
	for _, invalid := range []message{wrongSender, wrongThread} {
		ref := slackReviewEvent(childKey.Member, slackSource(author, invalid))
		if _, _, _, err := rt.readAdditionalTrigger(ctx, authorFeed, child, ref, nil); err == nil {
			t.Fatalf("wrong sender or thread verified at release: %+v", invalid)
		}
	}
	followupRec := capture(authorFeed, followup)
	admit(authorFeed)
	followupRef := slackReviewEvent(childKey.Member, slackSource(author, followup))
	child = writer.state.Assignments[childKey]
	if child.Events[followupRef].State != assignment.EventQueued || child.Authority.Recipient.Source.Forge.ID != uint64(approval.ID) ||
		child.SlackAuthority.Revision != authorRec.Delivery.Revision {
		t.Fatal("admission did not preserve the three independent sources")
	}
	if continuation != "resume" {
		var reserved bool
		writer.fault = func(delta reconstore.Delta) error {
			for _, attempt := range delta.Assignments[childKey].Attempts {
				if attempt.State == assignment.AttemptReserved && len(attempt.Reservation.Events) == 1 && attempt.Reservation.Events[0] == followupRef {
					reserved = true
					if continuation == "edit-approval" {
						approval.Updated = approval.Updated.Add(time.Second)
					} else {
						approved = false
					}
				}
			}
			return nil
		}
		if err := rt.executeMember(ctx, authorFeed); err == nil || !reserved || strings.Count(calls(), "ran") != 2 {
			t.Fatalf("modified decision released reserved continuation, reserved=%t calls=%q err=%v", reserved, calls(), err)
		}
		writer.fault = nil
		if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
			t.Fatal(err)
		}
		restart()
		if err := rt.executeMember(ctx, authorFeed); err != nil || strings.Count(calls(), "ran") != 2 {
			t.Fatalf("withdrawn continuation replayed across restart, calls=%q err=%v", calls(), err)
		}
		if got := writer.state.Records[followupRec.Key()].Value.(reconstore.Recipient); got.State != assignment.EventRejected {
			t.Fatalf("withdrawal did not settle the unstarted successor: %+v", got)
		}
		approved = true
		approval.ID++
		approval.URL = fmt.Sprintf("https://github.com/sample/service/issues/7#issuecomment-%d", approval.ID)
		approval.Created = approval.Updated.Add(time.Second)
		approval.Updated = approval.Created
		for range 2 {
			if err := rt.owner.reconcileExact(ctx, s, pin, target, nil); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, authorFeed); err != nil {
				t.Fatal(err)
			}
		}
		child = writer.state.Assignments[childKey]
		if strings.Count(calls(), "ran") != 3 || child.Generation != 1 || child.Events[followupRef].State != assignment.EventRejected ||
			child.Authority.Recipient.Source.Forge.ID != uint64(approval.ID) || child.Events[child.Authority].State != assignment.EventDelivered {
			t.Fatalf("reapproval did not deliver just its new exact decision, calls=%q child=%+v", calls(), child)
		}
		return
	}
	for range 2 {
		if err := rt.executeMember(ctx, authorFeed); err != nil {
			t.Fatal(err)
		}
	}
	arguments, _ := os.ReadFile(filepath.Join(x.f.dir, "args"))
	prompts, _ = os.ReadFile(filepath.Join(x.f.dir, "prompts"))
	if strings.Count(calls(), "ran") != 3 || strings.Count(string(arguments), "--resume 11111111-2222-4333-8444-555555555555") != 1 ||
		!strings.Contains(string(prompts), "Slack follow-up "+followup.Ts) ||
		writer.state.Records[followupRec.Key()].Value.(reconstore.Recipient).State != assignment.EventDelivered {
		t.Fatalf("expected one exact same-session continuation, calls=%q args=%q", calls(), arguments)
	}
}

func assertSinceEditArchive(t *testing.T, writer *reconciliationFixtureWriter, current assignment.Assignment, old assignment.Reservation) {
	t.Helper()
	// The production archive codec validates the linked aggregate and its
	// retained attempts without depending on the in-memory writer's rows.
	state := reconstore.State{Metadata: writer.state.Metadata, State: writer.state.State}
	state.Metadata.Schema = reconstore.SchemaVersion
	body, err := reconstore.EncodeImport(state, writer.sequence)
	if err != nil {
		t.Fatalf("edited activation cannot be encoded durably: %v", err)
	}
	var image struct {
		Data struct {
			Rows []struct {
				Key     reconstore.RecordKey
				Payload struct {
					Grant          assignment.GrantRevision
					SlackAuthority assignment.EventRef
					RevisionOrder  uint64
					Attempts       []struct{ Value assignment.Attempt }
				}
			}
		}
	}
	if err := json.Unmarshal(body, &image); err != nil {
		t.Fatal(err)
	}
	for _, row := range image.Data.Rows {
		if row.Key.Kind != "assignment" || row.Key.ID != current.Key.ID() {
			continue
		}
		saved := row.Payload
		if saved.Grant != current.Grant || saved.SlackAuthority != current.SlackAuthority || saved.RevisionOrder != current.RevisionOrder {
			t.Fatal("archive lost the edited source, stable grant or child read order")
		}
		if old.Assignment == (assignment.AssignmentKey{}) {
			return
		}
		for _, attempt := range saved.Attempts {
			a := attempt.Value
			if a.Reservation.LaunchID() == old.LaunchID() && a.Reservation.SlackAuthority == old.SlackAuthority &&
				a.State == assignment.AttemptRejected {
				return
			}
		}
		t.Fatal("archive lost the fenced reservation and its original exact ref")
	}
	t.Fatal("archive lost the linked child assignment")
}

func setupSecondNativeRoleGuest(t *testing.T, x *slackReviewFixture, reviewer, author Policy) {
	t.Helper()
	roster := map[string]any{}
	for _, p := range []Policy{reviewer, author} {
		roster[p.Handle] = map[string]string{"sandbox": p.Guest, "sandboxId": p.SandboxID, "repository": p.Repo,
			"runtime": p.Runtime, "role": p.Role, "githubApp": p.Reviewer, "slackBotUser": p.Bot}
	}
	x.write("team/agents.json", roster)
	path := filepath.Join(x.f.dir, "sbx")
	sbx, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(string(sbx), `"status":"running"}]'`, `"status":"running"},{"name":"author-box","id":"author-pin","status":"running"}]'`, 1)
	script = strings.Replace(script, " echo ran", ` printf '%s\n' "$prompt" >> "$HOME/prompts"
 case "$*" in
 *'--name author-box '*)
 echo ran >> "$HOME/calls"
 echo '{"type":"system","subtype":"init","session_id":"11111111-2222-4333-8444-555555555555"}'
 printf '%s\n' "$*" >> "$HOME/args"
 echo '{"type":"result","subtype":"success","result":"OLYMPUS WAITING"}'
 exit 0 ;;
 esac
 echo ran`, 1)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}
