package supervisor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestFairScheduleIssueRelease(t *testing.T) {
	for _, fault := range []string{"final-read", "unknown-reserve", "unsettled-refusal", "unknown-after-start"} {
		t.Run(fault, func(t *testing.T) {
			testFairScheduleIssueRelease(t, fault)
		})
	}
}

func testFairScheduleIssueRelease(t *testing.T, fault string) {
	t.Helper()
	ctx := t.Context()
	rt, x, writer, reopen := followupFixture(t)
	nativeRoleCheckoutFixture(t, x.f.dir)
	routeRuntimeMarker(t, x, "OLYMPUS WAITING")
	issueRequest := message{Ts: slackReviewTS, User: "U1", Text: "<@U2> Please continue issue #7", ReplyCountKnown: true}
	review := message{Ts: "103.1", User: "U1", Text: "<@U2> Please review #31", ReplyCountKnown: true}
	thread := message{Ts: "104.1", User: "U1", Text: "<@U2> Good morning.", ReplyCountKnown: true}
	g := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "author", Phase: "implementation", Scope: "team",
		Issue: 7, Head: base, Sender: issueRequest.User, Request: issueRequest.Ts, Workdir: "/work", TeamDir: "/team"}
	x.write("session.json", g)
	member := rt.owner.member(x.Policy.Handle)
	issueKey := assignment.AssignmentKey{Member: member, Role: assignment.Author, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.Issue, Number: 7, Repo: rt.config.Repositories[x.Policy.Repo]}}
	reviewKey := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: issueKey.Target.Repo}}

	visible := false
	routeSlackFixture(t, x, func() []message {
		if visible {
			return []message{issueRequest, review, thread}
		}
		return []message{issueRequest}
	}, func(anchor string) []message {
		switch anchor {
		case issueRequest.Ts:
			return []message{issueRequest}
		case review.Ts:
			return []message{review}
		case thread.Ts:
			return []message{thread}
		}
		return nil
	})
	failFinal := fault != "unknown-after-start"
	finalFailures := 0
	transport := x.svc.client.Transport
	x.svc.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/repos/sample/service/issues/7":
			for _, a := range writer.state.Assignments[issueKey].Attempts {
				if failFinal && a.State == assignment.AttemptReserved {
					finalFailures++
					return nil, unavailable
				}
			}
			return response(`{"number":7,"state":"open","labels":[{"name":"owner:reader"}]}`), nil
		case "/repos/sample/service/git/ref/heads/main":
			return response(`{"object":{"sha":"` + base + `"}}`), nil
		case "/repos/sample/service/pulls":
			return response(`[]`), nil
		}
		return transport.RoundTrip(req)
	})
	intake := func() {
		t.Helper()
		if err := rt.slackPass(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	intake()
	visible = true
	intake()
	issueRef := slackReviewEvent(member, slackSource(x.Policy, issueRequest))
	reviewRef := slackReviewEvent(member, slackSource(x.Policy, review))
	threadRef := slackReviewEvent(member, slackSource(x.Policy, thread))
	recipient := func(ref assignment.EventRef) reconstore.Recipient {
		return writer.state.Records[assignmentRecipient(ref).Key()].Value.(reconstore.Recipient)
	}
	first := writer.state.Assignments[issueKey].Events[issueRef]
	second := writer.state.Assignments[reviewKey].Events[reviewRef]
	if first.State != assignment.EventQueued || second.State != assignment.EventQueued || first.Sequence >= second.Sequence ||
		recipient(threadRef).Reason != nativeThreadRoute {
		t.Fatalf("unexpected issue, review and thread intake: issue=%+v review=%+v thread=%+v", first, second, recipient(threadRef))
	}
	original := recipient(issueRef)
	starts := 0
	if fault != "final-read" {
		writer.fault = func(delta reconstore.Delta) error {
			for _, a := range delta.Assignments[issueKey].Attempts {
				if fault == "unknown-reserve" && a.State == assignment.AttemptReserved ||
					fault == "unsettled-refusal" && a.State == assignment.AttemptRejected ||
					fault == "unknown-after-start" && a.State == assignment.AttemptLocalStarted {
					return reconstore.ErrUnknownCommit
				}
			}
			return nil
		}
		if err := rt.executeMember(ctx, x.f); !errors.Is(err, reconstore.ErrUnknownCommit) {
			t.Fatalf("expected unknown write outcome, got %v", err)
		}
		if fault == "unknown-after-start" {
			starts++
		}
		followupStarts(t, x, starts)
		if recipient(reviewRef).State != assignment.EventQueued || recipient(threadRef).State != assignment.EventPending {
			t.Fatal("uncertain issue outcome released independent work")
		}
		writer.fault = nil
		rt = reopen()
		if fault == "unknown-after-start" {
			for range 2 {
				if err := rt.executeMember(ctx, x.f); !errors.Is(err, interrupted) {
					t.Fatalf("unknown guest attempt lost exclusion: %v", err)
				}
				followupStarts(t, x, starts)
				for _, a := range writer.state.Assignments[issueKey].Attempts {
					if a.State != assignment.AttemptAmbiguous || a.Evidence[assignment.AttemptStarting] == (assignment.Digest{}) {
						t.Fatalf("lost authorized attempt after recovery: %+v", a)
					}
				}
				rt = reopen()
			}
			return
		}
		if fault == "unsettled-refusal" {
			if err := rt.executeMember(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			followupStarts(t, x, starts)
		}
	}

	priorAttempts := len(writer.state.Assignments[issueKey].Attempts)
	for i, independent := range []assignment.EventRef{reviewRef, threadRef} {
		before := finalFailures
		_ = rt.executeMember(ctx, x.f)
		if got := recipient(independent); got.State != assignment.EventDelivered {
			t.Fatalf("independent recipient was starved on pass %d: %+v", i, got)
		}
		followupStarts(t, x, i+1)
		row := writer.state.Assignments[issueKey]
		if got := recipient(issueRef); got != original || row.Events[issueRef].State != assignment.EventQueued ||
			len(row.Attempts) != priorAttempts+i+1 || finalFailures != before+1 {
			t.Fatalf("unexpected held issue disposition or retry count: %+v, attempts=%d, reads=%d", got, len(row.Attempts), finalFailures-before)
		}
		for _, attempt := range row.Attempts {
			if attempt.Reservation.Attempt != uint64(priorAttempts+i+1) {
				continue
			}
			if attempt.State != assignment.AttemptRejected || attempt.Reason != "release-proof-unavailable" ||
				attempt.Evidence[assignment.AttemptRejected] == (assignment.Digest{}) ||
				attempt.Evidence[assignment.AttemptStarting] != (assignment.Digest{}) {
				t.Fatalf("missing definitive no-start proof: %+v", attempt)
			}
		}
		rt = reopen()
		intake()
	}
	failFinal = false
	for range 2 {
		if err := rt.executeMember(ctx, x.f); err != nil {
			t.Fatal(err)
		}
	}
	if log := followupStarts(t, x, 3); strings.Count(log, "--workdir /work --") != 1 || recipient(issueRef).State != assignment.EventDelivered {
		t.Fatalf("recovered issue did not start and settle once: %s", log)
	}
}

func TestFairScheduleNativeExpiry(t *testing.T) {
	for _, fault := range []string{"settled-expiry", "lost-dispatch", "unsettled-expiry", "definitive-refusal"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			rt, x, writer, reopen := followupFixture(t)
			roots := []message{
				{Ts: slackReviewTS, User: "U1", Text: "<@U2> Good morning.", ReplyCountKnown: true},
				{Ts: "104.1", User: "U1", Text: "<@U2> Please look at these notes.", ReplyCountKnown: true},
			}
			routeSlackFixture(t, x, func() []message { return roots }, func(anchor string) []message {
				for _, m := range roots {
					if m.Ts == anchor {
						return []message{m}
					}
				}
				return nil
			})
			if err := rt.slackPass(ctx, x.f); err != nil {
				t.Fatal(err)
			}
			member := rt.owner.member(x.Policy.Handle)
			keys := []reconstore.RecordKey{routeRecipient(member, x.Policy, roots[0]).Key(), routeRecipient(member, x.Policy, roots[1]).Key()}
			slices.SortFunc(keys, func(a, b reconstore.RecordKey) int { return slices.Compare(a.ID[:], b.ID[:]) })
			first, second := writer.state.Records[keys[0]], writer.state.Records[keys[1]]
			firstSource := first.Value.(reconstore.Recipient).Delivery.Source.Slack
			var stale reconstore.ThreadEffect
			var sbx []byte
			path := filepath.Join(x.f.dir, "sbx")
			if fault == "definitive-refusal" {
				var err error
				sbx, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				writer.fault = func(delta reconstore.Delta) error {
					for _, row := range delta.Records {
						if effect, ok := row.Value.(reconstore.ThreadEffect); ok && stale.Native != nil && effect.Key() == stale.Key() &&
							effect.Effect.State == assignment.EffectCancelled {
							return os.WriteFile(path, sbx, 0700)
						}
					}
					return nil
				}
			}
			rt.owner.writer = expiryDispatchWriter{Writer: writer, after: func(start context.Context, effect reconstore.ThreadEffect) error {
				if effect.Effect.Authority.Recipient.Source.Slack != firstSource {
					return nil
				}
				stale = effect
				if fault == "definitive-refusal" {
					return os.Remove(path)
				}
				if fault == "lost-dispatch" {
					return io.ErrUnexpectedEOF
				}
				<-start.Done()
				if !errors.Is(start.Err(), context.DeadlineExceeded) {
					t.Errorf("fixture did not expire release: %v", start.Err())
				}
				return nil
			}}
			if fault == "unsettled-expiry" {
				writer.fault = func(delta reconstore.Delta) error {
					for _, row := range delta.Records {
						if effect, ok := row.Value.(reconstore.ThreadEffect); ok && stale.Native != nil && effect.Key() == stale.Key() &&
							effect.Effect.State == assignment.EffectPending && effect.Effect.Proof == reconstore.NativeThreadExpiryProof(stale) {
							return reconstore.ErrUnknownCommit
						}
					}
					return nil
				}
			}
			err := rt.executeMember(ctx, x.f)
			if fault == "definitive-refusal" {
				if stale.Native == nil || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("fixture did not refuse local Start: %v", err)
				}
				rt = reopen()
				refused := writer.state.Records[stale.Key()].Value.(reconstore.ThreadEffect)
				followupStarts(t, x, 1)
				if refused.Effect.State != assignment.EffectCancelled || refused.Effect.Proof != nativeThreadLocalRefusalProof(stale) ||
					writer.state.Records[keys[0]].Value.(reconstore.Recipient).State != assignment.EventRejected ||
					writer.state.Records[keys[1]].Value.(reconstore.Recipient).State != assignment.EventDelivered {
					t.Fatalf("definitive refusal did not settle only its exact input: %+v", refused)
				}
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
				followupStarts(t, x, 1)
				return
			}
			if stale.Native == nil || writer.state.Records[keys[0]] != first {
				t.Fatal("expiry changed the exact recipient before a verified start")
			}
			got := writer.state.Records[stale.Key()].Value.(reconstore.ThreadEffect)
			rt = reopen()
			if fault != "settled-expiry" {
				want := error(io.ErrUnexpectedEOF)
				if fault == "unsettled-expiry" {
					want = reconstore.ErrUnknownCommit
				}
				if !errors.Is(err, want) || fault == "lost-dispatch" && errors.Is(err, assignment.ErrHeld) || got.Effect.State != assignment.EffectDispatched || writer.state.Records[keys[1]] != second {
					t.Fatalf("uncertain native release did not retain exclusion: %+v, %v", got, err)
				}
				writer.fault = nil
				if err := rt.executeMember(ctx, x.f); !errors.Is(err, assignment.ErrHeld) {
					t.Fatalf("uncertain native release retried: %v", err)
				}
				followupStarts(t, x, 0)
				return
			}
			if !errors.Is(err, assignment.ErrStale) || got.Effect.State != assignment.EffectPending ||
				got.Effect.Proof != reconstore.NativeThreadExpiryProof(stale) || got.Native.Nonce == stale.Native.Nonce ||
				writer.state.Records[keys[1]].Value.(reconstore.Recipient).State != assignment.EventDelivered {
				t.Fatalf("proved retry did not yield to the independent recipient: %+v, %v", got, err)
			}
			followupStarts(t, x, 1)
			for range 2 {
				if err := rt.executeMember(ctx, x.f); err != nil {
					t.Fatal(err)
				}
			}
			followupStarts(t, x, 2)
			done := writer.state.Records[stale.Key()].Value.(reconstore.ThreadEffect)
			if done.Effect.State != assignment.EffectConfirmed || done.Native.Nonce != got.Native.Nonce ||
				writer.state.Records[keys[0]].Value.(reconstore.Recipient).State != assignment.EventDelivered {
				t.Fatal("fresh launch did not settle the same exact intent")
			}
		})
	}
}
