package reconmigration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const oldHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const sourceDigest = "dddddddddddddddddddddddd"
const memberName = "fixture-reviewer"

type fixture struct {
	root    *os.Root
	dir     string
	files   map[Source]any
	proof   VerifiedReview
	repo    assignment.RepoKey
	journal legacyJournal
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	repo := assignment.RepoKey{Host: "github.com", ID: 11}
	policy := legacyPolicy{
		Handle: memberName, Repo: "example/fixture", Workspace: "fixture-workspace", Channel: "fixture-channel",
		Author: "example-author", Sender: "fixture-author-id", Reviewer: "example-reviewer", Bot: "fixture-reviewer-id",
		Chief: "fixture-chief-id", SandboxID: "fixture-sandbox", Runtime: "codex", Role: "engineer",
		Since: time.Unix(1, 0).UTC(), GuestAPI: true,
	}
	key := reviewKey(assignment.MemberKey{Installation: "fixture-install", Member: memberName}, repo, 31)
	slack := assignment.SlackKey{Workspace: policy.Workspace, Channel: policy.Channel, RootTS: "3.1", MessageTS: "3.10"}
	session := legacySession{Assignment: "fixture-old-assignment", State: "complete", Session: "00000000-0000-0000-0000-000000000001", Event: slack.MessageTS,
		Boot: "fixture-boot", Turns: 1, Started: time.Unix(4, 110000000).UTC(), Updated: time.Unix(9, 0).UTC()}
	journal := legacyJournal{Version: 1, Policy: policy,
		legacyReviews: legacyReviews{Jobs: map[int]*legacyJob{31: {Number: 31, Phase: "waiting", Head: oldHead}},
			Writes: map[string]string{}, Receipts: map[string]legacyReceipt{}},
		ThreadSessions: map[string]legacySession{slack.RootTS: session},
		Mentions: map[string]*legacyMention{
			slack.MessageTS: {legacyJob: legacyJob{Request: slack.MessageTS, Thread: slack.RootTS, Phase: "dispatched"},
				Actor: policy.Sender, Digest: sourceDigest, Subject: 31},
			"3.2": {legacyJob: legacyJob{Request: "3.2", Thread: "3.2", Phase: "complete"}, Actor: policy.Sender, Digest: sourceDigest},
		},
	}
	f := &fixture{root: root, dir: dir, files: map[Source]any{}, journal: journal, repo: repo,
		proof: VerifiedReview{Key: key, Repository: policy.Repo, Source: slack, Actor: policy.Sender,
			LegacyDigest: sourceDigest, Author: policy.Author, Reviewer: policy.Reviewer, ReviewedHead: oldHead,
			ReviewID: 45, ReviewedAt: time.Unix(5, 0).UTC(), SourceRevision: assignment.Digest{1},
			SourceProof: assignment.Digest{2}, MembershipProof: assignment.Digest{3},
			ReviewProof: assignment.Digest{4}, Grant: assignment.GrantRevision{5}}}
	f.memberFile("policy.json", policy)
	f.memberFile("mentions.json", legacyMentionPolicy{Since: "2.1"})
	f.memberFile("review-sessions.json", legacyNativePolicy{Member: policy.Handle, Repo: policy.Repo, Since: "2.2",
		EventsSince: "2.2", RecoverReview: slack.MessageTS})
	f.memberFile("sessions/"+session.Assignment+".json", session)
	return f
}

func (f *fixture) memberFile(name string, value any) {
	f.files[Source{Path: memberName + "/" + name, Member: memberName}] = value
}

