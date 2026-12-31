package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func TestOperatorResolutionRequiresPrivateRequest(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1, Manifest: assignment.Digest{1}}
	selector := runtimeSelector{Version: 1, Backend: "dolt", Mode: "delivery-only", Metadata: meta, Dirty: true}
	if err := privatejson.WriteDurable(filepath.Join(root, selectorFile), selector, 0600); err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	code := Run(t.Context(), []string{"reconcile-resolve-launch", root}, io.Discard, &diag)
	if code != 1 || !strings.Contains(diag.String(), "invalid private launch resolution request") {
		t.Fatalf("expected command to require a private request before opening SQL, got %d: %s", code, diag.String())
	}
}

func operatorResolutionRequest(state reconstore.State, a assignment.Reservation, action assignment.LaunchRecoveryAction, proof assignment.Digest) launchResolutionRequest {
	return launchResolutionRequest{
		ID: fmt.Sprintf("%x", reconciliationDigest("fixture-request")), Launch: fmt.Sprintf("%x", a.LaunchID()),
		Binding: fmt.Sprintf("%x", executionBinding(a)), Evidence: fmt.Sprintf("%x", proof),
		Epoch: state.Metadata.Epoch, Assignment: a.Assignment, Generation: a.Generation, Version: state.Assignments[a.Assignment].Version,
		FenceVersion: state.Fences[a.Assignment.Fence()].Version, Boot: a.Boot, Reason: "fixture-interruption", Action: action,
	}
}

func digestOperatorRequest(t *testing.T, q launchResolutionRequest) assignment.Digest {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(body)
}

func operatorStarting(t *testing.T, x executionFixture) {
	t.Helper()
	if err := x.update(t.Context(), executionScope(x.k), assignment.Launch{Reservation: x.res,
		Version: x.state.Assignments[x.k].Version, FenceVersion: x.state.Fences[x.k.Fence()].Version, Proof: assignment.Digest{3}}, reconstore.ReadToken{}); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorResolutionDurableHostEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action assignment.LaunchRecoveryAction
		want   assignment.AttemptState
		event  assignment.EventState
	}{
		{"ambiguous-after-native-start", assignment.RecordLaunchStarted, assignment.AttemptRunning, assignment.EventDelivered},
		{"durable-terminal", assignment.RecordLaunchFinished, assignment.AttemptFinished, assignment.EventDelivered},
		{"reservation-never-authorized", assignment.ConfirmLaunchNotStarted, assignment.AttemptRejected, assignment.EventRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newExecutionFixture(t)
			id := x.res.LaunchID()
			proof := reservedLaunchProof(x.res)
			if tc.action != assignment.ConfirmLaunchNotStarted {
				operatorStarting(t, x)
				if err := x.launchUpdate(t.Context(), x.res, assignment.AttemptRunning, "", "", nativeID, "", false); err != nil {
					t.Fatal(err)
				}
				status, reason, native := assignment.AttemptAmbiguous, "fixture-stream-interrupted", ""
				var turn assignment.TurnState
				if tc.action == assignment.RecordLaunchFinished {
					status, reason, native, turn = assignment.AttemptFinished, "", nativeID, assignment.TurnFinished
				}
				if err := x.launchUpdate(t.Context(), x.res, status, reason, "", native, turn, false); err != nil {
					t.Fatal(err)
				}
				proof = x.state.Assignments[x.k].Attempts[id].Evidence[tc.want]
			}
			q := operatorResolutionRequest(x.state, x.res, tc.action, proof)
			body := digestOperatorRequest(t, q)
			for range 2 {
				if err := x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, body, unsupportedGuestReceipt); err != nil {
					t.Fatal(err)
				}
			}
			row := x.state.Assignments[x.k]
			if row.Version != q.Version+1 || row.Attempts[id].State != tc.want || row.Events[x.res.Events[0]].State != tc.event ||
				row.Turn == assignment.TurnFinished || len(row.Effects) != 0 {
				t.Fatalf("bad state after audited idempotent resolution: %+v", row)
			}
			audit := x.state.Records[(reconstore.Audit{Member: x.k.Member, ID: parseLaunchResolutionDigest(q.ID)}).Key()].Value.(reconstore.Audit)
			if audit.Launch != id || audit.Evidence != proof || audit.LaunchResolution.Request != body || audit.LaunchResolution.UID != uint32(os.Geteuid()) {
				t.Fatal("mismatched operator audit")
			}
			q.Reason = "different-request-body"
			if err := x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, digestOperatorRequest(t, q), nil); !errors.Is(err, reconstore.ErrConflict) {
				t.Fatal("changed request body was accepted", err)
			}
			if _, err := x.reserveSelected(t.Context(), x.k, row.Authority, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease); err == nil {
				t.Fatal("previous payload could start again")
			}
		})
	}
}

