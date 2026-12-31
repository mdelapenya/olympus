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
)

const slackReviewTS = "102.1"

type slackReviewFixture struct {
	*wakeFixture
	marker                  string
	posts                   []feedback
	executions              []sessionTicket
	detailReads, slackReads int
	publishFixtureReview    bool
}

func newSlackReviewFixture(t *testing.T, text string) *slackReviewFixture {
	t.Helper()
	x := &slackReviewFixture{wakeFixture: newWakeFixture(t, "review"), marker: completeMarker}
	x.Journal = &Journal{Version: 1, Policy: x.Policy, feed: x.f, Jobs: map[int]*Job{}, Receipts: map[string]Receipt{}, Writes: map[string]string{}}
	x.f.config = mentionConfig{Since: "2.0"}
	x.text = text
	x.rows[0].Base.SHA = strings.Repeat("c", 40)
	x.now = func() time.Time { return time.Unix(110, 0).UTC() }
	x.launch = x.finishTicket
	var err error
	x.native, err = reviewConfig(x.f.dir, x.Policy)
	if err != nil || x.native == nil {
		t.Fatalf("load synthetic enrollment: %v", err)
	}
	x.f.github.state.Pending = map[string]githubWork{}
	x.f.github.state.High = map[string]int64{}
	x.svc.client.Transport = roundTrip(x.readProvider)
	return x
}

func (x *slackReviewFixture) readProvider(req *http.Request) (*http.Response, error) {
	switch req.URL.Path {
	case "/api/conversations.replies":
		x.slackReads++
	case "/repos/sample/service/pulls/31":
		x.detailReads++
	case "/repos/sample/service/pulls/31/reviews":
		data, err := json.Marshal(append([]feedback{}, x.posts...))
		return response(string(data)), err
	case "/api/conversations.history":
		x.t.Fatal("unexpected Slack history read")
	}
	return x.request(req)
}

func (x *slackReviewFixture) recordProviderReview(at time.Time) {
	row := feedback{
		ID: int64(76 + len(x.posts)), State: "CHANGES_REQUESTED",
		Commit: x.rows[0].Head.SHA, Submitted: at.UTC(),
	}
	row.User.Login = x.Policy.Reviewer
	x.posts = append(x.posts, row)
}

// Stub the detached runner at the existing launch seam. Feed the genuine
// terminal parser, then persist its result under the exact ticket identity.
func (x *slackReviewFixture) finishTicket(dir string, _ *os.File) error {
	var ticket sessionTicket
	if err := readPrivate(filepath.Join(dir, "session-ticket.json"), &ticket); err != nil {
		return err
	}
	g, err := ticketGrant(dir, x.Policy, ticket)
	if err != nil || g == nil {
		return fmt.Errorf("ticket grant: %v", err)
	}
	st, err := readSession(dir, x.Policy, *g)
	if err != nil {
		return err
	}
	st.Delivery, st.Event, st.Discussion = ticket.Delivery, ticket.Event, ticket.Discussion
	st.Started, st.Updated, st.Turns = time.Unix(103, 0), time.Now().UTC(), st.Turns+1
	stream := fmt.Sprintf("{\"type\":\"thread.started\",\"thread_id\":%q}\n{\"type\":\"item.completed\",\"item\":{\"type\":\"agent_message\",\"text\":%q}}\n", nativeID, x.marker)
	save := func() error {
		x.write("sessions/"+st.Assignment+".json", st)
		return nil
	}
	var summary string
	st.State, err = sessionEvents(strings.NewReader(stream), x.Policy.Runtime, &st, save, &summary)
	if err != nil {
		return err
	}
	x.executions = append(x.executions, ticket)
	if x.publishFixtureReview {
		x.recordProviderReview(time.Unix(105+int64(len(x.posts)), 0))
	}
	return save()
}

