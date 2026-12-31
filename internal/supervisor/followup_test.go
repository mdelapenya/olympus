package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func followupFixture(t *testing.T) (*selectedRuntime, *slackReviewFixture, *reconciliationFixtureWriter, func() *selectedRuntime) {
	t.Helper()
	writer := newReconciliationFixtureWriter()
	rt, x := runtimeFixture(t, writer, "active")
	reopen := func() *selectedRuntime {
		t.Helper()
		next, err := newSelectedRuntime(rt.root, rt.selector, rt.config,
			map[string]*channelGroup{"fixture": {members: []*subscription{x.f}}}, writer)
		if err != nil {
			t.Fatal(err)
		}
		next.client = rt.client
		x.f.github.reconciliation = next.owner
		return next
	}
	return rt, x, writer, reopen
}

func followupRow(t *testing.T, w *reconciliationFixtureWriter) assignment.Assignment {
	t.Helper()
	if len(w.state.Assignments) != 1 {
		t.Fatalf("got %d assignments, want exactly one", len(w.state.Assignments))
	}
	for _, row := range w.state.Assignments {
		return row
	}
	panic("unreachable")
}

func followupStarts(t *testing.T, x *slackReviewFixture, n int) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(x.f.dir, "calls"))
	if n == 0 && os.IsNotExist(err) {
		return ""
	}
	if err != nil || strings.Count("\n"+string(raw), "\nran") != n {
		t.Fatalf("start log %q, err=%v, want %d starts", raw, err, n)
	}
	return string(raw)
}

func TestFollowSlackSameHeadAndExactNativeResume(t *testing.T) {
	for _, ask := range []string{"<@U2> Please review #31", "<@U2> I clarified the behavior in the tests."} {
		t.Run(ask, func(t *testing.T) {
			rt, x, w, reopen := followupFixture(t)
			path := filepath.Join(x.f.dir, "sbx")
			script, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			raw := strings.ReplaceAll(string(script), `echo ran >> "$HOME/calls"`, `printf 'ran %s\n' "$*" >> "$HOME/calls"`)
			raw = strings.ReplaceAll(raw, `echo '{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS COMPLETE"}}'`, `result=WAITING
 case "$7" in */threads/*) result=COMPLETE ;; esac
 printf '{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS %s"}}\n' "$result"`)
			if err := os.WriteFile(path, []byte(raw), 0700); err != nil {
				t.Fatal(err)
			}

			root := message{Ts: slackReviewTS, User: "U1", Text: x.text}
			reply := message{Ts: "103.1", Thread: slackReviewTS, User: "U1", Text: ask}
			unbound := message{Ts: "104.1", User: "U1", Text: "<@U2> I clarified the behavior in the tests."}
			visible := false
			var lastReply message
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				var rows []message
				switch req.URL.Path {
				case "/api/conversations.history":
					rows = append(rows, root)
					if visible {
						rows = append(rows, unbound)
					}
				case "/api/conversations.replies":
					switch req.URL.Query().Get("ts") {
					case slackReviewTS:
						rows = append(rows, root)
						if visible {
							rows = append(rows, reply)
							if lastReply.Ts != "" {
								rows = append(rows, lastReply)
							}
						}
					case unbound.Ts:
						rows = append(rows, unbound)
					}
				default:
					return transport.RoundTrip(req)
				}
				var responseRows []any
				for _, row := range rows {
					responseRows = append(responseRows, struct {
						message
						Edited *struct{ Ts string } `json:"edited,omitempty"`
					}{row, followupTestEdit(row.EditTS)})
				}
				body, err := json.Marshal(map[string]any{"ok": true, "messages": responseRows})
				return response(string(body)), err
			})
			if err := rt.slackPass(t.Context(), x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(t.Context(), x.f); err != nil {
				t.Fatal(err)
			}
			first := followupRow(t, w)
			followupStarts(t, x, 1)
			visible = true
			x.write("mentions.json", mentionConfig{Since: "2.0", Senders: []string{"U8"}})
			rt = reopen()
			e := rt.slackEngine(x.f)
			for _, m := range []message{unbound, reply} {
				if _, err := e.captureSlack(t.Context(), x.svc, m); err != nil {
					t.Fatal(err)
				}
			}
			ctx := t.Context()
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil && !errors.Is(err, errExecutionProfile) {
				t.Fatal(err)
			}
			log := followupStarts(t, x, 2)
			last := followupRow(t, w)
			event := slackReviewEvent(last.Key.Member, slackSource(x.Policy, reply))
			unboundEvent := slackReviewEvent(last.Key.Member, slackSource(x.Policy, unbound))
			if first.Turn != assignment.TurnWaiting || last.Authority != first.Authority || last.Generation != first.Generation ||
				last.Events[event].State != assignment.EventDelivered || last.Events[unboundEvent].State != "" ||
				len(last.Attempts) != 2 || !strings.Contains(log, "exec resume --json "+nativeID) || !strings.Contains(log, "exact Slack follow-up "+reply.Ts) {
				t.Fatalf("incorrect exact continuation: first=%s event=%+v starts=%q", first.Turn, last.Events[event], log)
			}
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			allStarts := followupStarts(t, x, 3)
			threadStart, preserved := strings.CutPrefix(allStarts, log)
			workdir := x.native.eventGrant(x.Policy, unbound.Ts).Workdir
			if !preserved || !strings.Contains(threadStart, "--workdir "+workdir+" -- exec --json ") ||
				!strings.Contains(threadStart, "Read the exact Slack request "+unbound.Ts+" in channel "+x.Policy.Channel+" thread "+unbound.Ts) {
				t.Fatalf("ordinary Slack input did not start a separate thread: %q", threadStart)
			}

			rt = reopen()
			e = rt.slackEngine(x.f)
			if _, err := e.captureSlack(ctx, x.svc, unbound); err != nil {
				t.Fatal(err)
			}
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, 3)
			after := followupRow(t, w)
			if !completedNativeThread(w.state, unboundEvent) || len(after.Attempts) != 2 || after.Events[unboundEvent].State != "" {
				t.Fatal("duplicate ordinary Slack delivery changed the completed native thread or acquired review work")
			}

			reply.EditTS, reply.Text = "104.2", "<@U2> Please review #31. Edited."
			assertRejected := func(m message, reason string) {
				t.Helper()
				rec, err := e.captureSlack(ctx, x.svc, m)
				if err != nil {
					t.Fatal(err)
				}
				if err := rt.slackPass(ctx, x.f); err != nil {
					t.Fatal(err)
				}
				got := w.state.Records[rec.Key()].Value.(reconstore.Recipient)
				if got.State != assignment.EventRejected || got.Reason != reason {
					t.Fatalf("invalid follow-up disposition: %+v", got)
				}
			}
			assertRejected(reply, "review-source-already-delivered")
			x.rows[0].Body = "Reviewers: @someone-else"
			if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
				t.Fatal(err)
			}
			lastReply = message{Ts: "105.1", Thread: slackReviewTS, User: "U1", Text: "<@U2> Another update."}
			assertRejected(lastReply, "review-assignment-retired")
			_ = rt.executeMember(ctx, x.f)
			followupStarts(t, x, 3)
		})
	}
}