func TestOperatorResolutionExactEvidence(t *testing.T) {
	for _, control := range []string{"exact-started", "exact-finished", "exact-proved-no-start", "wrong-launch", "wrong-binding", "wrong-boot", "wrong-proof", "stale-version", "stale-fence", "changed-during-proof", "unsupported", "busy-member"} {
		t.Run(control, func(t *testing.T) {
			x := newExecutionFixture(t)
			operatorStarting(t, x)
			id := x.res.LaunchID()
			started := guestExecutionReceipt{state: guestStarted, launch: id, binding: executionBinding(x.res), native: nativeID, proof: assignment.Digest{43}}
			action, state, event := assignment.RecordLaunchStarted, assignment.AttemptRunning, assignment.EventDelivered
			if control == "exact-finished" {
				action, state = assignment.RecordLaunchFinished, assignment.AttemptFinished
				started.state, started.turn = guestFinished, assignment.TurnFinished
			} else if control == "exact-proved-no-start" {
				action, state, event = assignment.ConfirmLaunchNotStarted, assignment.AttemptRejected, assignment.EventRejected
				started.state, started.native = guestNotStarted, ""
				// Host process creation alone doesn't say whether the guest ran.
				if err := x.launchUpdate(t.Context(), x.res, assignment.AttemptLocalStarted, "", "4242", "", "", false); err != nil {
					t.Fatal(err)
				}
			}
			q := operatorResolutionRequest(x.state, x.res, action, started.proof)
			read := func(ctx context.Context, launch assignment.LaunchID, boot string) (guestExecutionReceipt, error) {
				if launch != id || boot != x.res.Boot {
					t.Fatal("wrong proof lookup target")
				}
				if control == "changed-during-proof" {
					gate, err := authorizationGate(ctx, x.x.f.dir)
					if err != nil {
						t.Fatal("proof read ran under gate", err)
					}
					defer gate.Close()
					p := assignment.ProtectionUpdate{Assignment: x.k, ID: assignment.Digest{9}, Protection: assignment.Protection{
						Kind: assignment.Claim, Generation: x.res.Generation, Proof: assignment.Digest{10}}}
					if err := x.update(ctx, executionScope(x.k), p, reconstore.ReadToken{}); err != nil {
						t.Fatal(err)
					}
				}
				return started, nil
			}
			switch control {
			case "wrong-launch":
				started.launch = assignment.LaunchID{44}
			case "wrong-binding":
				started.binding = assignment.Digest{45}
			case "wrong-boot":
				q.Boot = "other-boot"
			case "wrong-proof":
				started.proof = assignment.Digest{46}
			case "stale-version":
				q.Version++
			case "stale-fence":
				q.FenceVersion++
			case "unsupported":
				read = unsupportedGuestReceipt
			case "busy-member":
				lock, err := sessionLock(x.x.f.dir)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
			}
			err := x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, digestOperatorRequest(t, q), read)
			row := x.state.Assignments[x.k]
			if strings.HasPrefix(control, "exact-") {
				if err != nil || row.Attempts[id].State != state || row.Events[x.res.Events[0]].State != event || row.Turn != "" {
					t.Fatal(err, row.Attempts[id], row.Events[x.res.Events[0]], row.Turn)
				}
			} else if err == nil || row.Attempts[id].State != assignment.AttemptStarting || row.Events[x.res.Events[0]].State != assignment.EventQueued {
				t.Fatal("invalid evidence changed the attempt", err, row.Attempts[id], row.Events[x.res.Events[0]])
			}
		})
	}
}

