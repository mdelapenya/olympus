package supervisor

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/observation"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

type reconciliationFixtureWriter struct {
	state    reconstore.State
	receipts map[reconstore.ChangeID]reconstore.CommitReceipt
	sequence uint64
	fault    func(reconstore.Delta) error
	fanouts  int
}

func newReconciliationFixtureWriter() *reconciliationFixtureWriter {
	return &reconciliationFixtureWriter{
		state: reconstore.State{Metadata: reconstore.Metadata{Installation: "fixture", Epoch: 1}, Records: map[reconstore.RecordKey]reconstore.Row{},
			State: assignment.State{Assignments: map[assignment.AssignmentKey]assignment.Assignment{}, Fences: map[assignment.FenceKey]assignment.Fence{}}},
		receipts: map[reconstore.ChangeID]reconstore.CommitReceipt{},
	}
}

func (w *reconciliationFixtureWriter) Snapshot(_ context.Context, _ reconstore.Scope) (reconstore.State, reconstore.VersionSet, error) {
	out := w.state
	out.Records, out.Assignments, out.Fences = maps.Clone(out.Records), maps.Clone(out.Assignments), maps.Clone(out.Fences)
	v := reconstore.VersionSet{Epoch: 1, Records: map[reconstore.RecordKey]assignment.Version{},
		VersionSet: assignment.VersionSet{Assignments: map[assignment.AssignmentKey]assignment.Version{}, Fences: map[assignment.FenceKey]assignment.Version{}}}
	for key, row := range out.Records {
		v.Records[key] = row.Version
	}
	for key, row := range out.Assignments {
		v.Assignments[key] = row.Version
	}
	for key, row := range out.Fences {
		v.Fences[key] = row.Version
	}
	return out, v, nil
}

func (w *reconciliationFixtureWriter) AllocateRead(_ context.Context, scope reconstore.ScanScope) (reconstore.ReadToken, error) {
	w.sequence++
	row := w.state.Records[scope.Key()]
	c, _ := row.Value.(reconstore.ScanCursor)
	c.Scope, c.Allocated = scope, w.sequence
	w.state.Records[scope.Key()] = reconstore.Row{Value: c, Version: row.Version + 1}
	return reconstore.ReadToken{Scope: scope, Epoch: 1, Sequence: w.sequence}, nil
}

func (w *reconciliationFixtureWriter) Apply(_ context.Context, id reconstore.ChangeID, e reconstore.Expect, d reconstore.Delta) (reconstore.CommitReceipt, error) {
	if prior, ok := w.receipts[id]; ok {
		return prior, nil
	}
	if w.fault != nil {
		if err := w.fault(d); err != nil {
			return reconstore.CommitReceipt{}, err
		}
	}
	for scope, row := range d.Fences {
		if current := w.state.Fences[scope].Version; d.Expect.Fences[scope] != current || row.Version != current+1 {
			return reconstore.CommitReceipt{}, reconstore.ErrConflict
		}
	}
	for scope, row := range d.Assignments {
		if current := w.state.Assignments[scope].Version; d.Expect.Assignments[scope] != current || row.Version != current+1 {
			return reconstore.CommitReceipt{}, reconstore.ErrConflict
		}
	}
	for _, row := range d.Records {
		if current := w.state.Records[row.Value.Key()].Version; e.Records[row.Value.Key()] != current || row.Version != current+1 {
			return reconstore.CommitReceipt{}, reconstore.ErrConflict
		}
	}
	for _, token := range d.Reads {
		if w.state.Records[token.Scope.Key()].Value.(reconstore.ScanCursor).Allocated != token.Sequence {
			return reconstore.CommitReceipt{}, reconstore.ErrConflict
		}
	}
	maps.Copy(w.state.Fences, d.Fences)
	maps.Copy(w.state.Assignments, d.Assignments)
	for _, row := range d.Records {
		w.state.Records[row.Value.Key()] = row
	}
	for _, fanout := range d.Fanout {
		w.fanouts++
		w.state.Records[fanout.Delivery.Key()] = reconstore.Row{Value: fanout.Delivery, Version: 1}
		for _, v := range fanout.Recipients {
			if _, exists := w.state.Records[v.Key()]; !exists {
				w.state.Records[v.Key()] = reconstore.Row{Value: v, Version: 1}
			}
		}
	}
	w.sequence++
	receipt := reconstore.CommitReceipt{ID: id, Epoch: 1, Sequence: w.sequence}
	w.receipts[id] = receipt
	return receipt, nil
}

