package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func runtimeFixture(t *testing.T, writer reconstore.Writer, mode string) (*selectedRuntime, *slackReviewFixture) {
	t.Helper()
	x := newSlackReviewFixture(t, "<@U2> Could you review the changes in https://github.com/sample/service/pull/31 when you have a moment?")
	if err := os.Chmod(x.f.dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := x.Policy
	p.TeamRoot = x.f.dir
	x.f.policy, x.Policy = p, p
	x.write("policy.json", p)
	x.f.audience = []Policy{p}
	t.Setenv("HOME", x.f.dir)
	t.Setenv("PATH", x.f.dir)
	installSessionGuest(t, x.f.dir)
	path := filepath.Join(x.f.dir, "sbx")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(string(raw), `"text":"OLYMPUS WAITING"`, `"text":"OLYMPUS COMPLETE"`)
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var posted int
	x.svc = service{p, "fixture", "fixture", "fixture", &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/api/conversations.info":
			return response(`{"ok":true,"channel":{"id":"C1","is_member":true}}`), nil
		case "/api/conversations.history":
			return response(fmt.Sprintf(`{"ok":true,"messages":[{"ts":"102.1","user":"U1","text":%q,"reply_count":0}]}`, x.text)), nil
		case "/repos/sample/service/pulls/31/reviews":
			calls, _ := os.ReadFile(filepath.Join(x.f.dir, "calls"))
			if n := strings.Count(string(calls), "ran"); n > posted {
				x.recordProviderReview(time.Now().Add(time.Second))
				posted = n
			}
			raw, err := json.Marshal(append([]feedback{}, x.posts...))
			return response(string(raw)), err
		}
		return x.request(req)
	})}}
	cfg := runtimeConfig{
		Shadow:       mode == "shadow",
		Repositories: map[string]assignment.RepoKey{p.Repo: {Host: "github.com", ID: 10}},
		Members: map[string]runtimeMemberPin{p.Handle: {
			Epoch: 1, Workspace: p.Workspace, Channel: p.Channel, Bot: p.Bot, Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime, Primary: p.Repo,
			Readers: map[string]reconpolicy.ForgePrincipal{p.Repo: {Actor: reconpolicy.ForgeIdentity{Login: p.Reviewer}, App: 7, Installation: 30}},
		}},
	}
	state, _, err := writer.Snapshot(t.Context(), reconstore.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newSelectedRuntime(x.f.dir, runtimeSelector{Version: 1, Backend: "dolt", Mode: mode, Metadata: state.Metadata, Dirty: true},
		cfg, map[string]*channelGroup{"fixture": {members: []*subscription{x.f}}}, writer)
	if err != nil {
		t.Fatal(err)
	}
	rt.client = func(_ string, p Policy) service {
		s := x.svc
		s.Policy = p
		return s
	}
	x.f.github.reconciliation = rt.owner
	return rt, x
}