func TestOperatorResolutionRetiresUncertainWithoutClearingCapacity(t *testing.T) {
	x := newExecutionFixture(t)
	operatorStarting(t, x)
	id := x.res.LaunchID()
	p := assignment.ProtectionUpdate{Assignment: x.k, ID: assignment.Digest{9}, Protection: assignment.Protection{
		Kind: assignment.Publication, Generation: x.res.Generation, Proof: assignment.Digest{10}}}
	if err := x.update(t.Context(), executionScope(x.k), p, reconstore.ReadToken{}); err != nil {
		t.Fatal(err)
	}
	q := operatorResolutionRequest(x.state, x.res, assignment.RetireLaunchUncertain, x.state.Assignments[x.k].Attempts[id].Evidence[assignment.AttemptStarting])
	if err := x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, digestOperatorRequest(t, q), nil); err != nil {
		t.Fatal(err)
	}
	row := x.state.Assignments[x.k]
	attempt := row.Attempts[id]
	if attempt.State != assignment.AttemptAmbiguous || attempt.RetiredUncertain != parseLaunchResolutionDigest(q.ID) ||
		row.Protections[p.ID] != p.Protection || row.Events[x.res.Events[0]].State != assignment.EventQueued {
		t.Fatal("retirement replaced uncertain execution, publication, or work delivery", row)
	}
	if err := x.launchUpdate(t.Context(), x.res, assignment.AttemptFinished, "", "", nativeID, assignment.TurnFinished, true); !errors.Is(err, assignment.ErrStale) {
		t.Fatal("normal terminal update bypassed the operator's fence", err)
	}
	if _, err := x.reserveSelected(t.Context(), x.k, row.Authority, x.res.Sandbox, x.res.Boot, x.res.Checkout, x.res.Lease); !errors.Is(err, assignment.ErrHeld) {
		t.Fatal("retirement released capacity", err)
	}
	var status selectedReport
	status.add(x.state)
	for _, association := range status.Associations {
		if association.State == string(assignment.AttemptAmbiguous) && association.Reason == assignment.RetiredUncertainReason {
			return
		}
	}
	t.Fatal("status omitted the fenced attempt")
}

type operatorLostCommitWriter struct {
	reconstore.Writer
	commit bool
	writes int
}

func (w *operatorLostCommitWriter) Apply(ctx context.Context, id reconstore.ChangeID, e reconstore.Expect, d reconstore.Delta) (reconstore.CommitReceipt, error) {
	w.writes++
	if w.commit {
		if _, err := w.Writer.Apply(ctx, id, e, d); err != nil {
			return reconstore.CommitReceipt{}, err
		}
	}
	return reconstore.CommitReceipt{}, reconstore.ErrUnknownCommit
}

func TestOperatorResolutionUnknownCommit(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprint(committed), func(t *testing.T) {
			x := newExecutionFixture(t)
			q := operatorResolutionRequest(x.state, x.res, assignment.ConfirmLaunchNotStarted, reservedLaunchProof(x.res))
			writer := &operatorLostCommitWriter{Writer: x.reconciliationFixtureWriter, commit: committed}
			x.writer = writer
			body := digestOperatorRequest(t, q)
			err := x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, body, nil)
			if !committed {
				if !errors.Is(err, reconstore.ErrUnknownCommit) || x.state.Assignments[x.k].Attempts[x.res.LaunchID()].State != assignment.AttemptReserved || writer.writes != 1 {
					t.Fatal("unknown write replayed or changed the attempt", err, writer.writes)
				}
				return
			}
			if err != nil || x.resolveLaunch(t.Context(), x.x.f.dir, x.res.Sandbox, q, body, nil) != nil || writer.writes != 1 {
				t.Fatal("committed recovery wasn't read back exactly once", err, writer.writes)
			}
		})
	}
}