func completedNativeThread(state reconstore.State, ref assignment.EventRef) bool {
	source, member := ref.Recipient.Source.Slack, ref.Recipient.Member
	thread := assignment.ThreadKey{Member: member, Workspace: source.Workspace, Channel: source.Channel, Root: source.RootTS}
	recipient := assignmentRecipient(ref)
	intent := reconstore.ThreadEffect{Effect: assignment.Effect{EffectIntent: assignment.EffectIntent{Key: assignment.EffectKey{
		Thread: thread, Action: reconstore.NativeThreadAction, Events: []assignment.EventRef{ref},
		Destination: assignment.Destination{Member: member, Provider: "slack", Target: source.RootTS},
	}}}}
	current, _ := state.Records[recipient.Key()].Value.(reconstore.Recipient)
	effect, _ := state.Records[intent.Key()].Value.(reconstore.ThreadEffect)
	return effect.Effect.Authority == ref && effect.Effect.State == assignment.EffectConfirmed &&
		effect.Native != nil && effect.Native.Session == nativeID && !effect.Native.Waiting &&
		current.State == assignment.EventDelivered && current.Reason == "" &&
		current.Proof != (assignment.Digest{}) && current.Proof == effect.Effect.Proof
}

func followupTestEdit(ts string) *struct{ Ts string } {
	if ts == "" {
		return nil
	}
	return &struct{ Ts string }{ts}
}

