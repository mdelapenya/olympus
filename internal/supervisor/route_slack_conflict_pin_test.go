package supervisor

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func conflictIssueGrant(x *slackReviewFixture, m message) SessionGrant {
	return SessionGrant{
		Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: "implementation", Scope: "local",
		Issue: 31, Head: x.rows[0].Head.SHA, Sender: m.User, Request: m.Ts, Workdir: "/work", TeamDir: "/team",
	}
}

func assertConflictPinArchive(t *testing.T, writer *reconciliationFixtureWriter) {
	t.Helper()
	state, _, err := writer.Snapshot(t.Context(), reconstore.Scope{All: true})
	if err != nil {
		t.Fatal(err)
	}
	state.Metadata.Schema = reconstore.SchemaVersion
	// Validate the stored inputs and attempts independently of the fixture's
	// synthetic transport checkpoints.
	for key, row := range state.Records {
		switch record := row.Value.(type) {
		case reconstore.Recipient:
		case reconstore.Delivery:
			// The fixture writer omits the digest that the SQL fan-out adapter
			// computes from the original one-member batch.
			if len(record.Recipients) != 1 {
				t.Fatal("expected a single addressed member")
			}
			initial := reconstore.Recipient{Delivery: record.Delivery, Member: record.Recipients[0], State: assignment.EventPending,
				Reason: "pending-slack-classification"}
			payload, err := json.Marshal([]reconstore.Recipient{initial})
			if err != nil {
				t.Fatal(err)
			}
			record.FanoutDigest = sha256.Sum256(payload)
			row.Value = record
			state.Records[key] = row
		default:
			delete(state.Records, key)
		}
	}
	if _, err := reconstore.EncodeImport(state, writer.sequence); err != nil {
		t.Fatalf("the stored conflict outcome is invalid: %v", err)
	}
}

func TestConflictPinReviewText(t *testing.T) {
	for _, test := range []struct {
		name      string
		change    func(*slackReviewFixture, message, SessionGrant) SessionGrant
		conflicts bool
	}{
		{name: "local implementation author", conflicts: true},
		{name: "team plan author", conflicts: true, change: func(_ *slackReviewFixture, _ message, g SessionGrant) SessionGrant {
			g.Phase, g.Scope = "plan", "team"
			return g
		}},
		{name: "local plan reviewer", conflicts: true, change: func(_ *slackReviewFixture, _ message, g SessionGrant) SessionGrant {
			g.Role, g.Phase = "reviewer", "plan"
			return g
		}},
		{name: "distinct timestamp", change: func(_ *slackReviewFixture, _ message, g SessionGrant) SessionGrant {
			g.Request = "103.1"
			return g
		}},
		{name: "unrelated sender", change: func(_ *slackReviewFixture, _ message, g SessionGrant) SessionGrant {
			g.Sender = "U5"
			return g
		}},
		{name: "since grant is not an exact pin", change: func(_ *slackReviewFixture, _ message, g SessionGrant) SessionGrant {
			g.Request, g.Since = "", "100.1"
			return g
		}},
		{name: "compatible team implementation reviewer", change: func(x *slackReviewFixture, m message, _ SessionGrant) SessionGrant {
			return reviewPinFixture(x, m, "team")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			m := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
			g := conflictIssueGrant(x, m)
			if test.change != nil {
				g = test.change(x, m, g)
			}
			x.write("session.json", g)
			observed, err := selectedSessionConfig(x.f.dir, x.Policy)
			if err != nil || observed == nil || *observed != g {
				t.Fatalf("invalid fixture pin: %+v, %v", observed, err)
			}

			key := routeRecipient(rt.owner.member(x.Policy.Handle), x.Policy, m).Key()
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			before := writer.state.Records[key]
			if test.conflicts {
				got := before.Value.(reconstore.Recipient)
				if got.State != assignment.EventRejected || got.Reason != "work-pin-target-mismatch" ||
					got.Proof == (assignment.Digest{}) || len(writer.state.Assignments) != 0 {
					t.Fatalf("conflicting issue pin admitted PR work: %+v", got)
				}
			} else if row := followupRow(t, writer); row.Key.Target.Kind != assignment.PR || row.Key.Target.Number != 31 ||
				row.Events[row.Authority].State != assignment.EventQueued {
				t.Fatalf("independent team review was not queued: %+v", row)
			}

			rt = reopen()
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if test.conflicts {
				followupStarts(t, x, 0)
				if got := writer.state.Records[key]; got != before || len(writer.state.Assignments) != 0 {
					t.Fatalf("replayed conflict changed the exact disposition: %+v", got)
				}
				assertConflictPinArchive(t, writer)
			} else {
				followupStarts(t, x, 1)
				if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != assignment.EventDelivered {
					t.Fatalf("independent team review did not deliver exact recipient: %+v", got)
				}
			}
		})
	}
}