func (w *reconciliationFixtureWriter) Receipt(_ context.Context, id reconstore.ChangeID) (reconstore.CommitReceipt, bool, error) {
	value, ok := w.receipts[id]
	return value, ok, nil
}

func (w *reconciliationFixtureWriter) ObserveAndFanout(ctx context.Context, id reconstore.ChangeID, epoch uint64, batches ...reconstore.Fanout) (reconstore.CommitReceipt, error) {
	return w.Apply(ctx, id, reconstore.Expect{VersionSet: reconstore.VersionSet{Epoch: epoch}}, reconstore.Delta{Fanout: batches})
}

func TestReconciliationRelayFanoutCrashAndExactCompletion(t *testing.T) {
	x := newWakeFixture(t, "review")
	writer := newReconciliationFixtureWriter()
	pin := reconciliationRepo{key: assignment.RepoKey{Host: "github.com", ID: 10}, reader: "fixture-reader"}
	r := &reconciliationOwner{writer: writer, installation: "fixture", epoch: 1,
		repositories: map[string]reconciliationRepo{x.Policy.Repo: pin}}
	h := x.f.github
	h.reconciliation, x.reconciliation = r, r
	h.config.Routes[0].Members = append(h.config.Routes[0].Members, "another")
	h.path += "/unavailable"
	x.batch.Items[0].Generation++
	if err := h.accept(x.batch); !errors.Is(err, inboxUnavailable) || writer.fanouts != 1 {
		t.Fatal("expected fan-out before the local checkpoint failure", err, writer.fanouts)
	}
	h.path = x.f.dir + "/github-inbox.json"
	if err := readPrivate(h.path, &h.state); err != nil {
		t.Fatal(err)
	}
	h.stopped = false
	if err := h.accept(x.batch); err != nil || writer.fanouts != 1 {
		t.Fatal("fan-out replay changed dispositions", err, writer.fanouts)
	}
	work := githubWork{Epoch: x.batch.Epoch, Item: x.batch.Items[0], Repository: x.Policy.Repo, Member: x.Policy.Handle}
	first := r.relayRecipient(work)
	work.Member = "another"
	second := r.relayRecipient(work)
	if writer.state.Records[first.Key()].Value != first || writer.state.Records[second.Key()].Value != second {
		t.Fatal("missing initial recipient dispositions")
	}
	x.rows[0].State = "closed"
	if err := x.run(); err != nil {
		t.Fatal(err)
	}
	if writer.state.Records[first.Key()].Value.(reconstore.Recipient).State != assignment.EventRejected ||
		writer.state.Records[second.Key()].Value != second {
		t.Fatal("exact closure did not settle just the addressed member")
	}
	if err := h.accept(x.batch); err != nil || writer.fanouts != 1 {
		t.Fatal("duplicate revived completed fan-out", err, writer.fanouts)
	}
}

