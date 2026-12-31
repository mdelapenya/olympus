package supervisor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const (
	e2eSecondary  = "sample/secondary"
	e2eReviewRoot = "/workspace/review"
	e2eOrdinaryTS = "104.1"
)

type reconcileE2E struct {
	t        *testing.T
	root     string
	dsn      string
	selector runtimeSelector
	config   runtimeConfig
	policy   Policy
	store    *reconstore.Store
}

func e2eDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("OLYMPUS_RECONCILE_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable Dolt fixture")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil || cfg.User != "root" || cfg.Passwd != "" || cfg.Net != "tcp" ||
		!strings.HasPrefix(cfg.Addr, "127.0.0.1:") || cfg.DBName != "i13_fixture" || len(cfg.Params) != 0 {
		t.Fatal("expected disposable loopback test DSN")
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	digest := reconciliationDigest(t.TempDir())
	db := fmt.Sprintf("v14_%x", digest[:12])
	if _, err := admin.ExecContext(t.Context(), "CREATE DATABASE "+db); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP DATABASE "+db); err != nil {
			t.Error(err)
		}
	})
	cfg.DBName = db
	return cfg.FormatDSN()
}

func e2eStore(t *testing.T) (string, reconstore.Metadata, *reconstore.Store) {
	t.Helper()
	dsn := e2eDatabase(t)
	digest := reconciliationDigest(t.TempDir())
	meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "v14", Epoch: 1, Manifest: digest}
	store, err := reconstore.Initialize(t.Context(), dsn, meta)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return dsn, meta, store
}

func newReconcileE2E(t *testing.T, mode, provider string) *reconcileE2E {
	t.Helper()
	return newRuntimeReconcileE2E(t, mode, provider, "codex")
}

func newRuntimeReconcileE2E(t *testing.T, mode, provider, runtime string) *reconcileE2E {
	t.Helper()
	dsn, meta, store := e2eStore(t)
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	p, _ := sessionFixture()
	p.TeamRoot, p.Runtime = root, runtime
	x := &reconcileE2E{t: t, root: root, dsn: dsn, store: store, policy: p,
		selector: runtimeSelector{Version: 1, Backend: "dolt", Mode: mode, Metadata: meta, Dirty: true},
		config: runtimeConfig{Shadow: mode == "shadow",
			Repositories: map[string]assignment.RepoKey{
				p.Repo: {Host: "github.com", ID: 10}, e2eSecondary: {Host: "github.com", ID: 11}},
			Members: map[string]runtimeMemberPin{}}}
	x.enroll(p, true)
	x.write("daemon.json", []string{p.Handle})
	x.write("reconciliation-config.json", x.config)
	x.write(selectorFile, x.selector)
	x.write(runtimeSQLFile(x.selector), dsn)
	x.write("reconciliation-inspect-sql.json", dsn)
	x.script(p.Handle+"/connect-provider", fmt.Sprintf(`#!/bin/sh
exec /usr/bin/curl --noproxy '*' --silent --show-error --fail --max-time 10 --data-binary @- %s/provider
`, provider))
	x.write("team/agents.json", map[string]any{p.Handle: map[string]string{
		"sandbox": p.Guest, "sandboxId": p.SandboxID, "repository": p.Repo,
		"runtime": p.Runtime, "role": p.Role, "githubApp": p.Reviewer, "slackBotUser": p.Bot}})
	x.script("sbx", fmt.Sprintf(`#!/bin/sh
case "$1" in
ls) printf '%%s\n' '[{"name":"test","id":"fixture","status":"running"}]' ;;
exec) printf '%%s\n' '%s' ;;
--no-input)
 test "$2" = run && test "$3" = --no-progress && test "$4" = --name &&
 test "$5" = test && test "$6" = --workdir && test "$8" = -- || exit 2
 printf '%%s\n' "$7" >> "$HOME/starts"
 /usr/bin/curl --noproxy '*' --silent --show-error --fail --max-time 10 --data-binary "$7" %s/start > /dev/null || exit 3
 case "$9" in
 exec)
  test "${10}" = --json || exit 5
  printf '%%s\n' '{"type":"thread.started","thread_id":"%s"}'
  printf '%%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"OLYMPUS COMPLETE"}}' ;;
 -p)
  test "${10}" = --verbose && test "${11}" = --output-format && test "${12}" = stream-json || exit 6
  printf '%%s\n' '{"type":"system","subtype":"init","session_id":"%s"}'
  printf '%%s\n' '{"type":"result","subtype":"success","result":"OLYMPUS COMPLETE"}' ;;
 *) exit 7 ;;
 esac ;;
*) exit 4 ;;
esac
`, nativeID, provider, nativeID, nativeID))
	return x
}

func (x *reconcileE2E) enroll(p Policy, secondary bool) {
	pin := runtimeMemberPin{Epoch: 1, Workspace: p.Workspace, Channel: p.Channel, Bot: p.Bot,
		Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime, Primary: p.Repo,
		Readers: map[string]reconpolicy.ForgePrincipal{
			p.Repo: {Actor: reconpolicy.ForgeIdentity{Login: p.Reviewer}, App: 7, Installation: 30}}}
	review := reviewEnrollment{Member: p.Handle, Repo: p.Repo, Root: e2eReviewRoot, TeamDir: "/workspace/team", Since: "9.0", EventsSince: "9.0"}
	if secondary {
		pin.Readers[e2eSecondary] = reconpolicy.ForgePrincipal{Actor: reconpolicy.ForgeIdentity{Login: p.Reviewer}, App: 7, Installation: 31}
		review.Repositories = map[string]string{e2eSecondary: "9.0"}
		x.write(p.Handle+"/review-repositories.json", map[string][]Candidate{e2eSecondary: {{Login: p.Author, Bot: p.Sender}}})
	}
	x.config.Members[p.Handle] = pin
	x.write(p.Handle+"/policy.json", p)
	x.write(p.Handle+"/mentions.json", mentionConfig{Since: "2.0"})
	x.write(p.Handle+"/review-sessions.json", review)
}