func (x *slackReviewFixture) startFromSlack() {
	x.t.Helper()
	var box inbox
	raw := fmt.Sprintf("{\"Refs\":[{\"Channel\":%q,\"Ts\":%q,\"Thread\":%q,\"User\":%q}]}", x.Policy.Channel, slackReviewTS, slackReviewTS, x.Policy.Sender)
	if err := json.Unmarshal([]byte(raw), &box); err != nil {
		x.t.Fatal(err)
	}
	ctx := x.t.Context()
	if err := x.receive(ctx, x.svc, x.f.config, box); err != nil {
		x.t.Fatalf("Slack receipt: %v", err)
	}
	if err := x.dispatchEvents(ctx, x.svc, x.f.dir); err != nil {
		x.t.Fatalf("Slack dispatch: %v", err)
	}
	if err := x.cycle(ctx); err != nil {
		x.t.Fatalf("initial scheduled pass: %v", err)
	}
	if len(x.executions) != 1 {
		x.t.Fatalf("first Slack turn count = %d, want 1", len(x.executions))
	}
	// A second pass checkpoints the completed Slack delivery in the journal.
	if err := x.dispatchEvents(ctx, x.svc, x.f.dir); err != nil {
		x.t.Fatalf("checkpoint completion: %v", err)
	}
	x.refreshReviews(x.f.dir)
	if err := x.save(); err != nil {
		x.t.Fatal(err)
	}
}

func (x *slackReviewFixture) restart() {
	x.t.Helper()
	var restored Journal
	var relay githubState
	if err := readPrivate(filepath.Join(x.f.dir, "journal.json"), &restored); err != nil {
		x.t.Fatal(err)
	}
	if err := readPrivate(x.f.github.path, &relay); err != nil {
		x.t.Fatal(err)
	}
	restored.launch, restored.feed = x.finishTicket, x.f
	x.engine.Journal = &restored
	x.f.github.state, x.f.cursor = relay, ""
}

func (x *slackReviewFixture) deliverGitHub(generation int64) {
	x.t.Helper()
	x.batch.Items[0].Generation = generation
	for range 2 {
		if err := x.f.github.accept(x.batch); err != nil {
			x.t.Fatal(err)
		}
		if err := x.run(); err != nil && !errors.Is(err, interrupted) {
			x.t.Fatalf("targeted GitHub wake: %v", err)
		}
	}
	// The production targeted runner revisits the retained item after launch.
	if err := x.run(); err != nil {
		x.t.Fatalf("GitHub wake did not settle: %v", err)
	}
}

func TestReconciliationSlackReviewNewHead(t *testing.T) {
	for _, test := range []struct {
		name, text string
		revoke     bool
		wantNew    int
	}{
		{name: "natural language review", text: "<@U2> Could you review the changes in https://github.com/sample/service/pull/31 when you have a moment?", wantNew: 1},
		{name: "directed review control", text: "<@U2> Please review #31", wantNew: 1},
		{name: "ordinary Slack control", text: "<@U2> How is your morning going?"},
		{name: "retirement control", text: "<@U2> Please review #31", revoke: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			x := newSlackReviewFixture(t, test.text)
			x.publishFixtureReview = test.name != "ordinary Slack control"
			x.startFromSlack()
			x.restart()
			x.refreshReviews(x.f.dir)
			initialTicket := x.executions[0]
			st := x.ThreadSessions[slackReviewTS]
			if initialTicket.Review != nil {
				st = x.ReviewSessions[31].Status
			}
			if st.State != "complete" || st.Turns != 1 {
				t.Fatalf("first turn did not finish: state=%q turns=%d", st.State, st.Turns)
			}
			t.Logf("restart retained state=%q turns=%d thread_pr=%d thread_issue=%d receipt_count=%d native_review_count=%d", st.State, st.Turns, st.PR, st.Issue, len(x.Receipts), len(x.ReviewSessions))
			// A removed reviewer may finish an old turn, but must never
			// regain authority from that completion or the saved session.
			if test.revoke {
				x.rows[0].Body = "Reviewers: @someone-else"
				x.deliverGitHub(1)
				if x.ReviewSessions[31].RetiredAt.IsZero() {
					t.Fatal("removal was not retained")
				}
				x.rows[0].Body = "Reviewers: @reader"
				x.restart()
			}
			x.rows[0].Head.SHA = base
			detailBefore := x.detailReads
			x.deliverGitHub(2)
			x.restart()
			x.deliverGitHub(2)
			x.deliverGitHub(3) // separately delivered hint for the same head
			if x.detailReads == detailBefore {
				t.Fatal("GitHub never observed the new head")
			}
			if err := x.cycle(t.Context()); err != nil {
				t.Fatalf("scheduled reconciliation: %v", err)
			}
			j := x.Jobs[31]
			if j == nil {
				j = &Job{}
			}
			newTurns := len(x.executions) - 1
			t.Logf("new head=%s detail_reads=%d slack_source_reads=%d new_launches=%d job_state=%q attempts=%d requests=%d", x.rows[0].Head.SHA, x.detailReads-detailBefore, x.slackReads, newTurns, j.Phase, j.Attempts, len(x.requests(x.now())))
			if newTurns != test.wantNew {
				t.Errorf("GitHub-only re-review starts = %d, want %d", newTurns, test.wantNew)
			}
			if newTurns == 1 && (x.executions[1].Review == nil || x.executions[1].Review.PR != 31 || x.executions[1].Review.Head != base) {
				t.Errorf("new ticket has no verified review of the new head: %+v", x.executions[1].Review)
			}
			if test.name == "ordinary Slack control" && (len(x.Receipts) != 0 || len(x.ReviewSessions) != 0 || st.PR != 0 || st.Issue != 0) {
				t.Error("ordinary conversation gained a review association")
			}
		})
	}
}