func TestFollowRosterEditKeepsGrantAndHeadWake(t *testing.T) {
	rt, x, w, _ := followupFixture(t)
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	before := followupRow(t, w)
	x.write("mentions.json", mentionConfig{Since: "2.0", Senders: []string{"U8"}})
	policy := x.Policy
	policy.AdditionalAuthors[0] = Candidate{Login: "peer", Bot: "U7"}
	x.write("policy.json", policy)
	x.rows[0].Head.SHA = strings.Repeat("e", 40)
	if err := rt.owner.scanPulls(t.Context(), x.svc); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	after := followupRow(t, w)
	followupStarts(t, x, 2)
	if after.Grant != before.Grant || after.Generation != before.Generation || after.Revision.Head != x.rows[0].Head.SHA {
		t.Fatalf("head change displaced grant or generation")
	}
}

func TestFollowPrimaryOperatorNeedsBothExactEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name, header, sender string
		roster, want         bool
		onReserved           func(*slackReviewFixture)
	}{
		{"verified", "Operator: @coordinator", "U8", true, true, nil},
		{"missing-header", "", "U8", true, false, nil},
		{"different-header", "Operator: @another", "U8", true, false, nil},
		{"wrong-sender", "Operator: @coordinator", "U9", true, false, nil},
		{"removed-roster", "Operator: @coordinator", "U8", false, false, nil},
		{"header-removed-at-release", "Operator: @coordinator", "U8", true, false, func(x *slackReviewFixture) {
			x.rows[0].Body = "Reviewers: @reader"
		}},
		{"roster-removed-at-release", "Operator: @coordinator", "U8", true, false, func(x *slackReviewFixture) {
			x.write("mentions.json", mentionConfig{Since: "2.0"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, x, w, _ := followupFixture(t)
			cfg := mentionConfig{Since: "2.0"}
			if tc.roster {
				cfg.Senders = []string{"U8", "U9"}
			}
			x.write("mentions.json", cfg)
			x.native.Operator = Candidate{Bot: "U8", Login: "coordinator[bot]"}
			x.write("review-sessions.json", x.native)
			x.rows[0].Body = "Reviewers: @reader\n" + tc.header
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/conversations.history" || req.URL.Path == "/api/conversations.replies" {
					return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":%q,"text":"<@U2> resume review #31","reply_count":0}]}`, tc.sender)), nil
				}
				return transport.RoundTrip(req)
			})
			if err := rt.slackPass(t.Context(), x.f); err != nil {
				t.Fatal(err)
			}
			if tc.onReserved != nil {
				rt.owner.writer = &teamReleaseWriter{Writer: w, onReserved: func() { tc.onReserved(x) }}
			}
			_ = rt.executeMember(t.Context(), x.f)
			if tc.want {
				followupStarts(t, x, 1)
				if row := followupRow(t, w); row.Events[row.Authority].State != assignment.EventDelivered {
					t.Fatal("operator request was not delivered")
				}
			} else {
				followupStarts(t, x, 0)
			}
		})
	}
}

func TestFollowVerdictReadFailureRetriesFinishedAttempt(t *testing.T) {
	rt, x, w, reopen := followupFixture(t)
	reviews := 0
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/pulls/31/reviews" {
			reviews++
			if reviews == 2 {
				return nil, unavailable
			}
		}
		return transport.RoundTrip(req)
	})
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), x.f); !errors.Is(err, unavailable) {
		t.Fatalf("want unavailable terminal proof, got %v", err)
	}
	followupStarts(t, x, 1)
	pending := followupRow(t, w)
	if pending.Turn == assignment.TurnFinished || pending.Events[pending.Authority].State != assignment.EventDelivered {
		t.Fatalf("worker delivery and completion were confused")
	}
	rt = reopen()
	for range 2 {
		if err := rt.executeMember(t.Context(), x.f); err != nil {
			t.Fatal(err)
		}
	}
	followupStarts(t, x, 1)
	if row := followupRow(t, w); row.Turn != assignment.TurnFinished || len(row.Attempts) != 1 {
		t.Fatalf("exact finished attempt did not verify after restart: turn=%s, attempts=%d", row.Turn, len(row.Attempts))
	}
}