func (x *reconcileE2E) write(rel string, value any) {
	x.t.Helper()
	if err := privatejson.WriteDurable(filepath.Join(x.root, rel), value, 0600); err != nil {
		x.t.Fatal(err)
	}
}

func (x *reconcileE2E) script(rel, script string) {
	x.t.Helper()
	if err := os.WriteFile(filepath.Join(x.root, rel), []byte(script), 0700); err != nil {
		x.t.Fatal(err)
	}
}

func (x *reconcileE2E) state() reconstore.State {
	x.t.Helper()
	ctx, cancel := context.WithTimeout(x.t.Context(), 5*time.Second)
	defer cancel()
	state, _, err := x.store.Snapshot(ctx, reconstore.Scope{All: true})
	if err != nil {
		x.t.Fatal(err)
	}
	return state
}

func (x *reconcileE2E) row(state reconstore.State, repo string, number uint64) assignment.Assignment {
	k := assignment.AssignmentKey{
		Member: assignment.MemberKey{Installation: x.selector.Metadata.Installation, Member: x.policy.Handle},
		Role:   assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Repo: x.config.Repositories[repo], Number: number}}
	return state.Assignments[k]
}

type e2eProcess struct {
	t    *testing.T
	cmd  *exec.Cmd
	log  string
	done bool
}

func (x *reconcileE2E) start(mode string) *e2eProcess {
	x.t.Helper()
	bin, err := os.Executable()
	if err != nil {
		x.t.Fatal(err)
	}
	log, err := os.CreateTemp(x.root, "daemon-")
	if err != nil {
		x.t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.CommandContext(x.t.Context(), bin, "-test.run=^TestReconcileE2ECase13$", "-test.v")
	cmd.Env = []string{"HOME=" + x.root, "PATH=" + x.root, "V14_FIXTURE=" + x.root, "V14_MODE=" + mode}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		x.t.Fatal(err)
	}
	p := &e2eProcess{t: x.t, cmd: cmd, log: log.Name()}
	x.t.Cleanup(func() {
		if !p.done {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if x.t.Failed() {
			x.t.Log(p.diagnostics())
		}
	})
	return p
}

func (p *e2eProcess) diagnostics() string {
	raw, _ := os.ReadFile(p.log)
	return string(raw)
}

func (p *e2eProcess) kill() {
	p.t.Helper()
	if p.done {
		p.t.Fatal("fixture process already waited")
	}
	p.done = true
	if err := p.cmd.Process.Kill(); err != nil {
		p.t.Fatal(err, p.diagnostics())
	}
	var exit *exec.ExitError
	if err := p.cmd.Wait(); !errors.As(err, &exit) || exit.Exited() {
		p.t.Fatal("expected killed process", err, p.diagnostics())
	}
}

func e2eUntil(t *testing.T, description string, check func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !check() {
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for", description)
		case <-tick.C:
		}
	}
}