func (f *fixture) snapshot(t *testing.T) []byte {
	t.Helper()
	f.memberFile("journal.json", f.journal)
	var sources []Source
	for source, value := range f.files {
		file := filepath.Join(f.dir, source.Path)
		data, err := json.Marshal(value)
		if raw, ok := value.(rawFixture); ok {
			data = []byte(raw)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	snapshot, err := Capture(f.root, "fixture-install", 12, sources)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type rawFixture string

func (f *fixture) pins(reviews ...VerifiedReview) Inventory {
	return Inventory{Repositories: map[string]assignment.RepoKey{f.proof.Repository: f.repo}, Reviews: reviews}
}

func mustProject(t *testing.T, data []byte, pins Inventory) conversion {
	t.Helper()
	c, _, err := project(data, pins)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hasReason(report Report, reason string) bool {
	return slices.ContainsFunc(report.Diagnostics, func(d Diagnostic) bool { return d.Reason == reason })
}

func TestCase13LegacyCompletedReviewAndGitHubOnlyFollowUp(t *testing.T) {
	f := newFixture(t)
	snapshot := f.snapshot(t)
	baseline := mustProject(t, snapshot, f.pins())
	if len(baseline.state.ActiveSubscriptions()) != 0 || !hasReason(baseline.report, "missing-verified-association") ||
		baseline.report.Counts.Quarantines != 1 || baseline.report.Counts.Attempts != 0 {
		t.Fatalf("missing association was accepted or not diagnosed: %+v", baseline.report)
	}
	c := mustProject(t, snapshot, f.pins(f.proof))
	key := f.proof.Key
	row := c.state.Assignments[key]
	if row.Turn != assignment.TurnFinished || row.Revision.Head != oldHead || row.Generation != 1 ||
		len(c.state.ActiveSubscriptions()) != 1 || len(c.state.Outbox()) != 0 || len(c.state.Assignments) != 1 ||
		row.Events[row.Authority].State != assignment.EventDelivered || row.Authority.Recipient.Source.Slack != f.proof.Source ||
		hasReason(c.report, "missing-verified-association") {
		t.Fatal("completed coverage or initial exact source was lost, or ordinary Slack was bound")
	}

	// Simulate the typed R9 transition from a newly verified GitHub head.
	// Use a stable semantic ref/sequence for duplicate notifications of it.
	newRevision := assignment.Revision{Head: strings.Repeat("b", 40)}
	c.sequence++
	apply(t, &c.state.State, assignment.RevisionUpdate{Assignment: key, Generation: row.Generation,
		Sequence: c.sequence, Grant: row.Grant, Revision: newRevision, Proof: assignment.Digest{6}})
	event := assignment.EventRef{Recipient: assignment.RecipientKey{Member: key.Member,
		Source: assignment.SourceKey{Forge: assignment.ForgeKey{Repo: key.Target.Repo, Kind: assignment.ForgePR, ID: key.Target.Number}}},
		Revision: assignment.Digest{7}}
	c.sequence++
	request := assignment.Request{Authority: assignment.Authority{State: assignment.Allow, Assignment: key, Event: event,
		Revision: newRevision, Grant: row.Grant, Proof: assignment.Digest{8}, Freshness: f.proof.Source},
		Sequence: c.sequence, RevisionOrder: c.sequence - 1}
	apply(t, &c.state.State, request)
	apply(t, &c.state.State, request)
	row = c.state.Assignments[key]
	reservation := assignment.Reservation{Assignment: key, Generation: row.Generation, Version: row.Version, Nonce: assignment.Digest{9},
		Revision: row.Revision, Grant: row.Grant, Source: row.Authority, Events: []assignment.EventRef{event}, Attempt: 1,
		Sandbox: "fixture-sandbox", Boot: "fixture-boot", Checkout: "/fixture-checkout", Lease: assignment.Digest{10}}
	apply(t, &c.state.State, assignment.Reserve{Reservation: reservation})
	row = c.state.Assignments[key]
	apply(t, &c.state.State, assignment.Launch{Reservation: reservation, Version: row.Version, Proof: assignment.Digest{11}})
	apply(t, &c.state.State, assignment.AttemptUpdate{Assignment: key, ID: reservation.LaunchID(), Status: assignment.AttemptFinished,
		Native: "fixture-new-native", Result: assignment.TurnFinished, MayProgress: true, Proof: assignment.Digest{12}})
	apply(t, &c.state.State, request)
	row = c.state.Assignments[key]
	if len(row.Attempts) != 1 || len(row.Events) != 2 || row.Events[event].State != assignment.EventDelivered ||
		row.Events[row.Authority].State != assignment.EventDelivered || len(c.state.ActiveSubscriptions()) != 1 {
		t.Fatal("GitHub-only follow-up repeated or lost durable coverage")
	}
}

func apply(t *testing.T, state *assignment.State, input assignment.Input) {
	t.Helper()
	delta, err := assignment.Reduce(*state, input)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range delta.Assignments {
		state.Assignments[key] = value
	}
	for key, value := range delta.Fences {
		state.Fences[key] = value
	}
}

func TestLegacyReviewProofAndRetirementControls(t *testing.T) {
	for name, control := range map[string]struct {
		change func(*fixture) []VerifiedReview
		reason string
	}{
		"missing-source-proof": {func(f *fixture) []VerifiedReview {
			f.proof.SourceProof = assignment.Digest{}
			return []VerifiedReview{f.proof}
		}, "legacy-proof-incomplete"},
		"cross-repo": {func(f *fixture) []VerifiedReview {
			f.proof.Key.Target.Repo.ID++
			return []VerifiedReview{f.proof}
		}, "repository-or-target-unverified"},
		"foreign-reviewer": {func(f *fixture) []VerifiedReview {
			f.proof.Reviewer = "other-reviewer"
			return []VerifiedReview{f.proof}
		}, "source-or-recipient-unverified"},
		"ambiguous": {func(f *fixture) []VerifiedReview {
			conflict := f.proof
			conflict.Key.Target.Number++
			return []VerifiedReview{f.proof, conflict}
		}, "ambiguous-association"},
		"operator-pin-missing": {func(f *fixture) []VerifiedReview {
			f.memberFile("review-sessions.json", legacyNativePolicy{Member: memberName, Repo: f.proof.Repository, Since: "2.2", EventsSince: "2.2"})
			return []VerifiedReview{f.proof}
		}, "legacy-recovery-pin-missing"},
		"retired-bounded-job": {func(f *fixture) []VerifiedReview {
			f.journal.Jobs[31].RetiredAt = time.Unix(10, 0).UTC()
			f.journal.Jobs[31].Phase = "retired"
			return []VerifiedReview{f.proof}
		}, "association-retired"},
		"detached-revocation": {func(f *fixture) []VerifiedReview {
			status := f.journal.ThreadSessions[f.proof.Source.RootTS]
			status.RevokedAt = time.Unix(10, 0).UTC()
			f.memberFile("sessions/"+status.Assignment+".json", status)
			return []VerifiedReview{f.proof}
		}, "association-retired"},
		"unresolved-worker": {func(f *fixture) []VerifiedReview {
			status := f.journal.ThreadSessions[f.proof.Source.RootTS]
			status.State = "running"
			f.memberFile("sessions/"+status.Assignment+".json", status)
			return []VerifiedReview{f.proof}
		}, "previous-work-unresolved"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			proofs := control.change(f)
			c := mustProject(t, f.snapshot(t), f.pins(proofs...))
			if len(c.state.ActiveSubscriptions()) != 0 || len(c.state.Outbox()) != 0 || !hasReason(c.report, control.reason) {
				t.Fatalf("unsafe proof or retirement admitted: %+v", c.report)
			}
			if name == "retired-bounded-job" {
				fence := c.state.Fences[f.proof.Key.Fence()]
				if fence.Epoch != 1 || len(fence.Barriers) != 1 {
					t.Fatal("independent fence was lost")
				}
				for _, barrier := range fence.Barriers {
					if barrier.Cutoff != (assignment.Cutoff{}) {
						t.Fatal("invented Slack cutoff")
					}
				}
			}
		})
	}
}

func TestDeterministicSnapshotReconciliationAndRedaction(t *testing.T) {
	f := newFixture(t)
	f.journal.Writes["fixture-hidden-post"] = "posting"
	f.journal.Receipts["fixture-workspace/fixture-channel/3.10"] = legacyReceipt{
		ID: "fixture-workspace/fixture-channel/3.10", Thread: "3.1", Actor: "fixture-author-id", PR: 31, Head: oldHead,
	}
	f.journal.Issues = map[int]*legacyIssue{2: {ID: "fixture-private-issue", Issue: 2, Phase: "waiting-for-human", Authorization: 13}}
	f.journal.Jobs[31].RetiredAt = time.Unix(10, 0)
	f.journal.Jobs[32] = &legacyJob{Number: 32, Phase: "retired", Head: oldHead}
	f.journal.Jobs[33] = &legacyJob{Number: 33, Phase: "retired", Head: oldHead}
	f.journal.ReplyCursors = map[string]legacyCursor{"3.1": {Latest: "3.2", Through: "3.10"}}
	f.files[Source{Path: "channel-fixture.json"}] = legacyChannel{Version: 1,
		Pending: map[string]map[string]struct{ Thread, Actor, Via, Digest string }{"fixture-reviewer-id": {}},
	}
	f.files[Source{Path: "github-inbox.json"}] = rawFixture(`{"Version":1,"High":{"fixture-observer":23},"Pending":{"fixture-event":{}}}`)
	first := f.snapshot(t)
	p, err := Prepare(first, f.pins(f.proof))
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		second := f.snapshot(t)
		q, err := Prepare(second, f.pins(f.proof, f.proof))
		if err != nil || !bytes.Equal(first, second) || !bytes.Equal(p.archive, q.archive) ||
			!reflect.DeepEqual(p.Report(), q.Report()) {
			t.Fatalf("unstable rerun: %v", err)
		}
	}
	report := p.Report()
	if report.Counts.Fences != 3 || report.Counts.Receipts != 1 || report.Counts.UncertainWrites != 1 ||
		report.Counts.Attempts != 0 || report.Counts.Bindings != 0 || report.Counts.RelayHints != 1 ||
		report.Counts.ScanHints != 4 || !hasReason(report, "publication-reconciliation-required") {
		t.Fatalf("legacy counts or separate coverage were lost: %+v", report)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{memberName, "fixture-hidden-post", "fixture-private-issue", "fixture-observer", "example/fixture", oldHead} {
		if bytes.Contains(raw, []byte(private)) {
			t.Fatalf("exposed %q in report", private)
		}
	}
	c := mustProject(t, first, f.pins())
	member := reconstore.Member{Member: f.proof.Key.Member}
	if !c.state.Records[member.Key()].Value.(reconstore.Member).Paused || len(c.state.Outbox()) != 0 {
		t.Fatal("unresolved legacy writes allowed effects")
	}
	for key := range c.state.Records {
		if key.Kind == reconstore.ScanCursorRecord || key.Kind == reconstore.ApplicationCursorRecord {
			t.Fatal("legacy unverifiable coverage advanced a cursor")
		}
	}
}

func TestCorruptOrUnownedSourcesCannotGrantAuthority(t *testing.T) {
	f := newFixture(t)
	good := f.snapshot(t)
	bad := bytes.Clone(good)
	bad[len(bad)/2] ^= 1
	if _, err := Prepare(bad, f.pins(f.proof)); !errors.Is(err, ErrSnapshot) {
		t.Fatalf("corrupt snapshot: %v", err)
	}
	file := filepath.Join(f.dir, memberName, "mentions.json")
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Capture(f.root, "test", 1, []Source{{Path: memberName + "/mentions.json", Member: memberName}}); !errors.Is(err, ErrSnapshot) {
		t.Fatal("accepted permissive input")
	}
	if err := os.Symlink("policy.json", filepath.Join(f.dir, memberName, "session.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Capture(f.root, "test", 1, []Source{{Path: memberName + "/session.json", Member: memberName}}); !errors.Is(err, ErrSnapshot) {
		t.Fatal("accepted a symbolic-link input")
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}

	f.memberFile("review-sessions.json", rawFixture(`{"Repo":null,]`))
	p, err := Prepare(f.snapshot(t), f.pins(f.proof))
	if err != nil || p.Report().Counts.Bindings != 0 || !hasReason(p.Report(), "invalid-or-duplicate-source") {
		t.Fatalf("damaged enrollment was not quarantined: %v %+v", err, p.Report())
	}
}

type stageFixture struct {
	image     []byte
	state     reconstore.State
	receipt   reconstore.CommitReceipt
	interrupt bool
	loseReply bool
}

func (s *stageFixture) Import(_ context.Context, data []byte) error {
	if s.interrupt {
		s.interrupt = false
		return context.Canceled
	}
	if len(s.image) != 0 && !bytes.Equal(s.image, data) {
		return reconstore.ErrConflict
	}
	s.image = bytes.Clone(data)
	if s.loseReply {
		s.loseReply = false
		return reconstore.ErrUnknownCommit
	}
	return nil
}

func (s *stageFixture) Export(context.Context) ([]byte, error) { return bytes.Clone(s.image), nil }
func (s *stageFixture) Snapshot(context.Context, reconstore.Scope) (reconstore.State, reconstore.VersionSet, error) {
	return s.state, reconstore.VersionSet{Epoch: s.state.Metadata.Epoch}, nil
}

func (s *stageFixture) Receipt(_ context.Context, id reconstore.ChangeID) (reconstore.CommitReceipt, bool, error) {
	return s.receipt, s.receipt.ID == id, nil
}

func TestInterruptedImportAndPostWriteReadOnlyRollback(t *testing.T) {
	f := newFixture(t)
	source := f.snapshot(t)
	prepared, err := Prepare(source, f.pins(f.proof))
	if err != nil {
		t.Fatal(err)
	}
	c := mustProject(t, source, f.pins(f.proof))
	stage := &stageFixture{state: c.state, interrupt: true, loseReply: true}
	ctx := t.Context()
	if err := prepared.Stage(ctx, stage); !errors.Is(err, context.Canceled) || len(stage.image) != 0 {
		t.Fatalf("interrupted import returned %v with %d bytes", err, len(stage.image))
	}
	if err := prepared.Stage(ctx, stage); err != nil {
		t.Fatalf("lost committed reply was not resolved: %v", err)
	}
	if err := prepared.Stage(ctx, stage); err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	reader, err := OpenInspection(ctx, prepared.Metadata(), stage)
	if err != nil {
		t.Fatal(err)
	}
	if mode, err := prepared.Rollback(ctx, reader, false, source); err != nil || mode != LegacyRestore {
		t.Fatalf("pre-write restore: %s %v", mode, err)
	}
	files, err := prepared.LegacyFiles(source)
	if err != nil || len(files) != prepared.Report().Counts.Files {
		t.Fatalf("source files unavailable on clean restore: %d %v", len(files), err)
	}
	for _, file := range files {
		original, err := f.root.ReadFile(file.Path)
		if err != nil || file.Mode != 0600 || !bytes.Equal(file.Data, original) {
			t.Fatalf("source bytes or permissions changed: %v", err)
		}
	}
	if mode, err := prepared.Rollback(ctx, reader, true, source); err != nil || mode != DeliveryOnly {
		t.Fatalf("persisted write-enable failed to fence rollback: %s %v", mode, err)
	}

	// Model the selected authority after it has consumed a synthetic new relay
	// receipt, recording a new read counter and a typed post-cutover audit.
	stage.receipt = reconstore.CommitReceipt{ID: reconstore.ChangeID{13}, Digest: assignment.Digest{14},
		Epoch: stage.state.Metadata.Epoch, Sequence: c.sequence + 1}
	audit := reconstore.Audit{Member: f.proof.Key.Member, ID: assignment.Digest{15}, Action: "fixture-receipt", Evidence: assignment.Digest{16}}
	stage.state.Records[audit.Key()] = reconstore.Row{Version: 1, Value: audit}
	stage.image, err = reconstore.EncodeImport(stage.state, stage.receipt.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	observed, found, err := reader.Receipt(ctx, stage.receipt.ID)
	if err != nil || !found || observed != stage.receipt {
		t.Fatalf("lost committed receipt: %+v %v", observed, err)
	}
	export, err := reader.Export(ctx)
	if err != nil || !bytes.Equal(export, stage.image) {
		t.Fatalf("lost exact post-write export: %v", err)
	}
	if state, _, err := reader.Snapshot(ctx, reconstore.Scope{All: true}); err != nil ||
		!reflect.DeepEqual(state.Records[audit.Key()].Value, audit) ||
		len(state.ActiveSubscriptions()) != 1 {
		t.Fatalf("post-write inspection: %v", err)
	}
	if mode, err := prepared.Rollback(ctx, reader, false, source); !errors.Is(err, ErrStage) || mode != DeliveryOnly {
		t.Fatalf("stale legacy restore after advanced store: %s %v", mode, err)
	}
	if err := prepared.Stage(ctx, stage); !errors.Is(err, reconstore.ErrConflict) || !bytes.Equal(export, stage.image) {
		t.Fatalf("post-write staging attempt changed the selected store: %v", err)
	}
	meta := prepared.Metadata()
	meta.Epoch++
	if _, err := OpenInspection(ctx, meta, stage); !errors.Is(err, reconstore.ErrSchema) {
		t.Fatalf("opened wrong store epoch: %v", err)
	}
}

func TestRecoverRetainedDirectedLineage(t *testing.T) {
	f := newFixture(t)
	state := f.journal.ThreadSessions[f.proof.Source.RootTS]
	state.Event = oldHead
	f.memberFile("sessions/"+state.Assignment+".json", state)
	delete(f.journal.ThreadSessions, f.proof.Source.RootTS)
	id := f.proof.Source.Workspace + "/" + f.proof.Source.Channel + "/" + f.proof.Source.MessageTS
	f.journal.Receipts[id] = legacyReceipt{ID: id, PR: 31, Thread: f.proof.Source.RootTS, Actor: f.proof.Actor, Head: oldHead}
	f.journal.ReviewSessions = map[int]legacyReview{31: {Request: id, Head: oldHead, Status: legacySession{Assignment: state.Assignment}}}
	f.memberFile("review-sessions.json", legacyNativePolicy{Member: memberName, Repo: f.proof.Repository, Since: "2.2"})
	c := mustProject(t, f.snapshot(t), f.pins(f.proof))
	if len(c.state.ActiveSubscriptions()) != 1 {
		t.Fatalf("did not preserve independently verified directed coverage: %+v", c.report)
	}
	review := f.journal.ReviewSessions[31]
	review.Request = id + "9"
	f.journal.ReviewSessions[31] = review
	c = mustProject(t, f.snapshot(t), f.pins(f.proof))
	if len(c.state.ActiveSubscriptions()) != 0 || !hasReason(c.report, "saved-review-lineage-mismatch") {
		t.Fatalf("invented a durable transfer: %+v", c.report)
	}
}

func TestSecondarySameNumberKeepsIndependentFenceAndGrant(t *testing.T) {
	f := newFixture(t)
	f.journal.Jobs[31].Phase = "retired"
	p := f.proof
	p.Repository = "example/secondary"
	p.Key.Target.Repo.ID++
	p.Actor = "fixture-secondary-id"
	p.Author = "example-secondary-author"
	f.journal.Mentions[p.Source.MessageTS].Actor = p.Actor
	state := f.journal.ThreadSessions[p.Source.RootTS]
	state.State, state.Event = "waiting", oldHead
	f.memberFile("sessions/"+state.Assignment+".json", state)
	delete(f.journal.ThreadSessions, p.Source.RootTS)
	id := p.Source.Workspace + "/" + p.Source.Channel + "/" + p.Source.MessageTS
	f.journal.Repositories = map[string]*legacyReviews{p.Repository: {
		Grant:          "fixture-approved-secondary-grant",
		Receipts:       map[string]legacyReceipt{id: {ID: id, PR: 31, Thread: p.Source.RootTS, Actor: p.Actor}},
		ReviewSessions: map[int]legacyReview{31: {Request: id, Head: oldHead, Status: legacySession{Assignment: state.Assignment}}},
	}}
	f.memberFile("review-sessions.json", legacyNativePolicy{Member: memberName, Repo: f.proof.Repository, Since: "2.2",
		Repositories: map[string]string{p.Repository: "2.3"}})
	f.memberFile("review-repositories.json", map[string][]legacyPeer{p.Repository: {{Login: p.Author, Bot: p.Actor}}})
	pins := f.pins(p)
	pins.Repositories[p.Repository] = p.Key.Target.Repo
	c := mustProject(t, f.snapshot(t), pins)
	if len(c.state.ActiveSubscriptions()) != 0 || !hasReason(c.report, "source-or-recipient-unverified") {
		t.Fatalf("secondary grant conferred primary Slack eligibility: %+v", c.report)
	}
	f.memberFile("mentions.json", legacyMentionPolicy{Since: "2.1", Senders: []string{p.Actor}})
	c = mustProject(t, f.snapshot(t), pins)
	if len(c.state.ActiveSubscriptions()) != 1 || c.state.Assignments[p.Key].Turn != assignment.TurnWaiting ||
		c.state.Fences[f.proof.Key.Fence()].Epoch != 1 || c.state.Fences[p.Key.Fence()].Epoch != 0 {
		t.Fatalf("cross-repository binding or waiting state was lost: %+v", c.report)
	}
}