func TestFollowGitHubSameHeadDiscussionRetainsWakeOnReadError(t *testing.T) {
	rt, x, w, _ := followupFixture(t)
	comments := []feedback{}
	stalled := false
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/issues/31/comments" {
			if stalled {
				return nil, unavailable
			}
			raw, err := json.Marshal(comments)
			return response(string(raw)), err
		}
		return transport.RoundTrip(req)
	})
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	original := followupRow(t, w)
	for _, id := range []int64{550, 551} {
		comment := feedback{ID: id, URL: fmt.Sprintf("%s#issuecomment-%d", x.Policy.url(31), id),
			Body: "/olympus review " + original.Revision.Head + "\nI clarified the cases.", Created: time.Now().UTC().Add(time.Second)}
		comment.User.Login = x.Policy.Author
		if id == 551 {
			comment.User.Login = "unrelated"
		}
		comments = append(comments, comment)
	}
	x.batch.Items[0].Generation++
	if err := x.f.github.acceptContext(t.Context(), x.batch); err != nil {
		t.Fatal(err)
	}
	stalled = true
	if err := rt.owner.scanPulls(t.Context(), x.svc); err == nil {
		t.Fatal("matching wake completed while discussion reads failed")
	}
	if err := x.f.github.completeSelected(t.Context(), x.Policy.Handle, x.Policy.Repo); err != nil || len(x.f.github.state.Pending) == 0 {
		t.Fatalf("unknown discussion dropped an exact wake: %v", err)
	}
	stalled = false
	for range 2 {
		if err := rt.owner.scanPulls(t.Context(), x.svc); err != nil {
			t.Fatal(err)
		}
		if err := rt.executeMember(t.Context(), x.f); err != nil {
			t.Fatal(err)
		}
	}
	row := followupRow(t, w)
	followupStarts(t, x, 2)
	if len(row.Events) != 2 || row.Authority != original.Authority || row.Generation != original.Generation {
		t.Fatal("discussion replay, unrelated author or authority replacement")
	}
}

type followupStartWriter struct {
	*reconciliationFixtureWriter
	reservation             assignment.Reservation
	afterStartAuthorization func(context.Context, reconstore.ChangeID) error
}

func (w followupStartWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	a := w.reservation
	if delta.Assignments[a.Assignment].Attempts[a.LaunchID()].State != assignment.AttemptStarting {
		return w.reconciliationFixtureWriter.Apply(ctx, id, expect, delta)
	}
	// The production writer evaluates the inhibitor in its launch transaction.
	// Keep the same condition in this in-memory writer used for process barriers.
	if !executableMember(w.state, a.Assignment, a.LaunchID()) {
		return reconstore.CommitReceipt{}, reconstore.ErrConflict
	}
	receipt, err := w.reconciliationFixtureWriter.Apply(ctx, id, expect, delta)
	if err == nil && w.afterStartAuthorization != nil {
		err = w.afterStartAuthorization(ctx, id)
	}
	return receipt, err
}

func TestFollowInhibitorOrderingAtStartBoundary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantStart bool
		wantErr   error
	}{
		{"inhibitor-first", false, reconstore.ErrConflict},
		{"starting-first", true, nil},
		{"expired-after-authorization", false, changed},
		{"unknown-with-receipt", true, nil},
		{"unknown-without-receipt", false, reconstore.ErrUnknownCommit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExecutionFixture(t)
			a := x.res
			dir := x.x.f.dir
			path := filepath.Join(dir, "starts")
			cmd := exec.Command("/bin/sh", "-c", `printf 'start\n' >> "$1"`, "sh", path)
			inhibitor := reconstore.Inhibitor{Fence: x.k.Fence(), Entries: []reconstore.Revocation{{Observation: assignment.Observation{
				Scope: x.k.Fence(), Key: assignment.ObservationKey{Stream: "fixture-detail", Sequence: 999},
				OrderDomain: "fixture-detail", Order: 999, Status: assignment.Removed, Proof: assignment.Digest{99},
			}}}}
			ingress := func(ctx context.Context) error {
				_, err := x.reconciliationFixtureWriter.Apply(ctx, reconstore.ChangeID{99}, reconstore.Expect{VersionSet: reconstore.VersionSet{
					Epoch: 1, Records: map[reconstore.RecordKey]assignment.Version{inhibitor.Key(): 0},
				}}, reconstore.Delta{Records: []reconstore.Row{{Value: inhibitor, Version: 1}}})
				return err
			}
			x.writer = followupStartWriter{x.reconciliationFixtureWriter, a, func(ctx context.Context, id reconstore.ChangeID) error {
				if cmd.Process != nil {
					t.Fatal("local Start occurred before durable authorization")
				}
				switch tc.name {
				case "starting-first":
					if err := ingress(ctx); err != nil {
						return err
					}
					wait, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
					defer cancel()
					if err := x.drainRetirements(wait, x.k.Member); !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("retirement bypassed the authorization gate: %v", err)
					}
				case "expired-after-authorization":
					<-ctx.Done()
				case "unknown-without-receipt":
					delete(x.receipts, id)
					return reconstore.ErrUnknownCommit
				case "unknown-with-receipt":
					return reconstore.ErrUnknownCommit
				}
				return nil
			}}
			prepare := func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
				proof, err := x.releaseProof(ctx, a)
				if tc.name == "inhibitor-first" {
					err = errors.Join(err, ingress(ctx))
				}
				if tc.name == "expired-after-authorization" {
					proof.facts.ReadAt = proof.facts.ReadAt.Add(-4500 * time.Millisecond)
				}
				return proof, err
			}
			err := x.startSelected(t.Context(), dir, x.g, a, prepare, cmd)
			if !errors.Is(err, tc.wantErr) || (cmd.Process != nil) != tc.wantStart {
				t.Fatalf("start=%t err=%v, want start=%t err=%v", cmd.Process != nil, err, tc.wantStart, tc.wantErr)
			}
			if tc.wantStart && cmd.Wait() != nil {
				t.Fatal("synthetic process did not finish")
			}
			log, readErr := os.ReadFile(path)
			if tc.wantStart && (readErr != nil || string(log) != "start\n") ||
				!tc.wantStart && !os.IsNotExist(readErr) {
				t.Fatalf("unexpected start log %q, err=%v", log, readErr)
			}
			if tc.name != "starting-first" && tc.name != "inhibitor-first" {
				return
			}
			if err := x.drainRetirements(t.Context(), x.k.Member); err != nil {
				t.Fatal(err)
			}
			if tc.wantStart {
				if err := x.launchUpdate(t.Context(), a, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); err != nil {
					t.Fatal(err)
				}
			}
			row := x.state.Assignments[x.k]
			if !row.Retired || row.Turn == assignment.TurnFinished || len(row.Effects) != 0 {
				t.Fatal("retirement did not fence later progress and effects")
			}
			again := exec.Command("/bin/sh", "-c", "exit 0")
			if err := x.startSelected(t.Context(), dir, x.g, a, prepare, again); err == nil || again.Process != nil {
				t.Fatal("retired generation started again")
			}
		})
	}
}