func TestReconciliationStagedHeadApplication(t *testing.T) {
	x := newWakeFixture(t, "review")
	x.f.config = mentionConfig{Since: "2.0"}
	ctx := t.Context()
	writer := newReconciliationFixtureWriter()
	repo := assignment.RepoKey{Host: "github.com", ID: 10}
	pin := reconciliationRepo{key: repo, reader: "fixture-reader"}
	owner := &reconciliationOwner{writer: writer, installation: "fixture", epoch: 1,
		repositories: map[string]reconciliationRepo{x.Policy.Repo: pin}}
	member := owner.member(x.Policy.Handle)
	target := assignment.Subject{Repo: repo, Kind: assignment.PR, Number: 31}
	k := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Implementation, Target: target}
	p, _ := x.svc.convert(x.rows[0])
	proof := typedFixtureReview(t, k, x.Policy, p)
	scope := observation.ScanScope{Provider: observation.GitHub, Member: member, Reader: pin.reader, Repo: repo,
		Subject: target, Endpoint: "detail"}
	token, err := writer.AllocateRead(ctx, reconciliationScope(scope))
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.acceptReview(ctx, k, p, proof, token); err != nil {
		t.Fatal(err)
	}
	accepted := writer.state.Assignments[k]
	if accepted.Generation != 1 || !accepted.Subscription || accepted.Authority.Recipient.Source.Slack == (assignment.SlackKey{}) {
		t.Fatalf("missing accepted association: %+v", accepted)
	}
	owner.reviewProof = func(_ context.Context, _ service, saved assignment.EventRef, p Pull) (reviewProof, error) {
		if saved != accepted.Authority {
			t.Fatal("wrong original source")
		}
		proof.request.Head, proof.request.Base, proof.facts.Pull.Head = p.Head, p.Base, p.Head
		return proof, nil
	}
	x.rows[0].Head.SHA = "cccccccccccccccccccccccccccccccccccccccc"
	writer.fault = func(delta reconstore.Delta) error {
		for _, row := range delta.Assignments {
			if len(row.Events) == 2 {
				return reconstore.ErrUnavailable
			}
		}
		return nil
	}
	if err := owner.reconcileExact(ctx, x.svc, pin, target, nil); !errors.Is(err, reconstore.ErrUnavailable) {
		t.Fatal(err)
	}
	if row := writer.state.Assignments[k]; row.Revision.Head != x.rows[0].Head.SHA || len(row.Events) != 1 || writer.fanouts != 1 {
		t.Fatal("pending application was not durably separated from revision advance", row.Version, writer.fanouts)
	}
	writer.fault = nil
	copy := *owner
	x.reconciliation = &copy
	for range 2 {
		if err := x.lockedReviewCycle(ctx, x.svc, x.f.dir); err != nil {
			t.Fatal(err)
		}
	}
	row := writer.state.Assignments[k]
	if len(row.Events) != 2 || row.Generation != accepted.Generation || row.Authority != accepted.Authority || writer.fanouts != 1 {
		t.Fatal("same head did not converge to one queue event")
	}
	x.rows[0].Body = "Reviewers: @someone"
	if err := copy.reconcileExact(ctx, x.svc, pin, target, nil); err != nil {
		t.Fatal(err)
	}
	x.rows[0].Body = "Reviewers: @reader"
	if err := copy.reconcileExact(ctx, x.svc, pin, target, nil); err != nil {
		t.Fatal(err)
	}
	row = writer.state.Assignments[k]
	if !row.Retired || row.Subscription || row.Generation != accepted.Generation || len(writer.state.Fences[k.Fence()].Barriers) != 1 {
		t.Fatal("retirement did not fence the retained association")
	}
}

