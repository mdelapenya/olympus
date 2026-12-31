package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestExecutionReconcileLegacyTicketRecovery(t *testing.T) {
	for _, stage := range []string{localReserved, localRejected, localStarting, localStarted, localRunning, localFinished} {
		t.Run(stage, func(t *testing.T) {
			x := newWakeFixture(t, "review")
			if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 {
				t.Fatal(err, x.launches)
			}
			dir := x.f.dir
			if err := x.ticket.writeAttempt(dir, localAttempt{State: stage}); err != nil {
				t.Fatal(err)
			}
			// Simulate failure before ticket unlink, including a committed rejection.
			lock, err := sessionLock(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if other, err := sessionLock(dir); err == nil {
				other.Close()
				t.Fatal("lifetime exclusion lost")
			}
			err = x.deliverTicket(t.Context(), dir, lock, sessionTicket{Assignment: "independent"})
			safe := stage == localReserved || stage == localRejected || stage == localFinished
			if safe && (err != nil || x.launches != 2 || x.ticket.Assignment != "independent") || !safe && (!errors.Is(err, interrupted) || x.launches != 1) {
				t.Fatal(stage, err, x.launches)
			}
		})
	}
}

func TestExecutionReconcileLegacyRevocationBeforeStart(t *testing.T) {
	x := newWakeFixture(t, "review")
	dir := x.f.dir
	if err := x.run(); !errors.Is(err, interrupted) || x.launches != 1 {
		t.Fatal(err, x.launches)
	}
	x.native, _ = reviewConfig(dir, x.Policy)
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	installSessionGuest(t, dir)
	path := filepath.Join(dir, "connect-provider")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(string(raw), "*graphql*)", `*graphql*) : > "$HOME/ready"; while [ ! -e "$HOME/resume" ]; do /bin/sleep 0.01; done;`, 1)
	if err = os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := sessionLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	p := x.Policy
	p.TeamRoot = dir
	done := make(chan error, 1)
	go func() { done <- runLockedSession(ctx, dir, p, lock) }()
	defer os.WriteFile(filepath.Join(dir, "resume"), nil, 0600)
	for {
		if _, err = os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatal("runner exited before provider rendezvous", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	snap := newSnapshot()
	snap.Pulls[31] = Pull{Number: 31, Open: true, Assigned: false}
	if err = x.retireNative(snap); err != nil || x.ReviewSessions[31].RetiredAt.IsZero() {
		t.Fatal("revocation did not commit", err)
	}
	snap.Pulls[31] = Pull{Number: 31, Open: true, Assigned: true, Author: x.Policy.Author, Head: head}
	if err = x.retireNative(snap); err != nil || !x.ReviewSessions[31].PresentAfterRetirement {
		t.Fatal("same-head reassignment missing", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "resume"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, changed) {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("stale model started", err)
	}
	if attempt, err := x.ticket.localAttempt(dir); err != nil || attempt.State != localRejected {
		t.Fatal(err, attempt.State)
	}
}

type executionFixture struct {
	*reconciliationOwner
	*reconciliationFixtureWriter
	x     *wakeFixture
	k     assignment.AssignmentKey
	g     SessionGrant
	proof selectedExecutionProof
	res   assignment.Reservation
}

func newExecutionFixture(t *testing.T) executionFixture {
	t.Helper()
	x := newWakeFixture(t, "review")
	writer := newReconciliationFixtureWriter()
	pin := reconciliationRepo{key: assignment.RepoKey{Host: "github.com", ID: 10}, reader: "fixture-reader"}
	r := &reconciliationOwner{writer: writer, installation: "fixture", epoch: 1, repositories: map[string]reconciliationRepo{x.Policy.Repo: pin},
		memberDirectory: func(assignment.MemberKey) string { return x.f.dir }}
	member := r.member(x.Policy.Handle)
	k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation, Target: assignment.Subject{Repo: pin.key, Kind: assignment.PR, Number: 31}}
	pull, _ := x.svc.convert(x.rows[0])
	proof := typedFixtureReview(t, k, x.Policy, pull)
	read := observation.ScanScope{Provider: observation.GitHub, Member: member, Reader: pin.reader, Repo: pin.key, Subject: k.Target, Endpoint: "detail"}
	token, err := writer.AllocateRead(t.Context(), reconciliationScope(read))
	if err != nil {
		t.Fatal(err)
	}
	if err = r.acceptReview(t.Context(), k, pull, proof, token); err != nil {
		t.Fatal(err)
	}
	row := writer.state.Assignments[k]
	g := SessionGrant{Repo: x.Policy.Repo, Member: x.Policy.Handle, Role: "reviewer", Phase: "implementation", Scope: "team", Workdir: "/reviews/primary", TeamDir: "/team", PR: 31, Head: head, Sender: x.Policy.Sender, Request: proof.request.Source.Key.MessageTS}
	a, err := r.reserveSelected(t.Context(), k, row.Authority, "sandbox", nativeID, g.Workdir, assignment.Digest{1})
	if err != nil {
		t.Fatal(err)
	}
	proof.facts.Checkout = reconpolicy.CheckoutRead{State: reconpolicy.Verified, Repo: proof.request.Target.Repo, Root: g.Workdir, Branch: "main", Revision: pull.Head}
	proof.facts.Execution = reconpolicy.ExecutionRead{State: reconpolicy.Verified, Capabilities: reconpolicy.ReadSlack | reconpolicy.ReplySlack | reconpolicy.ReadRepository | reconpolicy.PublishReview}
	return executionFixture{r, writer, x, k, g, selectedExecutionProof{member: proof.member, grant: proof.grant, request: proof.request, facts: proof.facts, checkout: g.Workdir, boot: a.Boot, sandbox: a.Sandbox, lease: a.Lease}, a}
}

func (x executionFixture) releaseProof(context.Context, assignment.Reservation) (selectedExecutionProof, error) {
	p := x.proof
	p.facts.ReadAt = time.Now()
	return p, nil
}

func (x executionFixture) retire(t *testing.T) {
	t.Helper()
	proof := assignment.Observation{Scope: x.k.Fence(), Key: assignment.ObservationKey{Stream: "fixture-detail", Sequence: 999}, OrderDomain: "fixture-detail", Order: 999, Status: assignment.Removed, Proof: assignment.Digest{99}}
	if err := x.applyRetirement(t.Context(), proof); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionReconcileSelectedStartOrder(t *testing.T) {
	for _, retiredFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(retiredFirst), func(t *testing.T) {
			x := newExecutionFixture(t)
			path := filepath.Join(x.x.f.dir, "starts")
			cmd := exec.Command("/bin/sh", "-c", `printf 'start\n' >> "$1"`, "sh", path)
			if !retiredFirst {
				x.fault = func(delta reconstore.Delta) error {
					if delta.Assignments[x.k].Attempts[x.res.LaunchID()].State == assignment.AttemptStarting {
						ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
						defer cancel()
						change := assignment.RevisionUpdate{Assignment: x.k, Generation: x.res.Generation, Sequence: 999,
							Grant: x.res.Grant, Revision: assignment.Revision{Head: base, Base: x.res.Revision.Base}, Proof: assignment.Digest{1}}
						if err := x.update(ctx, executionScope(x.k), change, reconstore.ReadToken{}); !errors.Is(err, context.DeadlineExceeded) {
							t.Fatal("revision update bypassed the final launch gate", err)
						}
					}
					return nil
				}
			}
			err := x.startSelected(t.Context(), x.x.f.dir, x.g, x.res, func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
				proof, err := x.releaseProof(ctx, a)
				if retiredFirst {
					x.retire(t)
				}
				return proof, err
			}, cmd)
			if retiredFirst {
				if !errors.Is(err, reconstore.ErrConflict) || cmd.Process != nil {
					t.Fatal(err, cmd.Process)
				}
				if _, err = os.Stat(path); !os.IsNotExist(err) {
					t.Fatal("old generation started", err)
				}
				return
			}
			if err != nil || cmd.Wait() != nil {
				t.Fatal("local start failed", err)
			}
			x.retire(t)
			if err = x.launchUpdate(t.Context(), x.res, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			row := x.state.Assignments[x.k]
			if err != nil || string(data) != "start\n" || !row.Retired || row.Turn == assignment.TurnFinished || len(row.Effects) != 0 {
				t.Fatal(err, string(data), row)
			}
		})
	}
}

func TestExecutionReconcileLegacyAuthorAndThreadSource(t *testing.T) {
	for _, tc := range []struct{ name, role, change string }{
		{"author-positive", "author", ""},
		{"author-owner-removed", "author", "owner"},
		{"thread-slack-only-with-forge-unavailable", "engineer", "forge"},
		{"thread-claude", "engineer", "claude"},
		{"thread-message-edited-in-place", "engineer", "revision"},
		{"thread-sender-withdrawn", "engineer", "sender"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newWakeFixture(t, "author")
			dir := x.f.dir
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			installSessionGuest(t, dir)
			p, g := sessionFixture()
			p.TeamRoot = dir
			m := x.Mentions["102.1"]
			ticket := sessionTicket{Event: key(m.Request, ""), Thread: m.Thread}
			if tc.role == "engineer" {
				c := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: "/workspace/review", TeamDir: "/workspace/team", Since: "9.0", EventsSince: "9.0"}
				x.write("review-sessions.json", c)
				g = c.eventGrant(p, m.Thread)
				m.Phase, x.text = "event", "<@U2> Please look at the previous messages"
				ticket.EventActor, ticket.Event = m.Actor, m.Request
			} else {
				x.write("session.json", g)
			}
			m.Digest = key(m.Actor, x.text)
			m.SourceRevision = slackMentionRevision(p, message{User: m.Actor, Text: x.text, Ts: m.Request})
			x.SessionRequests[g.id(p)] = m.Request
			x.write("journal.json", x.Journal)
			ticket.Assignment, ticket.SourceDigest, ticket.SourceRevision = g.id(p), m.Digest, m.SourceRevision
			installReviewProvider(t, dir, "reader", head, x.text)
			path := filepath.Join(dir, "connect-provider")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			script := string(raw)
			switch tc.change {
			case "owner":
				script = strings.ReplaceAll(script, "owner:reader", "owner:other")
			case "revision":
				script = strings.ReplaceAll(script, `"ts":"102.1","user":"U1"`, `"ts":"102.1","user":"U1","edited":{"ts":"103.1"}`)
			case "forge":
				script = strings.ReplaceAll(script, "*graphql*)", "*graphql*) exit 7; ")
			case "sender":
				p.Sender = "U4"
			case "claude":
				p.Runtime = "claude"
				ticket.Assignment = g.id(p)
				x.write("team/agents.json", map[string]any{"reader": map[string]string{
					"sandbox": "test", "sandboxId": "fixture", "repository": p.Repo, "runtime": p.Runtime,
					"role": "engineer", "githubApp": p.Reviewer, "slackBotUser": p.Bot,
				}})
				sbx := filepath.Join(dir, "sbx")
				stub, err := os.ReadFile(sbx)
				if err != nil {
					t.Fatal(err)
				}
				contents := strings.Replace(string(stub), `{"type":"thread.started","thread_id":`, `{"type":"system","subtype":"init","session_id":`, 1)
				contents = strings.Replace(contents, `{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS WAITING"}}`, `{"type":"result","subtype":"success","result":"OLYMPUS WAITING"}`, 1)
				if err = os.WriteFile(sbx, []byte(contents), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err = os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			x.write("policy.json", p)
			lock, err := sessionLock(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err = x.deliverTicket(t.Context(), dir, lock, ticket); err != nil {
				t.Fatal(err)
			}
			err = runLockedSession(t.Context(), dir, p, lock)
			calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
			if tc.change == "" || tc.change == "forge" || tc.change == "claude" {
				if err != nil || readErr != nil || string(calls) != "ran\n" {
					t.Fatal(err, readErr, string(calls))
				}
			} else if err == nil || !os.IsNotExist(readErr) {
				t.Fatal("withdrawn evidence launched", err, readErr, string(calls))
			}
		})
	}
}

func TestExecutionReconcileSelectedUnknownAndReservedRecovery(t *testing.T) {
	for _, starting := range []bool{false, true} {
		t.Run(fmt.Sprint(starting), func(t *testing.T) {
			x := newExecutionFixture(t)
			id := x.res.LaunchID()
			if starting {
				row := x.state.Assignments[x.k]
				if err := x.update(t.Context(), executionScope(x.k), assignment.Launch{Reservation: x.res,
					Version: row.Version, FenceVersion: x.state.Fences[x.k.Fence()].Version, Proof: assignment.Digest{3}}, reconstore.ReadToken{}); err != nil {
					t.Fatal(err)
				}
			}
			owner := *x.reconciliationOwner
			err := owner.recoverSelected(t.Context(), x.x.f.dir, x.res, nil)
			row := x.state.Assignments[x.k]
			if starting {
				if !errors.Is(err, interrupted) || row.Attempts[id].State != assignment.AttemptAmbiguous {
					t.Fatal(err, row.Attempts[id].State)
				}
				if _, err = owner.reserveSelected(t.Context(), x.k, row.Authority, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease); !errors.Is(err, assignment.ErrHeld) {
					t.Fatal("ambiguous attempt released capacity", err)
				}
				return
			}
			if err != nil || row.Attempts[id].State != assignment.AttemptRejected || row.Events[row.Authority].State != assignment.EventQueued {
				t.Fatal(err, row.Attempts[id].State, row.Events[row.Authority])
			}
			fresh, err := owner.reserveSelected(t.Context(), x.k, row.Authority, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease)
			if err != nil || fresh.LaunchID() == id || fresh.Generation != x.res.Generation {
				t.Fatal("definitive rejection was not replaceable", err)
			}
		})
	}
}

func TestExecutionReconcileCompletedReviewFollowsNewHead(t *testing.T) {
	x := newExecutionFixture(t)
	dir := x.x.f.dir
	t.Setenv("PATH", dir)
	t.Setenv("HOME", dir)
	p := x.x.Policy
	p.TeamRoot, p.Guest, p.SandboxID = dir, "guest", "sandbox"
	x.x.write("team/agents.json", map[string]any{p.Handle: map[string]string{
		"sandbox": p.Guest, "sandboxId": p.SandboxID, "repository": p.Repo, "runtime": p.Runtime,
		"role": p.Role, "githubApp": p.Reviewer, "slackBotUser": p.Bot,
	}})
	script := `#!/bin/sh
case "$1" in
ls) echo '[{"name":"guest","id":"sandbox","status":"running"}]' ;;
exec) echo 11111111-2222-4333-8444-555555555555 ;;
--no-input)
 for prompt do :; done
 printf '%s\n' "$prompt" >> "$HOME/starts"
 echo '{"type":"thread.started","thread_id":"11111111-2222-4333-8444-555555555555"}'
 echo '{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS COMPLETE"}}' ;;
*) exit 7;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "sbx"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := x.runSelectedNative(t.Context(), dir, p, x.g, x.res, "", x.releaseProof); err != nil {
		t.Fatal(err)
	}
	first := x.state.Assignments[x.k]
	if !first.Subscription || first.Attempts[x.res.LaunchID()].Result != assignment.TurnFinished || first.Events[first.Authority].State != assignment.EventDelivered {
		t.Fatal("terminal delivery lost review association", first)
	}
	owner := *x.reconciliationOwner
	pin := owner.repositories[p.Repo]
	owner.reviewProof = func(_ context.Context, _ service, saved assignment.EventRef, pull Pull) (reviewProof, error) {
		if saved != first.Authority {
			t.Fatal("lost exact Slack authority")
		}
		proof := x.proof
		proof.request.Head, proof.request.Base, proof.facts.Pull.Head = pull.Head, pull.Base, pull.Head
		return reviewProof{member: proof.member, grant: proof.grant, request: proof.request, facts: proof.facts}, nil
	}
	newHead := base
	x.x.rows[0].Head.SHA = newHead
	for range 2 {
		if err := owner.reconcileExact(t.Context(), x.x.svc, pin, x.k.Target, nil); err != nil {
			t.Fatal(err)
		}
	}
	row := x.state.Assignments[x.k]
	var event assignment.EventRef
	for ref, candidate := range row.Events {
		if candidate.State == assignment.EventQueued {
			if event != (assignment.EventRef{}) || ref.Recipient.Source.Forge.Kind != assignment.ForgePR {
				t.Fatal("duplicate or non-forge re-review candidate", candidate)
			}
			event = ref
		}
	}
	if event == (assignment.EventRef{}) || row.Generation != first.Generation || row.Authority != first.Authority || !row.Subscription {
		t.Fatal("changed head lost original review assignment", row)
	}
	g := x.g
	g.Head = newHead
	a, err := owner.reserveSelected(t.Context(), x.k, event, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease)
	if err != nil {
		t.Fatal(err)
	}
	updated := func(ctx context.Context, a assignment.Reservation) (selectedExecutionProof, error) {
		proof, err := x.releaseProof(ctx, a)
		proof.request.Head, proof.facts.Pull.Head, proof.facts.Checkout.Revision = newHead, newHead, newHead
		return proof, err
	}
	if err = owner.runSelectedNative(t.Context(), dir, p, g, a, nativeID, updated); err != nil {
		t.Fatal(err)
	}
	if err = owner.reconcileExact(t.Context(), x.x.svc, pin, x.k.Target, nil); err != nil {
		t.Fatal(err)
	}
	row = x.state.Assignments[x.k]
	starts, err := os.ReadFile(filepath.Join(dir, "starts"))
	if err != nil || len(row.Attempts) != 2 || row.Events[event].State != assignment.EventDelivered ||
		strings.Count(string(starts), "Revision "+head) != 1 || strings.Count(string(starts), "Revision "+newHead) != 1 {
		t.Fatalf("old and new head launches did not converge: %v, attempts %d, event %v", err, len(row.Attempts), row.Events[event].State)
	}
}

func TestExecutionReconcilePauseSharesStartGate(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	gate, err := authorizationGate(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	err = runMember(ctx, "pause", dir, nil, nil)
	cancel()
	gate.Close()
	if !errors.Is(err, context.DeadlineExceeded) || disabled(dir) {
		t.Fatal("pause bypassed release gate", err)
	}
	if err = runMember(t.Context(), "pause", dir, nil, nil); err != nil || !disabled(dir) {
		t.Fatal("pause did not persist after releasing the gate", err)
	}
}