// The stock branch enters the CLI daemon. Fault modes wrap its SQL writer.
func runReconcileE2EProcess(t *testing.T) {
	root := os.Getenv("V14_FIXTURE")
	if root == "" {
		t.Fatal("missing subprocess fixture root")
	}
	mode := os.Getenv("V14_MODE")
	if mode == "stock" {
		if code := Daemon(t.Context(), []string{root}, os.Stderr); code != 0 {
			t.Fatal("daemon exit", code)
		}
		return
	}
	lock, err := lockRuntimeRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	selector, found, err := readRuntimeSelector(root)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	groups, err := loadGroups(root)
	if err != nil {
		t.Fatal(err)
	}
	var cfg runtimeConfig
	if err := readPrivate(filepath.Join(root, "reconciliation-config.json"), &cfg); err != nil {
		t.Fatal(err)
	}
	store, err := openRuntimeStore(t.Context(), root, runtimeSQLFile(selector), selector.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	writer := &e2eFaultWriter{Writer: store, mode: mode, root: root}
	rt, err := newSelectedRuntime(root, selector, cfg, groups, writer)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.run(t.Context(), os.Stderr); err != nil {
		t.Fatal(err)
	}
}

type e2eFaultWriter struct {
	reconstore.Writer
	mode, root string
}

func (w *e2eFaultWriter) stop(ctx context.Context, phase string) error {
	if err := os.WriteFile(filepath.Join(w.root, phase), []byte(phase), 0600); err != nil {
		return err
	}
	// The startup barrier can be the only runnable work in the child.
	// Keep the same bounded deadline as the parent observation helper.
	bounded, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	<-bounded.Done()
	return bounded.Err()
}

func (w *e2eFaultWriter) ObserveAndFanout(ctx context.Context, id reconstore.ChangeID, epoch uint64, batches ...reconstore.Fanout) (reconstore.CommitReceipt, error) {
	if w.mode == "before-fanout" && len(batches) > 0 && batches[0].Delivery.Delivery.Relay.Generation == 1 {
		return reconstore.CommitReceipt{}, w.stop(ctx, w.mode)
	}
	receipt, err := w.Writer.ObserveAndFanout(ctx, id, epoch, batches...)
	if err == nil && w.mode == "after-fanout" && len(batches) > 0 && batches[0].Delivery.Delivery.Relay.Generation == 1 {
		return receipt, w.stop(ctx, w.mode)
	}
	return receipt, err
}

func (w *e2eFaultWriter) AllocateRead(ctx context.Context, scope reconstore.ScanScope) (reconstore.ReadToken, error) {
	if w.mode == "team-wake-prefix" && scope.Provider == "github" && scope.Endpoint == "detail" && !targeted(ctx) {
		return reconstore.ReadToken{}, reconstore.ErrUnavailable
	}
	return w.Writer.AllocateRead(ctx, scope)
}

func (w *e2eFaultWriter) Apply(ctx context.Context, id reconstore.ChangeID, expect reconstore.Expect, delta reconstore.Delta) (reconstore.CommitReceipt, error) {
	receipt, err := w.Writer.Apply(ctx, id, expect, delta)
	if err != nil {
		return receipt, err
	}
	if w.mode == "team-wake-prefix" && targeted(ctx) {
		for _, update := range delta.Records {
			if row, ok := update.Value.(reconstore.Recipient); ok &&
				row.Delivery.Relay.Generation == 2 && row.State == assignment.EventDelivered {
				return receipt, w.stop(ctx, w.mode)
			}
		}
	}
	for _, row := range delta.Assignments {
		for _, attempt := range row.Attempts {
			if w.mode == string(attempt.State) {
				// The production launch authorization context is short. Hold
				// until the parent sends SIGKILL, including past its deadline.
				return receipt, w.stop(context.WithoutCancel(ctx), w.mode)
			}
		}
	}
	return receipt, nil
}

func TestReconcileE2ECase13(t *testing.T) {
	if os.Getenv("V14_FIXTURE") != "" {
		runReconcileE2EProcess(t)
		return
	}
	f := newE2EForge()
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	active := newReconcileE2E(t, "active", server.URL)
	member := assignment.MemberKey{Installation: active.selector.Metadata.Installation, Member: active.policy.Handle}
	slackRef := func(ts string) assignment.EventRef {
		return slackReviewEvent(member, slackSource(active.policy, message{Ts: ts, User: active.policy.Sender, Text: f.text[ts]}))
	}
	primaryOrigin, secondaryOrigin := slackRef("102.1"), slackRef("103.1")
	ordinary, missing, ambiguous := slackRef(e2eOrdinaryTS), slackRef("105.1"), slackRef("106.1")
	shadow := newReconcileE2E(t, "shadow", server.URL)
	relay := newE2ERelay()
	items := active.relay(relay, active.policy.Handle)
	shadow.relay(relay, shadow.policy.Handle)

	// A persisted selector exists before the DSN is restored. Exercise the
	// production startup retry loop instead of replacing its writer in place.
	pause := filepath.Join(active.policy.Handle, "pause-reviewer")
	active.write(pause, true)
	if err := os.Remove(filepath.Join(active.root, runtimeSQLFile(active.selector))); err != nil {
		t.Fatal(err)
	}
	stock := active.start("stock")
	e2eUntil(t, "selected-store outage diagnosis", func() bool {
		return strings.Contains(stock.diagnostics(), errStore.Error())
	})
	if n, _ := relay.counts(); n != 0 || len(active.state().Records) != 0 {
		t.Fatal("startup consumed input before opening the selected store")
	}
	active.write(runtimeSQLFile(active.selector), active.dsn)
	// Intake updates the same member's records that the launch CAS checks.
	// Let Slack finish classifying the startup page before enabling releases.
	e2eUntil(t, "durable classification of the startup Slack page", func() bool {
		state := active.state()
		return e2eSlackDisposition(state, primaryOrigin, assignment.EventQueued, "review-queued") &&
			e2eSlackDisposition(state, secondaryOrigin, assignment.EventQueued, "review-queued") &&
			e2eSlackDisposition(state, ordinary, assignment.EventPending, nativeThreadRoute) &&
			e2eSlackDisposition(state, missing, assignment.EventRejected, "review-association-missing") &&
			e2eSlackDisposition(state, ambiguous, assignment.EventRejected, "review-association-ambiguous")
	})
	if len(f.launchLog()) != 0 || len(f.threadLaunchLog()) != 0 {
		t.Fatal("stock launched work while the startup fixture was paused")
	}
	if err := os.Remove(filepath.Join(active.root, pause)); err != nil {
		t.Fatal(err)
	}
	e2eUntil(t, "stock reviews on both independently enrolled repositories", func() bool {
		state := active.state()
		return active.row(state, active.policy.Repo, 31).Turn == assignment.TurnFinished &&
			active.row(state, e2eSecondary, 31).Turn == assignment.TurnFinished
	})
	initial := active.state()
	primary := active.row(initial, active.policy.Repo, 31)
	secondary := active.row(initial, e2eSecondary, 31)
	if primary.Authority != primaryOrigin || secondary.Authority != secondaryOrigin {
		t.Fatal("same-number bindings did not retain the exact Slack sources")
	}
	assertE2EReviewAttempts(t, primary, head)
	assertE2EReviewAttempts(t, secondary, head)
	compareStarts := func(primaryHeads ...string) {
		t.Helper()
		var primaryStarts []string
		var secondaryStarts int
		for _, start := range f.launchLog() {
			if start == e2eSecondary+"@"+head {
				secondaryStarts++
			} else {
				primaryStarts = append(primaryStarts, start)
			}
		}
		if secondaryStarts != 1 {
			t.Fatalf("got %d secondary starts, want 1", secondaryStarts)
		}
		compareE2EStarts(t, primaryStarts, primaryHeads...)
	}
	association := func(ref assignment.EventRef, subject assignment.Subject, state assignment.EventState, reason string) runtimeAssociation {
		row := assignmentRecipient(ref)
		return runtimeAssociation{Scope: key(member, subject), Delivery: key(row.Key().ID), State: string(state), Reason: reason}
	}
	noSubject := assignment.Subject{}
	wantAssociations := []runtimeAssociation{
		association(primary.Authority, e2eSubject(10), assignment.EventDelivered, "work-delivered"),
		association(secondary.Authority, e2eSubject(11), assignment.EventDelivered, "work-delivered"),
		association(ordinary, noSubject, assignment.EventDelivered, ""),
		association(missing, noSubject, assignment.EventRejected, "review-association-missing"),
		association(ambiguous, noSubject, assignment.EventRejected, "review-association-ambiguous"),
	}
	e2eUntil(t, "exact Slack associations and completed ordinary native thread", func() bool {
		state := active.state()
		if len(state.Assignments) != 2 || !completedNativeThread(state, ordinary) {
			return false
		}
		var report selectedReport
		report.add(state)
		for _, want := range wantAssociations {
			if !slices.Contains(report.Associations, want) {
				return false
			}
		}
		return true
	})
	compareThreadStarts := func() {
		t.Helper()
		want := filepath.Join(e2eReviewRoot, "threads", key(active.policy.Workspace, active.policy.Channel, active.policy.Bot, e2eOrdinaryTS))
		if got := f.threadLaunchLog(); !slices.Equal(got, []string{want}) {
			t.Fatalf("ordinary launch paths = %v, want exactly one %s", got, want)
		}
	}
	compareStarts(head)
	compareThreadStarts()
	stock.kill()

	beforeShadow, _ := relay.counts()
	observer := shadow.start("stock")
	e2eUntil(t, "shadow consumes the identical provider history", func() bool {
		return len(shadow.state().Assignments) == 2
	})
	seen := shadow.state()
	for _, want := range []assignment.Assignment{primary, secondary} {
		got := seen.Assignments[want.Key]
		if got.Key != want.Key || got.Authority != want.Authority || got.Revision != want.Revision ||
			got.Generation != want.Generation || got.Grant != want.Grant || !got.Subscription || len(got.Attempts) != 0 {
			t.Fatalf("shadow association diverged for repo %d", want.Key.Target.Repo.ID)
		}
	}
	observer.kill()
	afterShadow, acked := relay.counts()
	if beforeShadow != afterShadow || acked != 0 {
		t.Fatal("shadow acquired relay or execution effects", beforeShadow, afterShadow, acked)
	}
	compareStarts(head)
	if _, err := os.Stat(filepath.Join(shadow.root, "github-inbox.json")); !os.IsNotExist(err) {
		t.Fatal("shadow changed a compatibility checkpoint", err)
	}

	if !primary.Subscription || !secondary.Subscription {
		t.Fatal("completion lost the retained review subscription")
	}

	// History is no longer a work input. Exact source rereads are still
	// available for final evidence when a GitHub-only wake advances the head.
	next := strings.Repeat("e", 40)
	f.mu.Lock()
	f.hideSlack, f.revision[active.policy.Repo], f.stalled[e2eSecondary] = true, next, true
	f.mu.Unlock()
	batch := relay.offer(items...)
	runner := active.start("stock")
	relay.incoming(t, batch)
	if n := len(e2eRelayRows(active.state(), 1)); n != 2 {
		t.Fatalf("ACK read back %d durable recipients, want 2", n)
	}
	relay.offer()
	relay.allowed <- struct{}{}
	e2eUntil(t, "completed GitHub-only successor", func() bool {
		row := active.row(active.state(), active.policy.Repo, 31)
		if row.Revision.Head != next || row.Turn != assignment.TurnFinished {
			return false
		}
		for _, attempt := range row.Attempts {
			if attempt.Reservation.Revision.Head == next &&
				attempt.State == assignment.AttemptFinished && attempt.Result == assignment.TurnFinished &&
				attempt.Progress != (assignment.Digest{}) {
				return true
			}
		}
		return false
	})
	completed := active.state()
	got := active.row(completed, active.policy.Repo, 31)
	assertE2EReviewAttempts(t, got, head, next)
	assertE2EReviewAttempts(t, active.row(completed, e2eSecondary, 31), head)
	if got.Generation != primary.Generation || got.Authority != primary.Authority || !got.Subscription {
		t.Fatal("GitHub-only successor changed the original authority")
	}
	acks := map[assignment.EventRef]bool{}
	for _, record := range completed.Records {
		if ack, ok := record.Value.(reconstore.WorkAck); ok && ack.State == assignment.EventDelivered {
			acks[ack.Event] = true
		}
	}
	if len(acks) != 3 || !acks[primary.Authority] || !acks[secondary.Authority] {
		t.Fatal("missing or duplicate application acknowledgment", len(acks))
	}
	compareStarts(head, next)
	rows := e2eRelayRows(active.state(), 1)
	if rows[e2eSubject(11)].State != assignment.EventPending {
		t.Fatalf("failed secondary detail did not keep its wake pending: %+v", rows[e2eSubject(11)])
	}

	items[0].Generation++
	duplicate := relay.offer(items[0])
	relay.incoming(t, duplicate)
	relay.offer()
	relay.allowed <- struct{}{}
	e2eUntil(t, "same-head hint terminal while secondary remains stalled", func() bool {
		return e2eRelayRows(active.state(), 2)[e2eSubject(10)].State == assignment.EventDelivered
	})
	compareStarts(head, next)
	runner.kill()

	f.mu.Lock()
	f.stalled[e2eSecondary], f.removed[active.policy.Repo] = false, true
	f.mu.Unlock()
	stock = active.start("stock")
	e2eUntil(t, "positive withdrawal after restart", func() bool {
		return active.row(active.state(), active.policy.Repo, 31).Retired
	})
	stock.kill()
	f.mu.Lock()
	f.removed[active.policy.Repo], f.revision[active.policy.Repo] = false, strings.Repeat("f", 40)
	f.mu.Unlock()
	items[0].Generation++
	batch = relay.offer(items[0])
	runner = active.start("stock")
	relay.incoming(t, batch)
	relay.offer()
	relay.allowed <- struct{}{}
	e2eUntil(t, "retired head hint rejected", func() bool {
		return e2eRelayRows(active.state(), 3)[e2eSubject(10)].State == assignment.EventRejected
	})
	compareStarts(head, next)
	runner.kill()
	compareThreadStarts()
	if state := active.state(); len(state.Assignments) != 2 || !completedNativeThread(state, ordinary) {
		t.Fatal("restart changed native-thread completion or assigned forge work to the ordinary Slack input")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.posts != 0 || f.reads["/repos/sample/secondary/pulls/31"] == 0 {
		t.Fatal("unexpected Slack publication or missing secondary detail reads")
	}
	t.Log("stock started two primary heads and one independent secondary review, retained the failed secondary wake and rejected the retired primary head")
}

func e2eSlackDisposition(state reconstore.State, ref assignment.EventRef, wantState assignment.EventState, reason string) bool {
	row, ok := state.Records[assignmentRecipient(ref).Key()].Value.(reconstore.Recipient)
	return ok && row.State == wantState && row.Reason == reason && row.Proof != (assignment.Digest{})
}

func assertE2EReviewAttempts(t *testing.T, row assignment.Assignment, heads ...string) {
	t.Helper()
	finished := make(map[string]assignment.Reservation, len(heads))
	var unstarted []assignment.Reservation
	for id, attempt := range row.Attempts {
		res := attempt.Reservation
		head := res.Revision.Head
		if !slices.Contains(heads, head) || res.Assignment != row.Key || res.Generation != row.Generation {
			t.Fatalf("unexpected attempt %d for repo %d, head %s, generation %d", res.Attempt, row.Key.Target.Repo.ID, head, res.Generation)
		}
		switch attempt.State {
		case assignment.AttemptFinished:
			if _, duplicate := finished[head]; duplicate || attempt.Result != assignment.TurnFinished ||
				attempt.Process == "" || attempt.Native != nativeID || attempt.Progress == (assignment.Digest{}) {
				t.Fatalf("invalid completed review attempt %d for repo %d, head %s (duplicate=%t result=%s process=%t native=%t progress=%t)",
					res.Attempt, row.Key.Target.Repo.ID, head, duplicate, attempt.Result, attempt.Process != "",
					attempt.Native == nativeID, attempt.Progress != (assignment.Digest{}))
			}
			finished[head] = res
		case assignment.AttemptRejected:
			// A recovered reservation can be retained without ever reaching
			// launch authorization. Require its exact rejection proof.
			proof := reconciliationDigest("launch-outcome", fmt.Sprintf("%x", id), string(assignment.AttemptRejected),
				"abandoned-before-launch", "", "", "")
			if attempt.Reason != "abandoned-before-launch" || len(attempt.Evidence) != 1 ||
				attempt.Evidence[assignment.AttemptRejected] != proof || attempt.Process != "" || attempt.Native != "" ||
				attempt.Review != nil || attempt.Result != "" || attempt.Progress != (assignment.Digest{}) {
				t.Fatalf("unproven no-start attempt %d for repo %d, head %s, reason %q", res.Attempt, row.Key.Target.Repo.ID, head, attempt.Reason)
			}
			unstarted = append(unstarted, res)
		default:
			t.Fatalf("unresolved review attempt %d for repo %d, head %s, state %s, reason %q", res.Attempt, row.Key.Target.Repo.ID, head, attempt.State, attempt.Reason)
		}
	}
	for _, head := range heads {
		if _, ok := finished[head]; !ok {
			t.Fatalf("repo %d has no completed review attempt for head %s", row.Key.Target.Repo.ID, head)
		}
	}
	for _, res := range unstarted {
		retry := finished[res.Revision.Head]
		if res.Attempt >= retry.Attempt || res.Revision != retry.Revision || res.Source != retry.Source ||
			res.Grant != retry.Grant || !slices.Equal(res.Events, retry.Events) {
			t.Fatalf("repo %d retried a different delivery after attempt %d", row.Key.Target.Repo.ID, res.Attempt)
		}
	}
}

func e2eRelayRows(state reconstore.State, generation uint64) map[assignment.Subject]reconstore.Recipient {
	rows := map[assignment.Subject]reconstore.Recipient{}
	for _, record := range state.Records {
		if row, ok := record.Value.(reconstore.Recipient); ok && row.Delivery.Relay.Generation == generation {
			rows[row.Delivery.Relay.Subject] = row
		}
	}
	return rows
}

func TestReconcileE2ETeamContribution(t *testing.T) {
	for _, runtime := range []string{"codex", "claude"} {
		t.Run(runtime, func(t *testing.T) {
			const repo = "sample/service"
			f := newE2EForge()
			delete(f.text, "103.1")
			next := strings.Repeat("e", 40)
			f.advanceOnStart[repo], f.commentsOnly[repo] = next, true
			server := httptest.NewServer(http.HandlerFunc(f.serve))
			t.Cleanup(server.Close)
			x := newRuntimeReconcileE2E(t, "active", server.URL, runtime)
			relay := newE2ERelay()
			items := x.relay(relay, x.policy.Handle)
			first := x.start("stock")
			t.Cleanup(func() {
				if t.Failed() {
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					state, _, err := x.store.Snapshot(ctx, reconstore.Scope{All: true})
					if err != nil {
						t.Log(err)
						return
					}
					row := x.row(state, repo, 31)
					t.Logf("launches=%v head=%s turn=%s attempts=%d first-wake=%s", f.launchLog(), row.Revision.Head,
						row.Turn, len(row.Attempts), e2eRelayRows(state, 1)[e2eSubject(10)].State)
				}
			})
			e2eUntil(t, "enrolled reviewer terminal turn after the branch advances", func() bool {
				row := x.row(x.state(), repo, 31)
				for _, attempt := range row.Attempts {
					if attempt.Reservation.Revision.Head == head && attempt.State == assignment.AttemptFinished {
						return true
					}
				}
				return false
			})
			before := x.row(x.state(), repo, 31)
			first.kill()
			if before.Turn == assignment.TurnFinished || len(before.Effects) != 0 || !before.Subscription {
				t.Fatal("terminal marker or changed head advanced review approval")
			}
			batch := relay.offer(items[0])
			restart := x.start("team-wake-prefix")
			relay.incoming(t, batch)
			relay.offer()
			relay.allowed <- struct{}{}
			e2eUntil(t, "exact successor launched after a GitHub-only head wake", func() bool {
				row := x.row(x.state(), repo, 31)
				for _, attempt := range row.Attempts {
					if attempt.Reservation.Revision.Head == next && attempt.State == assignment.AttemptFinished {
						return len(attempt.Reservation.Events) == 1 && row.Events[attempt.Reservation.Events[0]].State == assignment.EventDelivered
					}
				}
				return false
			})
			items[0].Generation++
			batch = relay.offer(items[0])
			relay.incoming(t, batch)
			relay.offer()
			relay.allowed <- struct{}{}
			e2eUntil(t, "duplicate relay ACK accepted", func() bool {
				_, acknowledgments := relay.counts()
				return acknowledgments == 2
			})
			e2eUntil(t, "duplicate wake committed before checkpoint prune", x.writeProcessGate("team-wake-prefix"))
			restart.kill()
			checkpoint := x.githubCheckpoint()
			id := key(x.policy.Handle, items[0].Key)
			if work := checkpoint.Pending[id]; work.Item.Generation != 2 || work.Scheduled {
				t.Fatalf("missing terminal SQL and unpruned checkpoint prefix: %+v", work)
			}
			state := x.state()
			if e2eRelayRows(state, 1)[e2eSubject(10)].State != assignment.EventQueued ||
				e2eRelayRows(state, 2)[e2eSubject(10)].State != assignment.EventDelivered {
				t.Fatal("unexpected durable recipient states before restart")
			}
			x.disableOptionalGithub()
			// A later scheduled read completes the old transport recipient.
			// Native delivery already committed the exact application receipt.
			restart = x.start("stock")
			e2eUntil(t, "scheduled startup completes the original head wake", func() bool {
				state := x.state()
				return e2eRelayRows(state, 1)[e2eSubject(10)].State == assignment.EventDelivered &&
					e2eRelayRows(state, 2)[e2eSubject(10)].State == assignment.EventDelivered &&
					len(x.githubCheckpoint().Pending) == 0
			})
			restart.kill()
			state = x.state()
			after := x.row(state, repo, 31)
			if len(state.Assignments) != 1 || after.Turn == assignment.TurnFinished || len(after.Effects) != 0 ||
				len(after.Attempts) != 2 || after.Revision.Head != next || after.Generation != before.Generation ||
				after.Authority != before.Authority || after.Grant != before.Grant || !after.Subscription {
				t.Fatal("head observation gained approval, author authority or duplicate delivery")
			}
			delivered := map[assignment.EventRef]bool{}
			for _, attempt := range after.Attempts {
				if attempt.State != assignment.AttemptFinished || len(attempt.Reservation.Events) != 1 {
					t.Fatalf("unexpected attempt after restart: %+v", attempt)
				}
				event := attempt.Reservation.Events[0]
				if delivered[event] || after.Events[event].State != assignment.EventDelivered {
					t.Fatal("missing or duplicate exact application receipt")
				}
				delivered[event] = true
			}
			acks := map[assignment.EventRef]int{}
			for _, record := range state.Records {
				if ack, ok := record.Value.(reconstore.WorkAck); ok && ack.State == assignment.EventDelivered {
					acks[ack.Event]++
				}
			}
			if len(acks) != len(delivered) {
				t.Fatalf("got %d application receipt identities, want %d", len(acks), len(delivered))
			}
			for event := range delivered {
				if acks[event] != 1 {
					t.Fatalf("got %d application receipts for one event", acks[event])
				}
			}
			if _, acknowledgments := relay.counts(); acknowledgments != 2 {
				t.Fatal("restart relied on a relay replay")
			}
			compareE2EStarts(t, f.launchLog(), head, next)
		})
	}
}

func TestReconcileE2ERelayCrash(t *testing.T) {
	f := newE2EForge()
	f.hideSlack, f.stalled["sample/service"] = true, true
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	x := newReconcileE2E(t, "delivery-only", server.URL)
	p2 := x.policy
	p2.Handle, p2.Bot = "second-reader", "U9"
	x.enroll(p2, false)
	x.write("daemon.json", []string{x.policy.Handle, p2.Handle})
	x.write("reconciliation-config.json", x.config)
	relay := newE2ERelay()
	items := x.relay(relay, x.policy.Handle, p2.Handle)
	batch := relay.offer(items[0])

	pre := x.start("before-fanout")
	e2eUntil(t, "pre-fan-out boundary", x.writeProcessGate("before-fanout"))
	assertFanout := func(want int) map[assignment.MemberKey]reconstore.Row {
		t.Helper()
		members := map[assignment.MemberKey]reconstore.Row{}
		deliveries := 0
		for _, v := range x.state().Records {
			switch row := v.Value.(type) {
			case reconstore.Delivery:
				if row.Delivery.Relay.Subject == e2eSubject(10) {
					deliveries++
					if len(row.Recipients) != 2 {
						t.Fatalf("incomplete delivery fan-out %+v", row.Recipients)
					}
				}
			case reconstore.Recipient:
				if row.Delivery.Relay.Subject == e2eSubject(10) {
					members[row.Member] = v
				}
			}
		}
		if len(members) != want || (want == 0 && deliveries != 0) || (want != 0 && deliveries != 1) {
			t.Fatalf("durable fan-out deliveries=%d members=%d, want members=%d", deliveries, len(members), want)
		}
		return members
	}
	assertFanout(0)
	select {
	case <-relay.entered:
		t.Fatal("relay ACK preceded durable fan-out")
	default:
	}
	pre.kill()

	committed := x.start("stock")
	relay.incoming(t, batch)
	before := assertFanout(2)
	committed.kill() // ACK request sent, relay has deliberately not committed it.
	select {
	case <-relay.interrupted:
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not observe the closed ACK connection")
	}
	if _, n := relay.counts(); n != 0 {
		t.Fatal("relay unexpectedly committed the interrupted ACK")
	}
	replay := x.start("stock")
	relay.incoming(t, batch)
	if after := assertFanout(2); !reflect.DeepEqual(before, after) {
		t.Fatal("redelivery changed the held durable recipient rows")
	}
	relay.offer()
	relay.allowed <- struct{}{}
	e2eUntil(t, "one ACK committed by the relay", func() bool {
		_, n := relay.counts()
		return n == 1
	})
	replay.kill()
	beforeRestart, _ := relay.counts()
	afterACK := x.start("stock")
	e2eUntil(t, "relay polled again after ACK and restart", func() bool {
		var checkpoint githubState
		reads, _ := relay.counts()
		return reads > beforeRestart && readPrivate(filepath.Join(x.root, "github-inbox.json"), &checkpoint) == nil &&
			len(checkpoint.Pending) == 2 && len(assertFanout(2)) == 2
	})
	afterACK.kill()
	if _, n := relay.counts(); n != 1 {
		t.Fatal("unexpected ACK after the relay removed its batch", n)
	}
	t.Log("SIGKILL before fan-out, after durable two-member fan-out with ACK uncommitted, and after ACK commit")
}

func TestReconcileE2ELaunchRecovery(t *testing.T) {
	for _, phase := range []string{"reserved", "starting", "running"} {
		t.Run(phase, func(t *testing.T) {
			f := newE2EForge()
			delete(f.text, "103.1")
			server := httptest.NewServer(http.HandlerFunc(f.serve))
			t.Cleanup(server.Close)
			x := newReconcileE2E(t, "active", server.URL)
			first := x.start(phase)
			e2eUntil(t, "durable "+phase, x.writeProcessGate(phase))
			var original assignment.LaunchID
			for id := range x.row(x.state(), x.policy.Repo, 31).Attempts {
				original = id
			}
			if original == (assignment.LaunchID{}) {
				t.Fatal("no durable attempt at the interruption boundary")
			}
			var starts []string
			if phase == "running" {
				starts = []string{head}
			}
			compareE2EStarts(t, f.launchLog(), starts...)
			first.kill()
			restart := x.start("stock")
			if phase == "reserved" {
				e2eUntil(t, "reserved-only attempt reclaimed and replaced once", func() bool {
					row := x.row(x.state(), x.policy.Repo, 31)
					previous := row.Attempts[original]
					return previous.State == assignment.AttemptRejected && previous.Reason == "abandoned-before-launch" &&
						len(row.Attempts) == 2 && row.Turn == assignment.TurnFinished
				})
				assertE2EReviewAttempts(t, x.row(x.state(), x.policy.Repo, 31), head)
				compareE2EStarts(t, f.launchLog(), head)
			} else {
				e2eUntil(t, "starting authorization quarantined without a guest receipt", func() bool {
					row := x.row(x.state(), x.policy.Repo, 31)
					previous := row.Attempts[original]
					return previous.State == assignment.AttemptAmbiguous && previous.Reason == "native-receipt-lookup-unsupported" &&
						len(row.Attempts) == 1
				})
				compareE2EStarts(t, f.launchLog(), starts...)
			}
			restart.kill()
			t.Log("SIGKILL at", phase, "with exact durable attempt recovery")
		})
	}
}

func (x *reconcileE2E) disableOptionalGithub() {
	x.t.Helper()
	var config githubConfig
	if err := readPrivate(filepath.Join(x.root, "github-wake.json"), &config); err != nil {
		x.t.Fatal(err)
	}
	for i := range config.Budgets {
		config.Budgets[i].Limit = 0
	}
	x.write("github-wake.json", config)
}

func (x *reconcileE2E) githubCheckpoint() githubState {
	x.t.Helper()
	var state githubState
	if err := readPrivate(filepath.Join(x.root, "github-inbox.json"), &state); err != nil {
		x.t.Fatal(err)
	}
	return state
}

func TestReconcileE2ELegacyRelayCarryover(t *testing.T) {
	for _, enrolled := range []bool{true, false} {
		name := "authorized"
		if !enrolled {
			name = "unverified-member"
		}
		t.Run(name, func(t *testing.T) {
			f := newE2EForge()
			f.hideSlack, f.removed["sample/service"] = true, true
			server := httptest.NewServer(http.HandlerFunc(f.serve))
			t.Cleanup(server.Close)
			x := newReconcileE2E(t, "delivery-only", server.URL)
			relay := newE2ERelay()
			p2 := x.policy
			p2.Handle, p2.Bot = "second-reader", "U9"
			x.enroll(p2, false)
			x.write("daemon.json", []string{x.policy.Handle, p2.Handle})
			x.write("reconciliation-config.json", x.config)
			item := x.relay(relay, x.policy.Handle, p2.Handle)[0]
			member := x.policy.Handle
			if !enrolled {
				member = "removed-reader"
			}
			id := key(member, item.Key)
			epoch := strings.Repeat("a", 64)
			x.write("github-inbox.json", githubState{
				Version: 1, Epoch: epoch, High: map[string]int64{id: item.Generation}, Usage: map[int64]githubUsage{},
				Pending: map[string]githubWork{id: {Epoch: epoch, Item: item, Member: member, Repository: x.policy.Repo, Deferred: time.Now().UTC()}},
			})
			original := x.githubCheckpoint()
			if err := os.Remove(filepath.Join(x.root, selectorFile)); err != nil {
				t.Fatal(err)
			}
			x.dsn = e2eDatabase(t)
			x.write(runtimeSQLFile(x.selector), x.dsn)
			x.write("reconciliation-inspect-sql.json", x.dsn)
			x.write("reconciliation-migration.json", runtimeMigrationSpec{Installation: "carryover", Epoch: 1,
				Inventory: reconmigration.Inventory{Repositories: x.config.Repositories}})
			for _, op := range []string{"reconcile-stage", "reconcile-select"} {
				if err := runtimeCommand(t.Context(), op, x.root, io.Discard); err != nil {
					t.Fatal(op, err)
				}
			}
			err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard)
			if !enrolled {
				selector, found, readErr := readRuntimeSelector(x.root)
				if !errors.Is(err, reconmigration.ErrStage) || readErr != nil || !found || selector.Dirty ||
					!reflect.DeepEqual(original, x.githubCheckpoint()) {
					t.Fatalf("invalid pending member passed activation or changed source: %v %v", err, readErr)
				}
				return
			}
			if err != nil {
				t.Fatal("activate valid checkpoint", err)
			}
			x.selector, _, err = readRuntimeSelector(x.root)
			if err != nil || !x.selector.Dirty || x.selector.Mode != "active" {
				t.Fatalf("activation did not fence the store selector: %v", err)
			}
			x.store, err = openRuntimeStore(t.Context(), x.root, runtimeSQLFile(x.selector), x.selector.Metadata)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = x.store.Close() })
			relayRecipient := func() (reconstore.Row, int) {
				t.Helper()
				var found reconstore.Row
				var count int
				for _, row := range x.state().Records {
					if v, ok := row.Value.(reconstore.Recipient); ok && v.Delivery.Relay.Generation == 1 {
						count++
						if v.Member == (assignment.MemberKey{Installation: x.selector.Metadata.Installation, Member: member}) {
							found = row
						}
					}
				}
				return found, count
			}
			for _, phase := range []string{"before-fanout", "after-fanout"} {
				proc := x.start(phase)
				e2eUntil(t, phase, x.writeProcessGate(phase))
				proc.kill()
				row, count := relayRecipient()
				if phase == "before-fanout" && count != 0 || phase == "after-fanout" && count != 1 {
					t.Fatalf("%s left %d typed recipients", phase, count)
				}
				if phase == "after-fanout" {
					v, ok := row.Value.(reconstore.Recipient)
					if !ok || v.State != assignment.EventPending || v.Proof != (assignment.Digest{}) {
						t.Fatal("checkpoint recovery fabricated provider evidence or a disposition")
					}
				}
				if reads, acks := relay.counts(); reads != 0 || acks != 0 || !reflect.DeepEqual(original, x.githubCheckpoint()) {
					t.Fatal("interrupted import consumed relay input or pruned the checkpoint")
				}
			}
			proc := x.start("stock")
			e2eUntil(t, "scheduled startup settles imported wake without replay", func() bool {
				row, count := relayRecipient()
				v, ok := row.Value.(reconstore.Recipient)
				return count == 1 && ok && v.State == assignment.EventRejected && len(x.githubCheckpoint().Pending) == 0
			})
			proc.kill()
			before, _ := relayRecipient()
			reads, _ := relay.counts()
			proc = x.start("stock")
			e2eUntil(t, "restart opens the empty relay", func() bool {
				n, _ := relay.counts()
				return n > reads
			})
			proc.kill()
			after, count := relayRecipient()
			_, acks := relay.counts()
			if count != 1 || !reflect.DeepEqual(before, after) || acks != 0 || len(f.launchLog()) != 0 {
				t.Fatal("recovery duplicated fan-out, relay ACK, provider disposition or model start")
			}
			// A later matching replay remains safe after recovery and cannot
			// widen the delivery to the other member on the current route.
			replay := relay.offer(item)
			proc = x.start("stock")
			relay.incoming(t, replay)
			redelivered, count := relayRecipient()
			if count != 1 || !reflect.DeepEqual(before, redelivered) || len(x.githubCheckpoint().Pending) != 0 {
				t.Fatal("duplicate relay input widened the restored fan-out")
			}
			relay.offer()
			relay.allowed <- struct{}{}
			e2eUntil(t, "duplicate ACK read back", func() bool {
				_, acknowledgments := relay.counts()
				return acknowledgments == 1
			})
			proc.kill()
		})
	}
}