func typedFixtureReview(t *testing.T, k assignment.AssignmentKey, p Policy, pull Pull) reviewProof {
	t.Helper()
	floor, _ := reconpolicy.LegacyEnrollmentCutoff("1970-01-01T00:00:10Z")
	member := reconpolicy.MemberKey{Installation: k.Member.Installation, Member: k.Member.Member}
	principal := reconpolicy.SlackPrincipal{Workspace: p.Workspace, Bot: p.Bot}
	repo := reconpolicy.RepoIdentity{Key: reconpolicy.RepoKey{Host: k.Target.Repo.Host, ID: k.Target.Repo.ID}, FullName: p.Repo}
	native := reconpolicy.NativeBinding{Guest: "guest", Sandbox: "sandbox", Runtime: "codex"}
	reader := reconpolicy.ForgePrincipal{Actor: reconpolicy.ForgeIdentity{Login: p.Reviewer, ID: 2}, App: 10, Installation: 11}
	author := reconpolicy.AuthorBinding{Author: reconpolicy.ForgeIdentity{Login: p.Author, ID: 3}, Sender: p.Sender}
	subject := reconpolicy.Subject{Repo: repo.Key, Kind: reconpolicy.PullRequest, Number: k.Target.Number}
	source := reconpolicy.SlackSource{Key: reconpolicy.SlackKey{Workspace: p.Workspace, Channel: p.Channel, RootTS: "12.1", MessageTS: "12.1"},
		Actor: p.Sender, Digest: reconpolicy.Digest{1}}
	policy, memberDecision := reconpolicy.LoadMemberPolicy(reconpolicy.MemberPolicyInput{
		Config: reconpolicy.PrivateReady, Pin: reconpolicy.MemberPin{Key: member, Principal: principal, Channel: p.Channel, Primary: repo.Key},
		Epoch: 1, Enrollment: floor, MentionSince: "10.1", Chief: p.Chief, Peers: []reconpolicy.AuthorBinding{author}, Native: native,
		ForgeActor: reader.Actor, ForgeApp: reader.App})
	grant, grantDecision := reconpolicy.LoadRepoGrant(reconpolicy.RepoGrantInput{
		Config: reconpolicy.PrivateReady, Member: member, Repo: repo, Action: reconpolicy.ImplementationReviewer,
		Epoch: 1, Reader: reader, Root: "/reviews/primary", Branch: "main", LegacySince: "10.2", Native: native,
		Authors: []reconpolicy.AuthorBinding{author}, Scope: reconpolicy.Team, HeadPin: pull.Head})
	if memberDecision.Outcome != reconpolicy.Allowed || grantDecision.Outcome != reconpolicy.Allowed {
		t.Fatal(memberDecision, grantDecision)
	}
	return reviewProof{member: policy, grant: grant, request: reconpolicy.Request{
		Assignment: reconpolicy.Assignment{Member: member, Action: reconpolicy.ImplementationReviewer, Target: subject},
		Reference:  reconpolicy.WorkReference{State: reconpolicy.ResolvedReference, Target: subject},
		Stage:      reconpolicy.Intake, Mode: reconpolicy.Native, Trigger: reconpolicy.SlackIntake,
		Source: source, Branch: "main", Base: pull.Base, Head: pull.Head,
	}, facts: reconpolicy.Evidence{
		Slack: reconpolicy.SlackRead{Message: reconpolicy.Verified, Membership: reconpolicy.Verified,
			Addressed: reconpolicy.Verified, Principal: principal, Source: source},
		Repo: reconpolicy.RepoRead{State: reconpolicy.Verified, Repo: repo, Reader: reader},
		Pull: reconpolicy.PullRead{State: reconpolicy.Verified, Subject: subject, Open: true,
			Author: author.Author, Head: pull.Head, ReviewerAssigned: reconpolicy.Verified, Reviewer: reader.Actor},
		Native: reconpolicy.NativeRead{State: reconpolicy.Verified, Binding: native},
	}}
}

func TestReconciliationSlackClockRequiresOneOriginDate(t *testing.T) {
	h := http.Header{}
	date := time.Unix(109, 0).UTC().Format(http.TimeFormat)
	h.Add("Date", date)
	if slackOriginDate(h) != date {
		t.Fatal(h)
	}
	h.Add("Date", date)
	if slackOriginDate(h) != "" {
		t.Fatal("duplicate Date accepted")
	}
	h.Set("Date", date)
	h.Set("Age", "1")
	if slackOriginDate(h) != "" {
		t.Fatal("cached Date accepted")
	}
}
