package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/mdelapenya/olympus/internal/wake"
)

func migrationFixFixture(t *testing.T) (*reconcileE2E, *e2eForge, *selectedRuntime, func(string), func(string)) {
	t.Helper()
	f := newE2EForge()
	for ts := range f.text {
		if ts != "102.1" && ts != "103.1" {
			delete(f.text, ts)
		}
	}
	clock, pullBase := "", base
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/provider" {
			f.serve(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		f.serve(recorder, r)
		var output providerResponse
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &output) != nil {
			http.Error(w, "unexpected synthetic bridge request", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if bytes.Contains(output.Body, []byte(`"user_id":"U2"`)) {
			output.SlackDate = clock
		}
		if len(output.Body) > 0 && output.Body[0] == '{' {
			var row remotePR
			if json.Unmarshal(output.Body, &row) == nil && row.Number == 31 && row.Base.SHA == base {
				row.Base.SHA = pullBase
				output.Body, _ = json.Marshal(row)
			}
		}
		_ = json.NewEncoder(w).Encode(output)
	}))
	t.Cleanup(server.Close)
	x := newReconcileE2E(t, "active", server.URL)
	t.Setenv("HOME", x.root)
	t.Setenv("PATH", x.root)
	setClock := func(value string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		clock = value
	}
	setBase := func(value string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		pullBase = value
	}
	return x, f, migrationFixRuntime(t, x), setClock, setBase

}