func runtimeCase13(t *testing.T, writer reconstore.Writer, reopen func() reconstore.Writer, socket bool) {
	t.Helper()
	rt, x := runtimeFixture(t, writer, "active")
	f := x.f
	ctx := t.Context()
	e := rt.slackEngine(f)
	if socket {
		raw := []byte(fmt.Sprintf(`{"Revision":%q,"Connected":true,"Refs":[{"Channel":"C1","Ts":"102.1","Thread":"102.1","User":"U1"}]}`, strings.Repeat("a", 64)))
		if err := rt.acceptSocket(ctx, e, x.svc, f.config, raw); err != nil {
			t.Fatal("socket", err)
		}
		e.native = x.native
		scoped := context.WithValue(ctx, slackEnrollmentContext{}, f.config)
		if err := rt.slackPending(scoped, e, x.svc, f); err != nil {
			t.Fatal("socket recipient", err)
		}
	} else if err := rt.slackPass(ctx, f); err != nil {
		t.Fatal("Slack history", err)
	}
	k := assignment.AssignmentKey{Member: rt.owner.member(x.Policy.Handle), Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: rt.config.Repositories[x.Policy.Repo]}}
	read := func() assignment.Assignment {
		t.Helper()
		state, _, err := rt.owner.writer.Snapshot(ctx, reconstore.Scope{Assignments: []assignment.AssignmentKey{k}})
		if err != nil {
			t.Fatal(err)
		}
		return state.Assignments[k]
	}
	initial := read()
	if initial.Generation != 1 || !initial.Subscription || initial.Authority.Recipient.Source.Slack.MessageTS != slackReviewTS {
		t.Fatalf("no accepted review source: %+v", initial)
	}
	execute := func(n int) {
		t.Helper()
		if err := rt.executeMember(ctx, f); err != nil {
			t.Fatal("selected execution", err)
		}
		raw, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
		if count := strings.Count(string(raw), "ran"); count != n {
			t.Fatalf("got %d starts, want %d", count, n)
		}
	}
	execute(1)
	if completed := read(); completed.Turn != assignment.TurnFinished || !completed.Subscription || completed.Authority != initial.Authority {
		t.Fatal("completion lost binding or positive provider outcome", completed.Turn, completed.Subscription)
	}
	rt.owner.writer = reopen()
	x.rows[0].Head.SHA = strings.Repeat("e", 40)
	x.batch.Items[0].Generation++
	if socket {
		e = rt.slackEngine(f)
		for range 2 {
			if err := f.github.acceptContext(ctx, x.batch); err != nil {
				t.Fatal("relay fan-out", err)
			}
			if err := e.consumeGithub(ctx, x.svc, f); err != nil {
				t.Fatal("targeted reconcile", err)
			}
		}
	} else if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
		t.Fatal("scheduled reconcile", err)
	}
	execute(2)
	if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
		t.Fatal("duplicate scheduled reconcile", err)
	}
	execute(2)
	finished := read()
	if len(finished.Attempts) != 2 || finished.Generation != initial.Generation || finished.Turn != assignment.TurnFinished ||
		finished.Revision.Head != x.rows[0].Head.SHA || finished.Authority != initial.Authority {
		t.Fatalf("new head did not converge: %+v", finished)
	}
	x.batch.Items[0].Generation++
	if err := f.github.acceptContext(ctx, x.batch); err != nil {
		t.Fatal("distinct hint fan-out", err)
	}
	if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
		t.Fatal("distinct same-head reconciliation", err)
	}
	if err := f.github.completeSelected(ctx, x.Policy.Handle, x.Policy.Repo); err != nil || len(f.github.state.Pending) != 0 {
		t.Fatal("scheduled delivery did not prune the exact compatibility wake", err)
	}
	execute(2)
	x.rows[0].Body = "Reviewers: @someone-else"
	if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
		t.Fatal("withdrawal reconciliation", err)
	}
	x.rows[0].Body = "Reviewers: @reader"
	x.rows[0].Head.SHA = strings.Repeat("f", 40)
	if err := rt.owner.scanPulls(ctx, x.svc); err != nil {
		t.Fatal("reassignment reconciliation", err)
	}
	execute(2)
	if !read().Retired {
		t.Fatal("restored membership resurrected a retired binding")
	}
}

func TestRuntimeReconcileCase13(t *testing.T) {
	for _, channel := range []string{"history", "socket"} {
		t.Run(channel, func(t *testing.T) {
			writer := newReconciliationFixtureWriter()
			runtimeCase13(t, writer, func() reconstore.Writer { return writer }, channel == "socket")
		})
	}
}

func TestRuntimeReconcileDoltRestart(t *testing.T) {
	dsn := os.Getenv("OLYMPUS_RECONCILE_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable Dolt fixture")
	}
	if !strings.HasPrefix(dsn, "root@tcp(127.0.0.1:") || !strings.HasSuffix(dsn, ")/i13_fixture") {
		t.Fatal("expected disposable loopback test DSN")
	}
	meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1, Manifest: assignment.Digest{1}}
	store, err := reconstore.Initialize(t.Context(), dsn, meta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runtimeCase13(t, store, func() reconstore.Writer {
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		reopened, err := reconstore.Open(t.Context(), dsn, meta)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reopened.Close() })
		return reopened
	}, true)
}