func TestReconciliationSlackReviewNewHeadLegacyRecovery(t *testing.T) {
	for _, test := range []struct {
		name, state                       string
		proof, retired, ambiguous, adopts bool
	}{
		{name: "verified waiting", state: "waiting", proof: true, adopts: true},
		{name: "verified completion", state: "complete", proof: true, adopts: true},
		{name: "missing forge evidence", state: "waiting"},
		{name: "ambiguous source", state: "waiting", proof: true, ambiguous: true},
		{name: "prior bounded retirement", state: "waiting", proof: true, retired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			text := "<@U2> Please review https://github.com/sample/service/pull/31 at " + head
			if test.ambiguous {
				text += " and review #32"
			}
			x := newSlackReviewFixture(t, text)
			x.native.RecoverReview = slackReviewTS
			x.write("review-sessions.json", x.native)
			g := x.native.eventGrant(x.Policy, slackReviewTS)
			m := &Mention{
				Job:   Job{Request: slackReviewTS, Thread: slackReviewTS, Execution: key("mention", x.Policy.Workspace, x.Policy.Channel, x.Policy.Bot, slackReviewTS), Phase: "dispatched"},
				Actor: x.Policy.Sender, Digest: key(x.Policy.Sender, x.text),
			}
			st := SessionStatus{Assignment: g.id(x.Policy), Event: slackReviewTS, State: test.state, Turns: 1, Session: nativeID, Started: time.Unix(103, 0), Updated: time.Unix(110, 0)}
			x.Journal.Mentions = map[string]*Mention{slackReviewTS: m}
			x.Journal.ThreadSessions = map[string]SessionStatus{slackReviewTS: st}
			x.write("sessions/"+st.Assignment+".json", st)
			if test.proof {
				x.recordProviderReview(time.Unix(105, 0))
			}
			if test.retired {
				x.Jobs[31] = &Job{Pull: Pull{Number: 31, Head: head}, Phase: "retired", Revoked: true, RetiredAt: time.Unix(109, 0).UTC()}
			}
			x.rows[0].Head.SHA = base
			err := x.receive(t.Context(), x.svc, x.f.config, inbox{})
			adopted := x.ReviewSessions[31].Previous == nativeID
			t.Logf("provider_proof=%t recovery_state=%q adopted=%t recovery_error=%v", test.proof, test.state, adopted, err)
			if adopted != test.adopts {
				t.Errorf("legacy adoption = %t, want %t", adopted, test.adopts)
			}
			if adopted && err != nil {
				t.Fatal(err)
			}
			x.restart()
			x.deliverGitHub(2)
			if !test.adopts {
				if len(x.executions) != 0 {
					t.Errorf("ineligible legacy source started %d reviews", len(x.executions))
				}
				return
			}
			if !adopted {
				return
			}
			if len(x.executions) != 1 || x.executions[0].Previous != nativeID || x.executions[0].Review == nil || x.executions[0].Review.Head != base {
				t.Fatalf("adoption failed to resume exactly once on the current head: %v", x.executions)
			}
		})
	}
}