func TestReconcileE2ESocketStartup(t *testing.T) {
	f := newE2EForge()
	f.hideSlack = true
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	x := newReconcileE2E(t, "delivery-only", server.URL)
	x.script(x.policy.Handle+"/connect-inbox", fmt.Sprintf(`#!/bin/sh
printf '%%s\n' '{"Revision":%q,"Connected":true,"Refs":[{"Channel":"C1","Ts":"102.1","Thread":"102.1","User":"U1"}]}'
`, strings.Repeat("a", 64)))
	first := x.start("stock")
	e2eUntil(t, "durable Socket reference with empty channel history", func() bool {
		for _, record := range x.state().Records {
			if recipient, ok := record.Value.(reconstore.Recipient); ok && recipient.Delivery.Source.Slack.MessageTS == "102.1" {
				return true
			}
		}
		return false
	})
	first.kill()
	compareE2EStarts(t, f.launchLog())
	x.selector.Mode = "active"
	x.write(selectorFile, x.selector)
	second := x.start("stock")
	e2eUntil(t, "restarted owner classifies and releases the retained socket input", func() bool {
		return x.row(x.state(), x.policy.Repo, 31).Turn == assignment.TurnFinished
	})
	compareE2EStarts(t, f.launchLog(), head)
	second.kill()
	t.Log("Socket checkpoint replay classified after restart with empty Slack history")
}