func migrationFixRuntime(t *testing.T, x *reconcileE2E) *selectedRuntime {
	t.Helper()
	groups, err := loadGroups(x.root)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := newSelectedRuntime(x.root, x.selector, x.config, groups, x.store)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func migrationFixStage(t *testing.T, x *reconcileE2E, journal *Journal, review ...reconmigration.VerifiedReview) {
	t.Helper()
	if err := os.Remove(filepath.Join(x.root, selectorFile)); err != nil {
		t.Fatal(err)
	}
	x.dsn = e2eDatabase(t)
	x.write("reconciliation-sql.json", x.dsn)
	x.write("reconciliation-inspect-sql.json", x.dsn)
	x.write("reconciliation-config.json", x.config)
	x.write(filepath.Join(x.policy.Handle, "journal.json"), journal)
	x.write("reconciliation-migration.json", runtimeMigrationSpec{Installation: "v14", Epoch: 1,
		Inventory: reconmigration.Inventory{Repositories: x.config.Repositories, Reviews: review}})
	for _, op := range []string{"reconcile-stage", "reconcile-select"} {
		if err := runtimeCommand(t.Context(), op, x.root, io.Discard); err != nil {
			t.Fatal(op, err)
		}
	}
	migrationFixReopen(t, x)
}

func migrationFixReopen(t *testing.T, x *reconcileE2E) {
	t.Helper()
	var err error
	var found bool
	x.selector, found, err = readRuntimeSelector(x.root)
	if err != nil || !found {
		t.Fatal("selected authority unavailable", found, err)
	}
	store, err := openRuntimeStore(t.Context(), x.root, runtimeSQLFile(x.selector), x.selector.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	x.store = store
}

func migrationFixJournal(p Policy) *Journal {
	return &Journal{Version: 1, Policy: p, Jobs: map[int]*Job{}, Receipts: map[string]Receipt{}, Writes: map[string]string{}}
}

func TestMigrationFixCompletedSameHead(t *testing.T) {
	x, f, rt, _, pullBase := migrationFixFixture(t)
	p := x.policy
	s, _, err := rt.currentRepository(p.Handle, p.Repo)
	if err != nil {
		t.Fatal(err)
	}
	before := x.row(x.state(), p.Repo, 31)
	k := assignment.AssignmentKey{Member: rt.owner.member(p.Handle), Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: x.config.Repositories[p.Repo]}}
	root := assignment.SlackKey{Workspace: p.Workspace, Channel: p.Channel, RootTS: "102.1", MessageTS: "102.1"}
	legacySource := slackReviewEvent(k.Member, slackSource(p, message{User: p.Sender, Ts: root.MessageTS, Text: f.text["102.1"]}))
	pull := Pull{Number: 31, Base: base, Head: head, Author: p.Author, Open: true, Assigned: true}
	proof, err := rt.reviewProof(t.Context(), s, legacySource, pull)
	if err != nil {
		t.Fatal(err)
	}
	auth, decision := proof.validateReview(k, pull, assignment.GrantRevision{})
	if decision.Outcome != reconpolicy.Allowed || before.Generation != 0 {
		t.Fatal("invalid migration control", decision)
	}
	journal := migrationFixJournal(p)
	receiptID := p.Workspace + "/" + p.Channel + "/102.1"
	journal.Receipts[receiptID] = Receipt{ID: receiptID, Thread: root.RootTS, Actor: p.Sender, Head: head, PR: 31}
	journal.Jobs[31] = &Job{Pull: Pull{Number: 31, Head: head}, Phase: "complete", Generation: 4}
	journal.Mentions = map[string]*Mention{"102.1": {
		Job: Job{Request: "102.1", Thread: root.RootTS, Phase: "complete"}, Actor: p.Sender, Digest: key(p.Sender, f.text["102.1"]), Subject: 31}}
	journal.ReviewSessions = map[int]ReviewSession{31: {Request: receiptID, Head: head, Status: SessionStatus{
		Assignment: "fixture-old-review", State: "complete", Session: nativeID, Event: head, Turns: 1,
		Started: time.Unix(103, 0), Updated: time.Unix(108, 0),
	}}}
	verified := reconmigration.VerifiedReview{
		Key: k, Repository: p.Repo, Source: root, Actor: p.Sender, Author: p.Author, Reviewer: p.Reviewer,
		LegacyDigest: journal.Mentions["102.1"].Digest, ReviewedHead: head, ReviewID: 76, ReviewedAt: time.Unix(105, 0),
		SourceRevision: legacySource.Revision, SourceProof: assignment.Digest{2}, MembershipProof: assignment.Digest{3},
		ReviewProof: assignment.Digest{4}, Grant: assignment.GrantRevision(auth.GrantRevision()),
	}
	migrationFixStage(t, x, journal, verified)
	if err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard); err != nil {
		t.Fatal("activate imported receipt", err)
	}
	migrationFixReopen(t, x)
	original := x.row(x.state(), p.Repo, 31)
	if original.Generation != 4 || original.Revision.Base != "" || original.Events[legacySource].Receipt != verified.ReviewProof {
		t.Fatal("fixture did not import exact partially known coverage")
	}
	step := func(rt *selectedRuntime, starts ...string) {
		t.Helper()
		s, _, err := rt.currentRepository(p.Handle, p.Repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.owner.scanPulls(t.Context(), s); err != nil {
			t.Fatal(err)
		}
		if err := rt.executeMember(t.Context(), rt.members[p.Handle]); err != nil {
			t.Fatal(err)
		}
		compareE2EStarts(t, f.launchLog(), starts...)
	}
	step(migrationFixRuntime(t, x))
	migrationFixReopen(t, x)
	rt = migrationFixRuntime(t, x)
	relay := newE2ERelay()
	items := x.relay(relay, p.Handle)
	hub, err := rt.loadRelayInbox()
	if err != nil || hub == nil {
		t.Fatal("synthetic replay setup", err)
	}
	defer hub.client.CloseIdleConnections()
	hub.reconciliation = rt.owner
	batch := wake.Batch{Version: wake.Version, Epoch: strings.Repeat("a", 64), Items: items[:1]}
	for range 2 {
		if err := hub.acceptContext(t.Context(), batch); err != nil {
			t.Fatal("duplicate relay input", err)
		}
		step(rt)
	}

	hydrated := x.row(x.state(), p.Repo, 31)
	if hydrated.Revision.Base != base || hydrated.Events[legacySource].Receipt != verified.ReviewProof ||
		hydrated.Authority != original.Authority || hydrated.Grant != original.Grant || hydrated.Generation != original.Generation {
		t.Fatal("first base observation lost imported review evidence")
	}
	pullBase(strings.Repeat("c", 40))
	step(rt, head)
	step(rt, head)
	next := strings.Repeat("e", 40)
	f.mu.Lock()
	f.revision[p.Repo] = next
	f.mu.Unlock()
	step(rt, head, next)
	step(rt, head, next)
}

func TestMigrationFixHistoricalFenceRecovery(t *testing.T) {
	x, f, _, clock, _ := migrationFixFixture(t)
	p := x.policy
	journal := migrationFixJournal(p)
	journal.Jobs[31] = &Job{Pull: Pull{Number: 31, Head: head}, Phase: "retired", RetiredAt: time.Unix(101, 0)}
	journal.Receipts["T1/C1/102.1"] = Receipt{ID: "T1/C1/102.1", Actor: p.Sender, Thread: "102.1", PR: 31, Head: head}
	journal.Mentions = map[string]*Mention{"102.1": {
		Job: Job{Request: "102.1", Thread: "102.1", Phase: "retired"}, Actor: p.Sender, Digest: key(p.Sender, f.text["102.1"]),
		Subject: 31, SubjectRepo: p.Repo, SubjectKind: "pull"}}
	x.config.ClockProfiles = map[string]reconpolicy.ClockProfile{
		p.Workspace: {Workspace: p.Workspace, Issuer: "fixture-clock", Reference: "fixture-profile"},
	}
	migrationFixStage(t, x, journal)
	if err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard); err != nil {
		t.Fatal("clean scoped retirement blocked clean cutover", err)
	}
	migrationFixReopen(t, x)
	rt := migrationFixRuntime(t, x)
	member := rt.members[p.Handle]
	_ = rt.slackPass(t.Context(), member)
	if err := rt.executeMember(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	compareMigrationStarts(t, f.launchLog(), e2eSecondary+"@"+head)
	if got := x.row(x.state(), p.Repo, 31).Generation; got != 0 {
		t.Fatal("old request admitted without authenticated cutoff", got)
	}
	clock(time.Unix(102, 0).UTC().Format(http.TimeFormat))
	_ = rt.slackPass(t.Context(), member)
	primary := assignment.AssignmentKey{Member: rt.owner.member(p.Handle), Role: assignment.Reviewer, Phase: assignment.Implementation,
		Target: assignment.Subject{Kind: assignment.PR, Number: 31, Repo: x.config.Repositories[p.Repo]}}
	barriers := x.state().Fences[primary.Fence()].Barriers
	if len(barriers) != 1 {
		t.Fatal("expected one durable historical barrier")
	}
	for _, barrier := range barriers {
		if barrier.Cutoff.Workspace != p.Workspace || barrier.Cutoff.Upper.Sec != 103 || barrier.Cutoff.Proof == (assignment.Digest{}) {
			t.Fatal("clock profile failed to attest the historical boundary")
		}
	}
	old := x.row(x.state(), p.Repo, 31)
	foundRejected := false
	for _, row := range x.state().Records {
		if recipient, ok := row.Value.(reconstore.Recipient); ok && recipient.Member == primary.Member &&
			recipient.Delivery.Source.Slack.MessageTS == "102.1" &&
			recipient.State == assignment.EventRejected && recipient.Reason == "before-retirement-cutoff" {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Fatal("clock-proven stale recipient stayed open")
	}

	if err := rt.executeMember(t.Context(), member); err != nil || old.Generation != 0 {
		t.Fatal("old request produced work after authenticated cutoff", err)
	}
	compareMigrationStarts(t, f.launchLog(), e2eSecondary+"@"+head)
	f.mu.Lock()
	f.text["105.1"] = f.text["102.1"]
	f.mu.Unlock()
	f.mu.Lock()
	f.stalled[p.Repo] = true
	f.mu.Unlock()
	_ = rt.slackPass(t.Context(), member)
	if err := rt.executeMember(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	compareMigrationStarts(t, f.launchLog(), e2eSecondary+"@"+head)
	f.mu.Lock()
	f.stalled[p.Repo] = false
	f.mu.Unlock()
	migrationFixReopen(t, x)
	rt = migrationFixRuntime(t, x)
	member = rt.members[p.Handle]
	if err := rt.slackPass(t.Context(), member); err != nil {
		t.Fatal("fresh assigned review after cutoff", err)
	}
	if err := rt.executeMember(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	compareMigrationStarts(t, f.launchLog(), e2eSecondary+"@"+head, p.Repo+"@"+head)
	row := x.row(x.state(), p.Repo, 31)
	if row.Generation != 1 || row.Authority.Recipient.Source.Slack.MessageTS != "105.1" || len(row.Attempts) != 1 ||
		len(x.state().Fences[row.Key.Fence()].Barriers) != 1 {
		t.Fatal("recovery lost freshness, retirement, or exact delivery proof")
	}
}

func TestMigrationFixUncertainPublicationBlocksCleanActivation(t *testing.T) {
	x, _, _, _, _ := migrationFixFixture(t)
	journal := migrationFixJournal(x.policy)
	journal.Jobs[31] = &Job{Pull: Pull{Number: 31, Head: head}, Phase: "retired", RetiredAt: time.Unix(101, 0)}
	journal.Writes["publication"] = "pending"
	migrationFixStage(t, x, journal)
	err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard)
	if !errors.Is(err, reconmigration.ErrStage) {
		t.Fatal("uncertain publication passed clean cutover", err)
	}
}

func TestMigrationFixDirtyStoreReactivation(t *testing.T) {
	x, f, rt, _, _ := migrationFixFixture(t)
	f.mu.Lock()
	secondary := f.text["103.1"]
	delete(f.text, "103.1")
	f.mu.Unlock()
	member := rt.members[x.policy.Handle]
	if err := rt.slackPass(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	if err := rt.executeMember(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.removed[x.policy.Repo] = true
	f.mu.Unlock()
	s, _, err := rt.currentRepository(x.policy.Handle, x.policy.Repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.owner.scanPulls(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	retired := x.row(x.state(), x.policy.Repo, 31)
	if !retired.Retired || len(retired.Attempts) != 1 || len(x.state().Fences[retired.Key.Fence()].Barriers) != 1 {
		t.Fatal("fixture lacks dirty retirement and delivery")
	}
	run := func(op string) {
		t.Helper()
		if err := runtimeCommand(t.Context(), op, x.root, io.Discard); err != nil {
			t.Fatal(op, err)
		}
	}
	f.mu.Lock()
	f.text["103.1"] = secondary
	f.mu.Unlock()
	if err := rt.slackPass(t.Context(), member); err != nil {
		t.Fatal(err)
	}
	run("reconcile-delivery-only")
	migrationFixReopen(t, x)
	rt = migrationFixRuntime(t, x)
	if err := rt.executeMember(t.Context(), rt.members[x.policy.Handle]); !errors.Is(err, errSelected) {
		t.Fatal("delivery-only did not hold execution", err)
	}
	compareE2EStarts(t, f.launchLog(), head)
	if err := command(t.Context(), "session-run", member.dir, io.Discard); !errors.Is(err, errSelected) {
		t.Fatal("dirty delivery-only permitted legacy launch", err)
	}
	if err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard); err == nil {

		t.Fatal("reactivation succeeded without verified export")
	}
	run("reconcile-export")
	if _, err := x.store.AllocateRead(t.Context(), reconstore.ScanScope{
		Provider: "slack", Identity: "fixture", Workspace: "T1", Channel: "C1", Endpoint: "fixture-after-export",
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtimeCommand(t.Context(), "reconcile-activate", x.root, io.Discard); err == nil {
		t.Fatal("stale export reactivated a changed store")
	}
	run("reconcile-export")
	before, err := x.store.Export(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var rollback bytes.Buffer
	if err := runtimeCommand(t.Context(), "reconcile-restore-legacy", x.root, &rollback); err != nil ||
		rollback.String() != "\"delivery-only\"\n" {
		t.Fatal("dirty selector allowed legacy rollback", err, rollback.String())
	}
	run("reconcile-activate")
	migrationFixReopen(t, x)
	if x.selector.Mode != "active" || !x.selector.Dirty {
		t.Fatal("same-store activation cleared dirty or failed to select active")
	}
	after, err := x.store.Export(t.Context())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("reactivation changed preserved authoritative state", err)
	}
	rt = migrationFixRuntime(t, x)
	if err := rt.executeMember(t.Context(), rt.members[x.policy.Handle]); err != nil {
		t.Fatal(err)
	}
	compareMigrationStarts(t, f.launchLog(), x.policy.Repo+"@"+head, e2eSecondary+"@"+head)
}

func compareMigrationStarts(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("fixture launches %v, want %v", got, want)
	}
}