func TestOperatorResolutionDoltCLI(t *testing.T) {
	x := newReconcileE2E(t, "delivery-only", "http://127.0.0.1:1")
	groups, err := loadGroups(x.root)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newSelectedRuntime(x.root, x.selector, x.config, groups, x.store)
	if err != nil {
		t.Fatal(err)
	}
	r := rt.owner
	member := r.member(x.policy.Handle)
	k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Repo: x.config.Repositories[x.policy.Repo], Number: 31}}
	pull := Pull{Number: 31, Head: head, Base: base, Open: true, Assigned: true, Author: x.policy.Author}
	proof := typedFixtureReview(t, k, x.policy, pull)
	route := service{Policy: x.policy}
	token, err := x.store.AllocateRead(t.Context(), reconciliationScope(observation.ScanScope{Provider: observation.GitHub, Member: member,
		Reader: r.repositoryReader(route), Repo: k.Target.Repo, Subject: k.Target, Endpoint: "detail"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.acceptReview(t.Context(), k, pull, proof, token); err != nil {
		t.Fatal(err)
	}
	a, err := r.reserveSelected(t.Context(), k, x.state().Assignments[k].Authority, x.policy.SandboxID, nativeID, "/reviews/primary", assignment.Digest{1})
	if err != nil {
		t.Fatal(err)
	}
	starting := x.state()
	if err := r.update(t.Context(), executionScope(k), assignment.Launch{Reservation: a, Version: starting.Assignments[k].Version,
		FenceVersion: starting.Fences[k.Fence()].Version, Proof: assignment.Digest{2}}, reconstore.ReadToken{}); err != nil {
		t.Fatal(err)
	}
	if err := r.launchUpdate(t.Context(), a, assignment.AttemptRunning, "", "", nativeID, "", false); err != nil {
		t.Fatal(err)
	}
	if err := r.launchUpdate(t.Context(), a, assignment.AttemptAmbiguous, "fixture-stream-interrupted", "", "", "", false); err != nil {
		t.Fatal(err)
	}
	before := x.state()
	id := a.LaunchID()
	q := operatorResolutionRequest(before, a, assignment.RecordLaunchStarted, before.Assignments[k].Attempts[id].Evidence[assignment.AttemptRunning])
	x.write(launchResolutionFile, q)
	var diag bytes.Buffer
	args := []string{"reconcile-resolve-launch", x.root}
	if Run(t.Context(), args, io.Discard, &diag) != 1 || !strings.Contains(diag.String(), "member to be drained") {
		t.Fatal("command escaped required drain", diag.String())
	}
	x.write(x.policy.Handle+"/drain", true)
	rootLock, err := lockRuntimeRoot(x.root)
	if err != nil {
		t.Fatal(err)
	}
	diag.Reset()
	code := Run(t.Context(), args, io.Discard, &diag)
	rootLock.Close()
	if code != 1 || !strings.Contains(diag.String(), "lock unavailable") {
		t.Fatal("command escaped root exclusion", diag.String())
	}
	for range 2 {
		diag.Reset()
		if Run(t.Context(), args, io.Discard, &diag) != 0 {
			t.Fatal(diag.String())
		}
	}
	row := x.state().Assignments[k]
	if row.Attempts[id].State != assignment.AttemptRunning || row.Version != q.Version+1 || row.Turn != "" {
		t.Fatal("CLI did not write the exact started outcome once", row.Version, row.Turn, row.Attempts[id])
	}
	q = operatorResolutionRequest(x.state(), a, assignment.RetireLaunchUncertain, row.Attempts[id].Evidence[assignment.AttemptRunning])
	q.ID = fmt.Sprintf("%x", reconciliationDigest("fixture-distinct-request"))
	x.write(launchResolutionFile, q)
	if Run(t.Context(), args, io.Discard, &diag) != 0 {
		t.Fatal(diag.String())
	}
	archived, err := x.store.Export(t.Context())
	if err != nil || !bytes.Contains(archived, []byte(assignment.RetiredUncertainReason)) || !bytes.Contains(archived, []byte("LaunchResolution")) {
		t.Fatal("archive lost fenced state or audit", err)
	}
	state := x.state()
	if state.Assignments[k].Attempts[id].RetiredUncertain != parseLaunchResolutionDigest(q.ID) || executableMember(state, k, assignment.LaunchID{}) {
		t.Fatal("retired attempt did not retain capacity")
	}
	if _, err := os.Stat(filepath.Join(x.root, "starts")); !os.IsNotExist(err) {
		t.Fatal("operator command started a worker", err)
	}
}