func TestFollowNativeResumeRequiresSameVerifiedLineage(t *testing.T) {
	a := assignment.Reservation{
		Assignment: assignment.AssignmentKey{Member: assignment.MemberKey{Installation: "fixture", Member: "reviewer"}},
		Generation: 1, Revision: assignment.Revision{Head: head, Base: base}, Grant: assignment.GrantRevision{1},
		Sandbox: "sandbox", Boot: "boot", Checkout: "/review",
	}
	attempt := assignment.Attempt{Reservation: a, State: assignment.AttemptFinished,
		Native: nativeID, Result: assignment.TurnWaiting, Progress: assignment.Digest{1}, Review: &assignment.ReviewTurnEvidence{}}
	attempt.Reservation.Attempt = 1
	for _, tc := range []struct {
		name   string
		mutate func(*assignment.Assignment, *assignment.Reservation)
		want   string
	}{
		{"exact", nil, nativeID},
		{"foreign-generation", func(_ *assignment.Assignment, a *assignment.Reservation) { a.Generation++ }, ""},
		{"new-head", func(_ *assignment.Assignment, a *assignment.Reservation) { a.Revision.Head = base }, ""},
		{"foreign-boot", func(_ *assignment.Assignment, a *assignment.Reservation) { a.Boot = "another" }, ""},
		{"ambiguous-start", func(row *assignment.Assignment, a *assignment.Reservation) {
			a.Attempt = 2
			row.Attempts[assignment.LaunchID{2}] = assignment.Attempt{Reservation: *a, State: assignment.AttemptAmbiguous}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := assignment.Assignment{Turn: assignment.TurnWaiting, Attempts: map[assignment.LaunchID]assignment.Attempt{{1}: attempt}}
			next := a
			if tc.mutate != nil {
				tc.mutate(&row, &next)
			}
			if got := reviewResumeID(row, next); got != tc.want {
				t.Fatalf("got resume identity %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFollowMissingReviewBaselineDoesNotCreditVerdict(t *testing.T) {
	rt, x, w, reopen := followupFixture(t)
	reviews := 0
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/pulls/31/reviews" {
			reviews++
			if reviews == 1 {
				return nil, unavailable
			}
		}
		return transport.RoundTrip(req)
	})
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	for _, runtime := range []*selectedRuntime{rt, reopen()} {
		if err := runtime.executeMember(t.Context(), x.f); err != nil {
			t.Fatal(err)
		}
	}
	followupStarts(t, x, 1)
	row := followupRow(t, w)
	if reviews != 1 || row.Turn == assignment.TurnFinished || row.Events[row.Authority].State != assignment.EventDelivered {
		t.Fatal("an unavailable pre-start review baseline became verified progress", reviews, row.Turn)
	}
}

func TestFollowGitHubInlineReplyRequiresReviewerThreadAndCurrentHead(t *testing.T) {
	rt, x, w, _ := followupFixture(t)
	comment := func(id, parent int64, author, commit string) inlineReviewComment {
		row := inlineReviewComment{ReplyTo: parent, feedback: feedback{
			ID: id, URL: fmt.Sprintf("%s#discussion_r%d", x.Policy.url(31), id),
			Commit: commit, Body: "Discussion context.", Created: time.Now().UTC(),
		}}
		row.User.Login = author
		return row
	}
	inline := []inlineReviewComment{
		comment(701, 0, x.Policy.Reviewer, head),
		comment(702, 0, "another-reviewer", head),
		comment(703, 701, x.Policy.Author, head),
	}
	stalled := false
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/sample/service/pulls/31/comments" {
			if stalled {
				return nil, unavailable
			}
			raw, err := json.Marshal(inline)
			return response(string(raw)), err
		}
		return transport.RoundTrip(req)
	})
	if err := rt.slackPass(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	inline = append(inline, comment(704, 701, x.Policy.Author, head), comment(705, 702, x.Policy.Author, head),
		comment(706, 701, x.Policy.Author, base), comment(707, 701, "another-author", head))
	if err := rt.owner.scanPulls(t.Context(), x.svc); err != nil {
		t.Fatal(err)
	}
	stalled = true
	if err := rt.executeMember(t.Context(), x.f); !errors.Is(err, unavailable) {
		t.Fatalf("unknown inline reply released, err=%v", err)
	}
	followupStarts(t, x, 1)
	stalled = false
	if err := rt.executeMember(t.Context(), x.f); err != nil {
		t.Fatal(err)
	}
	followupStarts(t, x, 2)
	row := followupRow(t, w)
	if len(row.Events) != 2 {
		t.Fatal("prior or unrelated replies were admitted")
	}
	for ref, event := range row.Events {
		if ref != row.Authority && (ref.Recipient.Source.Forge.Kind != assignment.ForgeReply ||
			ref.Recipient.Source.Forge.ID != 704 || event.State != assignment.EventDelivered) {
			t.Fatalf("unexpected inline delivery: %+v", event)
		}
	}
}