func TestConflictPinReviewRelease(t *testing.T) {
	for _, install := range []string{"before-preflight", "after-reservation", "queued-slack-followup"} {
		t.Run(install, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			routeRuntimeMarker(t, x, "OLYMPUS WAITING")
			root := message{Ts: slackReviewTS, User: "U1", Text: x.text, ReplyCountKnown: true}
			followup := message{Ts: "104.1", Thread: root.Ts, User: root.User, Text: "<@U2> Please continue the review."}
			visible := false
			routeSlackFixture(t, x, func() []message {
				m := root
				if visible {
					m.Replies, m.LatestReply = 1, followup.Ts
				}
				return []message{m}
			}, func(string) []message {
				if visible {
					return []message{root, followup}
				}
				return []message{root}
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			starts, input := 0, root
			if install == "queued-slack-followup" {
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
				starts, input, visible = 1, followup, true
				if err := rt.slackPass(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			before := followupRow(t, writer)
			ref := slackReviewEvent(before.Key.Member, slackSource(x.Policy, input))
			key := assignmentRecipient(ref).Key()
			rec := writer.state.Records[key]
			if before.Events[ref].State != assignment.EventQueued || rec.Value.(reconstore.Recipient).State != assignment.EventQueued {
				t.Fatalf("exact PR input was not queued: %+v, %+v", before.Events[ref], rec)
			}

			g := conflictIssueGrant(x, input)
			installed := false
			if install == "after-reservation" {
				transport := x.svc.client.Transport
				x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if !installed && req.URL.Path == "/repos/sample/service/pulls/31" {
						for _, attempt := range writer.state.Assignments[before.Key].Attempts {
							if attempt.State == assignment.AttemptReserved {
								x.write("session.json", g)
								installed = true
							}
						}
					}
					return transport.RoundTrip(req)
				})
			} else {
				x.write("session.json", g)
				installed = true
			}

			for range 2 {
				if err := rt.executeMember(ctx, x.f); !installed || !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("team review did not observe the incompatible issue pin: installed=%t error=%v", installed, err)
				}
				followupStarts(t, x, starts)
				after := followupRow(t, writer)
				newAttempts := 0
				for id, attempt := range after.Attempts {
					if _, old := before.Attempts[id]; old {
						continue
					}
					newAttempts++
					if attempt.State != assignment.AttemptRejected || attempt.Reason != "local-release-changed" ||
						attempt.Evidence[assignment.AttemptRejected] == (assignment.Digest{}) ||
						attempt.Evidence[assignment.AttemptStarting] != (assignment.Digest{}) {
						t.Fatalf("unexpected durable release disposition: %+v", attempt)
					}
				}
				if got := writer.state.Records[key]; got != rec || after.Events[ref].State != assignment.EventQueued {
					t.Fatalf("held PR delivery changed: %+v, %+v", got, after.Events[ref])
				}
				want := 0
				if install == "after-reservation" {
					want = 1
				}
				if newAttempts != want {
					t.Fatalf("unexpected pre-start attempt count %d, want %d", newAttempts, want)
				}
				rt = reopen()
			}
			assertConflictPinArchive(t, writer)
			if err := os.Remove(filepath.Join(x.f.dir, "session.json")); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			followupStarts(t, x, starts+1)
			if got := writer.state.Records[key].Value.(reconstore.Recipient); got.State != assignment.EventDelivered {
				t.Fatalf("review did not resume once the conflicting pin was removed: %+v", got)
			}
		})
	}
}
