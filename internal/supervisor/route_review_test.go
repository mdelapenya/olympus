package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestRouteDelegatedReviewAuthorContinuation(t *testing.T) {
	for _, action := range []string{"valid", "removed header", "removed roster", "wrong actor", "edited", "deleted"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			routeRuntimeMarker(t, x, "OLYMPUS WAITING")
			x.native.Operator = Candidate{Bot: "U8", Login: "coordinator[bot]"}
			x.write("review-sessions.json", x.native)
			x.write("mentions.json", mentionConfig{Since: "2.0", Senders: []string{"U8", "U9"}})
			x.rows[0].Body = "Reviewers: @reader\nOperator: @coordinator"
			origin := message{Ts: slackReviewTS, User: "U8", Text: "<@U2> resume review #31", ReplyCountKnown: true}
			reply := message{Ts: "104.1", Thread: slackReviewTS, User: "U1", Text: "<@U2> I clarified the tests."}
			visible := false
			routeSlackFixture(t, x, func() []message { return []message{origin} }, func(string) []message {
				if visible {
					return []message{origin, reply}
				}
				return []message{origin}
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, 1)
			initial := followupRow(t, writer)
			rt = reopen()
			visible = true
			if action == "wrong actor" {
				reply.User = "U9"
			}
			ref := slackReviewEvent(initial.Key.Member, slackSource(x.Policy, reply))
			if _, err := rt.slackEngine(x.f).captureSlack(ctx, x.svc, reply); err != nil {
				t.Fatal(err)
			}
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if action != "wrong actor" && followupRow(t, writer).Events[ref].State != assignment.EventQueued {
				t.Fatal("author continuation did not queue under original delegation")
			}
			rt.owner.writer = &teamReleaseWriter{Writer: writer, onReserved: func() {
				switch action {
				case "removed header":
					x.rows[0].Body = "Reviewers: @reader"
				case "removed roster":
					x.write("mentions.json", mentionConfig{Since: "2.0"})
				case "edited":
					reply.EditTS, reply.Text = "105.1", "<@U2> This is a different reply."
				case "deleted":
					visible = false
				}
			}}
			err := rt.executeMember(ctx, x.f)
			if action != "valid" {
				followupStarts(t, x, 1)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			row := followupRow(t, writer)
			if row.Grant != initial.Grant || row.Authority != initial.Authority ||
				row.Events[ref].State != assignment.EventDelivered ||
				!strings.Contains(followupStarts(t, x, 2), "exec resume --json "+nativeID) {
				t.Fatal("valid reply did not complete in the original delegated review session")
			}
		})
	}
}

func TestRouteReviewDiscussionBaselineBeforeExecution(t *testing.T) {
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	broken := true
	transport := x.svc.client.Transport
	var comments []feedback
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/issues/31/comments" {
			if broken {
				return nil, unavailable
			}
			raw, err := json.Marshal(append([]feedback{}, comments...))
			return response(string(raw)), err
		}
		return transport.RoundTrip(req)
	})
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(ctx, x.f); !errors.Is(err, unavailable) {
		t.Fatalf("release during initial discussion outage: %v", err)
	}
	followupStarts(t, x, 0)
	before := followupRow(t, writer)
	if len(before.Attempts) != 0 {
		t.Fatal("unread baseline consumed a reservation")
	}
	rt = reopen()
	eligible := func(id int64, created time.Time) feedback {
		stamp := feedback{ID: id, URL: fmt.Sprintf("%s#issuecomment-%d", x.Policy.url(31), id),
			Body: "/olympus review " + before.Revision.Head + "\nPlease reconsider.", Created: created}
		stamp.User.Login = x.Policy.Author
		return stamp
	}
	comments = append(comments, eligible(550, time.Unix(400, 0).UTC()))
	broken = false
	authorized := false
	writer.fault = func(delta reconstore.Delta) error {
		for _, attempt := range delta.Assignments[before.Key].Attempts {
			if attempt.State != assignment.AttemptStarting {
				continue
			}
			authorized = true
			if attempt.Review == nil || len(attempt.Review.Discussion) != 1 || attempt.Review.Discussion[0].ID != 550 {
				t.Fatal("starting did not persist exact pre-launch discussion coverage")
			}
		}
		return nil
	}
	if err := rt.executeMember(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	writer.fault = nil
	if !authorized {
		t.Fatal("fixture did not observe durable authorization")
	}
	followupStarts(t, x, 1)
	comments = append(comments, eligible(551, time.Now().UTC().Add(time.Second)))
	for range 2 {
		if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
			t.Fatal(err)
		}
		if err := rt.executeMember(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	followupStarts(t, x, 2)
	row := followupRow(t, writer)
	for ref, event := range row.Events {
		if forge := ref.Recipient.Source.Forge; forge.Kind != "" && (forge.ID != 551 || event.State != assignment.EventDelivered) {
			t.Fatalf("discussion baseline credited the wrong event: %+v", event)
		}
	}
}

func TestRouteLegacyMissingDiscussionBoundary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		anchor    bool
		wantStart int
	}{
		{"verified provider verdict", true, 2},
		{"unknown boundary", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, 1)
			row := followupRow(t, writer)
			if len(x.posts) != 1 {
				t.Fatalf("fixture expected one exact review verdict, got %d", len(x.posts))
			}
			for id, attempt := range row.Attempts {
				attempt.Review.Discussion = nil
				if !tc.anchor {
					attempt.Progress = assignment.Digest{}
				}
				row.Attempts[id] = attempt
			}
			writer.state.Assignments[row.Key] = row
			rt = reopen()
			boundary := x.posts[0].Submitted
			var comments []feedback
			for i, offset := range []time.Duration{-time.Second, time.Second} {
				c := feedback{ID: int64(650 + i), URL: fmt.Sprintf("%s#issuecomment-%d", x.Policy.url(31), 650+i),
					Created: boundary.Add(offset), Body: "/olympus review " + row.Revision.Head + "\nI updated the tests."}
				c.User.Login = x.Policy.Author
				comments = append(comments, c)
			}
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/sample/service/issues/31/comments" {
					raw, err := json.Marshal(comments)
					return response(string(raw)), err
				}
				return transport.RoundTrip(req)
			})
			for range 2 {
				if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
					t.Fatal(err)
				}
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			followupStarts(t, x, tc.wantStart)
			got := followupRow(t, writer)
			for ref := range got.Events {
				if ref.Recipient.Source.Forge.ID == 650 {
					t.Fatal("historical comment crossed legacy recovery boundary")
				}
			}
		})
	}
}