func TestFollowVerdictRetryRejectsPriorWrongActorSupersededAndAmbiguous(t *testing.T) {
	for _, name := range []string{"prior", "wrong-actor", "superseded-head", "multiple"} {
		t.Run(name, func(t *testing.T) {
			rt, x, w, reopen := followupFixture(t)
			verdict := feedback{ID: 600, State: "APPROVED", Commit: head, Submitted: time.Now().UTC().Add(time.Second)}
			verdict.User.Login = x.Policy.Reviewer
			baseline, latest := []feedback{}, []feedback{verdict}
			switch name {
			case "prior":
				baseline = append(baseline, verdict)
			case "wrong-actor":
				latest[0].User.Login = "another-reviewer"
			case "multiple":
				verdict.ID++
				latest = append(latest, verdict)
			}
			reviews := 0
			transport := x.svc.client.Transport
			x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/repos/sample/service/pulls/31/reviews" {
					return transport.RoundTrip(req)
				}
				reviews++
				rows := latest
				switch reviews {
				case 1:
					rows = baseline
				case 2:
					return nil, unavailable
				}
				raw, err := json.Marshal(rows)
				return response(string(raw)), err
			})
			if err := rt.slackPass(t.Context(), x.f); err != nil {
				t.Fatal(err)
			}
			if err := rt.executeMember(t.Context(), x.f); !errors.Is(err, unavailable) {
				t.Fatal("expected unavailable terminal review lookup", err)
			}
			if name == "superseded-head" {
				x.rows[0].Head.SHA = strings.Repeat("e", 40)
			}
			rt = reopen()
			for range 2 {
				if err := rt.executeMember(t.Context(), x.f); err != nil {
					t.Fatal(err)
				}
			}
			followupStarts(t, x, 1)
			row := followupRow(t, w)
			if reviews != 3 || len(row.Attempts) != 1 || row.Turn == assignment.TurnFinished {
				t.Fatal("unattributable verdict credited or retried unnecessarily", reviews, row.Turn)
			}
		})
	}
}