func TestRuntimeReconcileShadowAndOutage(t *testing.T) {
	writer := newReconciliationFixtureWriter()
	rt, x := runtimeFixture(t, writer, "shadow")
	ctx := t.Context()
	if err := rt.slackPass(ctx, x.f); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(ctx, x.f); !errors.Is(err, errSelected) {
		t.Fatal("shadow can enter execution", err)
	}
	if _, err := os.Stat(filepath.Join(x.f.dir, "calls")); !os.IsNotExist(err) {
		t.Fatal("shadow started model")
	}
	x.write(selectorFile, runtimeSelector{Version: 1, Backend: "dolt", Mode: "active", Dirty: true,
		Metadata: reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1, Manifest: assignment.Digest{1}}})
	for _, op := range []string{"start", "dispatch", "session-run"} {
		if err := command(ctx, op, x.f.dir, io.Discard); !errors.Is(err, errSelected) {
			t.Fatal(op, err)
		}
	}
	if err := command(ctx, "resume", x.f.dir, io.Discard); !errors.Is(err, errStore) {
		t.Fatal("resume without store", err)
	}
	var out bytes.Buffer
	if err := command(ctx, "status", x.f.dir, &out); err != nil {
		t.Fatal(err)
	}
	var dashboard Report
	status := out.String()
	out.Reset()
	if err := command(ctx, "reconcile-report", x.f.dir, &out); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out.Bytes(), &dashboard); err != nil || dashboard.Reconciliation == nil || dashboard.Reconciliation.Available || !dashboard.Degraded || len(dashboard.Work) != 0 {
		t.Fatal(out.String(), err)
	}
	var report selectedReport
	if err := json.Unmarshal([]byte(status), &report); err != nil || report.Available || report.Mode != "active" || !report.Dirty {
		t.Fatal(status, err)
	}
}

func TestRuntimeReconcileCrossProcessRootLock(t *testing.T) {
	if root := os.Getenv("OLYMPUS_RECONCILE_LOCK_FIXTURE"); root != "" {
		lock, err := lockRuntimeRoot(root)
		if err == nil {
			lock.Close()
			t.Fatal("second process acquired the root lock")
		}
		return
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockRuntimeRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestRuntimeReconcileCrossProcessRootLock$")
	cmd.Env = []string{"OLYMPUS_RECONCILE_LOCK_FIXTURE=" + root}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	if err := privatejson.WriteDurable(filepath.Join(root, selectorFile), "broken", 0600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := readRuntimeSelector(root); !found || !errors.Is(err, invalid) {
		t.Fatal("corrupt selector fell back to unmanaged legacy", found, err)
	}
}

func TestRuntimeReconcileMigrationCLI(t *testing.T) {
	dsn := os.Getenv("OLYMPUS_RECONCILE_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable Dolt fixture")
	}
	if !strings.HasPrefix(dsn, "root@tcp(127.0.0.1:") || !strings.HasSuffix(dsn, ")/i13_fixture") {
		t.Fatal("expected disposable loopback test DSN")
	}
	dsn = strings.TrimSuffix(dsn, "/i13_fixture") + "/i13_stage_fixture"
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	p, _ := sessionFixture()
	dir := filepath.Join(root, p.Handle)
	write := func(name string, value any) {
		t.Helper()
		if err := privatejson.WriteDurable(filepath.Join(root, name), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("daemon.json", []string{p.Handle})
	write(filepath.Join(p.Handle, "policy.json"), p)
	write(filepath.Join(p.Handle, "mentions.json"), mentionConfig{Since: "2.0"})
	write("reconciliation-sql.json", dsn)
	write("reconciliation-inspect-sql.json", dsn)
	repositories := map[string]assignment.RepoKey{p.Repo: {Host: "github.com", ID: 10}}
	write("reconciliation-config.json", runtimeConfig{
		Repositories: repositories,
		Members: map[string]runtimeMemberPin{p.Handle: {
			Epoch: 1, Workspace: p.Workspace, Channel: p.Channel, Bot: p.Bot, Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime, Primary: p.Repo,
			Readers: map[string]reconpolicy.ForgePrincipal{p.Repo: {Actor: reconpolicy.ForgeIdentity{Login: p.Reviewer}, App: 7, Installation: 30}},
		}},
	})
	write("reconciliation-migration.json", runtimeMigrationSpec{Installation: "fixture-stage", Epoch: 1,
		Inventory: reconmigration.Inventory{Repositories: repositories}})
	run := func(op string) string {
		t.Helper()
		var out, diagnostics bytes.Buffer
		if code := Run(t.Context(), []string{op, root}, &out, &diagnostics); code != 0 {
			t.Fatalf("%s exit %d: %s", op, code, diagnostics.String())
		}
		return out.String()
	}
	first := run("reconcile-stage")
	if replay := run("reconcile-stage"); replay != first {
		t.Fatal("identical staging import diverged")
	}
	run("reconcile-select")
	if restored := run("reconcile-rollback-check"); restored != "\"legacy-restore\"\n" {
		t.Fatal("clean exact rollback", restored)
	}
	if err := command(t.Context(), "session-run", dir, io.Discard); !errors.Is(err, errSelected) {
		t.Fatal("selected CLI bypass", err)
	}
	run("reconcile-restore-legacy")
	if _, selected, err := readRuntimeSelector(root); err != nil || selected {
		t.Fatal("clean selector remained after verified restore", selected, err)
	}
	run("reconcile-select")
	run("reconcile-activate")
	if restored := run("reconcile-rollback-check"); restored != "\"delivery-only\"\n" {
		t.Fatal("dirty rollback accepted", restored)
	}
	run("reconcile-delivery-only")
	var report selectedReport
	if err := json.Unmarshal([]byte(run("reconcile-status")), &report); err != nil || !report.Dirty || !report.Available || report.Mode != "delivery-only" {
		t.Fatalf("selected report unavailable or stale: %+v %v", report, err)
	}
	var dashboard Report
	if err := json.Unmarshal([]byte(run("reconcile-report")), &dashboard); err != nil || dashboard.Reconciliation == nil || !dashboard.Reconciliation.Available || dashboard.Reconciliation.Mode != "delivery-only" {
		t.Fatalf("dashboard did not reflect the selected store: %+v %v", dashboard, err)
	}
	if err := os.Remove(filepath.Join(root, "reconciliation-sql.json")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	var diagnostics bytes.Buffer
	if code := Daemon(ctx, []string{root}, &diagnostics); code != 0 || !strings.Contains(diagnostics.String(), errStore.Error()) {
		t.Fatal("daemon did not hold across selected-store outage", code, diagnostics.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "journal.json")); !os.IsNotExist(err) {
		t.Fatal("daemon outage created a legacy journal")
	}
}

func TestRuntimeReconcileAssociationDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, text, reason string
		state              assignment.EventState
		conversationOnly   bool
	}{
		{"missing", "<@U2> Please review this when you can", "review-association-missing", assignment.EventRejected, false},
		{"ambiguous", "<@U2> Please review #31 and #32", "review-association-ambiguous", assignment.EventRejected, false},
		{"ordinary-native", "<@U2> How is your morning going?", nativeThreadRoute, assignment.EventPending, false},
		{"ordinary-slack-only", "<@U2> How is your morning going?", "slack-only", assignment.EventPending, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := newReconciliationFixtureWriter()
			rt, x := runtimeFixture(t, writer, "active")
			x.text = test.text
			if test.conversationOnly {
				x.native.EventsSince = ""
				x.write("review-sessions.json", x.native)
			}
			if err := rt.slackPass(t.Context(), x.f); err != nil {
				t.Fatal(err)
			}
			state, _, err := writer.Snapshot(t.Context(), reconstore.Scope{All: true})
			if err != nil || len(state.Assignments) != 0 {
				t.Fatal("unbound source acquired forge authority", err)
			}
			var status selectedReport
			status.add(state)
			member := rt.owner.member(x.Policy.Handle)
			if len(status.Associations) != 1 || status.Observed != 1 ||
				status.Associations[0].Reason != test.reason || status.Associations[0].State != string(test.state) ||
				status.Associations[0].Scope != key(member, assignment.Subject{}) {
				t.Fatalf("source diagnostics %+v", status)
			}
		})
	}
}
