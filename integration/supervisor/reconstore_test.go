package supervisor_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"

	"database/sql"
	"github.com/go-sql-driver/mysql"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"net/netip"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dolt"
	"github.com/testcontainers/testcontainers-go/wait"
)

const reconDoltImage = "dolthub/dolt-sql-server:2.9.1@sha256:faab64857f646e482eb0fc3d17250f5ad99f3f4a59fdaccd39360bc734f0e610"

func TestReconciliationStore(t *testing.T) {
	ctx := t.Context()
	db, err := dolt.Run(ctx, reconDoltImage, dolt.WithDatabase("reconciliation"), dolt.WithUsername("fixture"), dolt.WithPassword("fixture"),
		tc.WithEnv(map[string]string{"DOLT_ROOT_HOST": "%"}), tc.WithWaitStrategy(wait.ForLog("Dolt init process done. Ready for connections.")),
		tc.WithHostConfigModifier(func(cfg *container.HostConfig) {
			loopback := []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			cfg.PortBindings = network.PortMap{network.MustParsePort("3306/tcp"): loopback, network.MustParsePort("33060/tcp"): loopback}
		}))
	tc.CleanupContainer(t, db)
	reconCheck(t, err)

	dsn := db.MustConnectionString(ctx)
	admin := reconSQL(t, dsn)
	defer admin.Close()
	var version string
	reconCheck(t, admin.QueryRowContext(ctx, "SELECT DOLT_VERSION()").Scan(&version))
	t.Log("Dolt", version)

	meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1}
	store, err := reconstore.Initialize(ctx, dsn, meta)
	reconCheck(t, err)
	defer store.Close()
	runReconciliationFixture(t, db, admin, store, dsn, meta)
}

func reconSQL(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("mysql", dsn)
	reconCheck(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		err = db.PingContext(ctx)
		if err == nil {
			return db
		}
		select {
		case <-ctx.Done():
			db.Close()
			t.Fatalf("disposable Dolt never became ready: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func reconCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func runReconciliationFixture(t *testing.T, db *dolt.DoltContainer, admin *sql.DB, store *reconstore.Store, dsn string, meta reconstore.Metadata) {
	t.Helper()
	ctx := t.Context()
	member := assignment.MemberKey{Installation: meta.Installation, Member: "reviewer"}
	author := assignment.MemberKey{Installation: meta.Installation, Member: "author"}
	subject := assignment.Subject{Repo: assignment.RepoKey{Host: "github.com", ID: 42}, Kind: assignment.Issue, Number: 12}
	parent := assignment.AssignmentKey{Member: member, Role: assignment.Reviewer, Phase: assignment.Plan, Target: subject}
	child := assignment.AssignmentKey{Member: author, Role: assignment.Author, Phase: assignment.Implementation, Target: subject}
	childPlan := child
	childPlan.Phase = assignment.Plan
	parentScope := reconstore.Scope{Assignments: []assignment.AssignmentKey{parent}}
	childScope := reconstore.Scope{Assignments: []assignment.AssignmentKey{child}}

	source := assignment.SlackKey{Workspace: "workspace", Channel: "channel", RootTS: "1.1", MessageTS: "2.01"}
	proposal := assignment.Revision{Base: "main", Plan: assignment.Digest{1}}
	planned := assignment.Request{Sequence: 1, RevisionOrder: 1, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: parent, Freshness: source, Revision: proposal, Proof: assignment.Digest{2},
		Grant: assignment.GrantRevision{3}, Event: assignment.EventRef{
			Recipient: assignment.RecipientKey{Member: parent.Member, Source: assignment.SourceKey{Slack: source}},
			Revision:  assignment.Digest{4},
		},
	}}
	implementation := assignment.Request{Sequence: 1, RevisionOrder: 1, Authority: assignment.Authority{
		State: assignment.Allow, Assignment: child, Revision: proposal, Proof: assignment.Digest{5},
		Grant: assignment.GrantRevision{6}, Event: assignment.EventRef{
			Recipient: assignment.RecipientKey{Member: child.Member, Source: assignment.SourceKey{Forge: assignment.ForgeKey{
				Repo: subject.Repo, Kind: assignment.ForgeIssueComment, ID: 43,
			}}},
			Revision: assignment.Digest{7},
		},
	}}
	approval := assignment.PlanApproval{
		Parent: assignment.PlanParent{Assignment: parent, Generation: 1}, Proposal: proposal.Plan, Base: proposal.Base,
		Approval: assignment.Digest{8}, Sequence: 1, Implementation: &implementation,
	}
	delivery := reconstore.Delivery{Delivery: reconstore.DeliveryKey{Relay: reconstore.RelayKey{
		Epoch: "relay-epoch", Observer: "observer", ObserverInstallation: 1, Subject: subject, Generation: 1,
	}}, Proof: assignment.Digest{9}, Recipients: []assignment.MemberKey{member, author}}
	firstRecipient := reconstore.Recipient{Delivery: delivery.Delivery, Member: member, State: assignment.EventPending}
	secondRecipient := reconstore.Recipient{Delivery: delivery.Delivery, Member: author, State: assignment.EventRejected,
		Proof: assignment.Digest{10}, Reason: "fixture-exclusion"}
	batch := reconstore.Fanout{Delivery: delivery, Recipients: []reconstore.Recipient{firstRecipient, secondRecipient}}
	var initialReceipt reconstore.CommitReceipt
	scan := reconstore.ScanScope{Provider: "github", Identity: "reader", Repository: subject.Repo, Endpoint: "detail", Parent: "issue/12"}
	var read reconstore.ReadToken
	subscription := reconstore.Subscription{Stream: reconstore.StreamKey{Assignment: child, Generation: 1,
		Stream: "discussion", Subscription: assignment.Digest{11}}, Active: true, Evidence: assignment.Digest{12}}

	if !t.Run("atomic-fanout-and-linked-state", func(t *testing.T) {
		var err error
		read, err = store.AllocateRead(ctx, scan)
		reconCheck(t, err)
		state, versions, err := store.Snapshot(ctx, reconstore.Scope{Assignments: []assignment.AssignmentKey{parent}, Records: []reconstore.RecordKey{scan.Key()}})
		reconCheck(t, err)
		domain, err := assignment.Reduce(state.State, planned)
		reconCheck(t, err)
		cursor := state.Records[scan.Key()].Value.(reconstore.ScanCursor)
		cursor.Covered, cursor.Checkpoint, cursor.Proof = read.Sequence, "page-1", assignment.Digest{13}
		delta := reconstore.Delta{Delta: domain, Fanout: []reconstore.Fanout{batch}, Reads: []reconstore.ReadToken{read},
			Records: []reconstore.Row{{Version: versions.Records[scan.Key()] + 1, Value: cursor}}}
		expect := reconstore.Expect{VersionSet: versions}
		var sequence uint64
		reconCheck(t, admin.QueryRowContext(ctx, "SELECT sequence FROM recon_metadata").Scan(&sequence))
		syntheticID := reconstore.ChangeID{255}
		dbDigest := assignment.Digest{255}
		_, err = admin.ExecContext(ctx, "INSERT INTO recon_changes (id,digest,sequence) VALUES (?,?,?)", syntheticID[:], dbDigest[:], sequence+1)
		reconCheck(t, err)
		_, err = store.Apply(ctx, reconstore.ChangeID{1}, expect, delta)
		reconError(t, err, reconstore.ErrConflict)
		_, err = admin.ExecContext(ctx, "DELETE FROM recon_changes WHERE id=?", syntheticID[:])
		reconCheck(t, err)
		after, _, err := store.Snapshot(ctx, reconstore.Scope{All: true})
		reconCheck(t, err)
		if len(after.Assignments) != 0 || len(after.Records) != 1 ||
			after.Records[scan.Key()].Value.(reconstore.ScanCursor).Covered != 0 {
			t.Fatal("late constraint failure leaked a partial transition")
		}
		if _, ok, err := store.Receipt(ctx, reconstore.ChangeID{1}); ok || err != nil {
			t.Fatalf("rolled-back change receipt: found %v, error %v", ok, err)
		}
		initialReceipt, err = store.Apply(ctx, reconstore.ChangeID{1}, expect, delta)
		reconCheck(t, err)
		retry, err := store.Apply(ctx, reconstore.ChangeID{1}, expect, delta)
		reconCheck(t, err)
		if retry != initialReceipt || retry.Sequence != sequence+1 {
			t.Fatal("retry did not return the original receipt")
		}
		changed := delta
		changed.Fanout = []reconstore.Fanout{{Delivery: delivery, Recipients: []reconstore.Recipient{secondRecipient, firstRecipient}}}
		reordered, err := store.Apply(ctx, reconstore.ChangeID{1}, expect, changed)
		reconCheck(t, err)
		if reordered != initialReceipt {
			t.Fatal("recipient ordering changed the commit identity")
		}
		state, versions, err = store.Snapshot(ctx, parentScope)
		reconCheck(t, err)
		domain, err = assignment.Reduce(state.State, approval)
		reconCheck(t, err)
		versions.Records[subscription.Key()] = 0
		_, err = store.Apply(ctx, reconstore.ChangeID{2}, reconstore.Expect{VersionSet: versions},
			reconstore.Delta{Delta: domain, Records: []reconstore.Row{{Version: 1, Value: subscription}}})
		reconCheck(t, err)
		childState, children, err := store.Snapshot(ctx, childScope)
		reconCheck(t, err)
		if children.Assignments[child] != 1 || children.Assignments[parent] != 2 ||
			children.Fences[parent.Fence()] != 0 || children.Fences[child.Fence()] != 0 ||
			childState.Assignments[child].Parent != approval.Parent {
			t.Fatal("child snapshot omitted linked authority")
		}
		if version, ok := children.Assignments[childPlan]; !ok || version != 0 {
			t.Fatal("child snapshot omitted absent sibling phase")
		}
		for _, k := range []assignment.FenceKey{parent.Fence(), child.Fence()} {
			if _, found := children.Fences[k]; !found {
				t.Fatal("missing linked fence absence check")
			}
		}
		parentState, _, err := store.Snapshot(ctx, parentScope)
		reconCheck(t, err)
		if parentState.Assignments[child].Generation != 1 {
			t.Fatal("parent snapshot omitted its implementation child")
		}
	}) {
		t.FailNow()
	}

	var reservation assignment.Reservation
	if !t.Run("independent-writers-and-paused-member", func(t *testing.T) {
		other, err := reconstore.Open(ctx, dsn, meta)
		reconCheck(t, err)
		defer other.Close()
		state, versions, err := store.Snapshot(ctx, childScope)
		reconCheck(t, err)
		row := state.Assignments[child]
		ticket := assignment.Reservation{
			Assignment: child, Generation: row.Generation, Version: row.Version, Revision: row.Revision, Grant: row.Grant,
			Source: row.Authority, Nonce: assignment.Digest{15}, Events: []assignment.EventRef{implementation.Authority.Event},
			Attempt: 1, Sandbox: "sandbox", Boot: "boot", Checkout: "/fixture", Lease: assignment.Digest{16},
		}
		first, err := assignment.Reduce(state.State, assignment.Reserve{Reservation: ticket})
		reconCheck(t, err)
		ticket.Nonce = assignment.Digest{17}
		second, err := assignment.Reduce(state.State, assignment.Reserve{Reservation: ticket})
		reconCheck(t, err)
		expected := reconstore.Expect{VersionSet: versions, Grants: map[assignment.AssignmentKey]assignment.GrantRevision{child: row.Grant}}
		start := make(chan struct{})
		outcomes := make(chan error, 2)
		go func() {
			<-start
			_, err := store.Apply(ctx, reconstore.ChangeID{3}, expected, reconstore.Delta{Delta: first})
			outcomes <- err
		}()
		go func() {
			<-start
			_, err := other.Apply(ctx, reconstore.ChangeID{4}, expected, reconstore.Delta{Delta: second})
			outcomes <- err
		}()
		close(start)
		wins, conflicts := 0, 0
		for range 2 {
			switch err := <-outcomes; {
			case err == nil:
				wins++
			case errors.Is(err, reconstore.ErrConflict):
				conflicts++
			default:
				t.Fatal(err)
			}
		}
		if wins != 1 || conflicts != 1 {
			t.Fatalf("writers: %d winner, %d conflicts", wins, conflicts)
		}
		state, versions, err = store.Snapshot(ctx, childScope)
		reconCheck(t, err)
		probe, err := admin.BeginTx(ctx, nil)
		reconCheck(t, err)
		defer probe.Rollback()
		_, err = probe.ExecContext(ctx, "UPDATE recon_rows SET version=version+1 WHERE kind='assignment'")
		reconCheck(t, err)
		_, isolated, err := other.Snapshot(ctx, childScope)
		reconCheck(t, err)
		if isolated.Assignments[child] != versions.Assignments[child] {
			t.Fatal("snapshot saw an uncommitted write from another connection")
		}
		reconCheck(t, probe.Rollback())
		if len(state.Assignments[child].Attempts) != 1 {
			t.Fatal("multiple durable reservations")
		}
		for _, attempt := range state.Assignments[child].Attempts {
			reservation = attempt.Reservation
		}

		pause := reconstore.Member{Member: child.Member, Paused: true, Evidence: assignment.Digest{18}}
		_, err = other.Apply(ctx, reconstore.ChangeID{5}, reconstore.Expect{VersionSet: versions},
			reconstore.Delta{Records: []reconstore.Row{{Version: 1, Value: pause}}})
		reconCheck(t, err)
		state, versions, err = store.Snapshot(ctx, childScope)
		reconCheck(t, err)
		launch := assignment.Launch{Reservation: reservation, Version: state.Assignments[child].Version,
			FenceVersion: state.Fences[child.Fence()].Version, Proof: assignment.Digest{19}}
		domain, err := assignment.Reduce(state.State, launch)
		reconCheck(t, err)
		_, err = store.Apply(ctx, reconstore.ChangeID{6}, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: domain})
		reconError(t, err, reconstore.ErrConflict)
		pause.Paused = false
		_, err = other.Apply(ctx, reconstore.ChangeID{7}, reconstore.Expect{VersionSet: versions},
			reconstore.Delta{Records: []reconstore.Row{{Version: 2, Value: pause}}})
		reconCheck(t, err)
		reconApply(t, store, childScope, 6, launch)
	}) {
		t.FailNow()
	}

	if !t.Run("outbox-ack-and-independent-cursors", func(t *testing.T) {
		effect := assignment.EffectIntent{Key: assignment.EffectKey{Assignment: child,
			Action: "publish", Generation: 1, Destination: assignment.Destination{Member: author, Provider: "forge", Target: "issue"},
			Events: reservation.Events, Revision: proposal}, Payload: assignment.Digest{20}}
		reconApply(t, store, childScope, 8, assignment.AttemptUpdate{Assignment: child, ID: reservation.LaunchID(),
			Status: assignment.AttemptFinished, Proof: assignment.Digest{21}, Native: "synthetic-native", Result: assignment.TurnWaiting,
			MayProgress: true, Effects: []assignment.EffectIntent{effect}})
		reconApply(t, store, childScope, 9, assignment.EffectUpdate{Assignment: child, ID: effect.Key.ID(),
			Status: assignment.EffectDispatched, Proof: assignment.Digest{22}})
		_, err := store.AllocateRead(ctx, scan)
		reconCheck(t, err)
		scope := reconstore.Scope{Assignments: []assignment.AssignmentKey{child}, Records: []reconstore.RecordKey{
			firstRecipient.Key(), scan.Key(),
		}}
		state, versions, err := store.Snapshot(ctx, scope)
		reconCheck(t, err)
		if state.Outbox()[effect.Key.ID()].State != assignment.EffectDispatched {
			t.Fatal("assignment intent missing from outbox")
		}
		if state.Records[scan.Key()].Value.(reconstore.ScanCursor).Covered == 0 {
			t.Fatal("allocating a new read lost previous coverage")
		}
		ack := reconstore.WorkAck{Stream: subscription.Stream, Event: implementation.Authority.Event,
			Sequence: implementation.Sequence, State: assignment.EventDelivered, Proof: assignment.Digest{23}}
		cursor := reconstore.ApplicationCursor{Stream: subscription.Stream, Covered: ack.Sequence, Ack: ack.Key().ID}
		firstRecipient.State, firstRecipient.Proof = assignment.EventDelivered, ack.Proof
		versions.Records[ack.Key()], versions.Records[cursor.Key()] = 0, 0
		domain, err := assignment.Reduce(state.State, assignment.EffectUpdate{Assignment: child, ID: effect.Key.ID(),
			Status: assignment.EffectConfirmed, Proof: ack.Proof})
		reconCheck(t, err)
		delta := reconstore.Delta{Delta: domain, Records: []reconstore.Row{
			{Version: 1, Value: ack}, {Version: 1, Value: cursor}, {Version: 2, Value: firstRecipient},
		}}
		// An older read cannot complete this batch or advance application.
		delta.Reads = []reconstore.ReadToken{read}
		_, err = store.Apply(ctx, reconstore.ChangeID{10}, reconstore.Expect{VersionSet: versions}, delta)
		reconError(t, err, reconstore.ErrConflict)
		delta.Reads = nil
		_, err = store.Apply(ctx, reconstore.ChangeID{10}, reconstore.Expect{VersionSet: versions}, delta)
		reconCheck(t, err)
		remove := assignment.Observation{Scope: parent.Fence(), Key: assignment.ObservationKey{Stream: "detail", Sequence: 2},
			OrderDomain: "canonical", Order: 2, Status: assignment.Removed, Proof: assignment.Digest{24}}
		inhibition := reconstore.Inhibitor{Fence: parent.Fence(), Entries: []reconstore.Revocation{{Observation: remove}}}
		state, versions, err = store.Snapshot(ctx, parentScope)
		reconCheck(t, err)
		_, err = store.Apply(ctx, reconstore.ChangeID{14}, reconstore.Expect{VersionSet: versions},
			reconstore.Delta{Records: []reconstore.Row{{Version: 1, Value: inhibition}}})
		reconCheck(t, err)
		state, versions, err = store.Snapshot(ctx, parentScope)
		reconCheck(t, err)
		inhibition.Entries[0].Applied = true
		applied := reconstore.Delta{Records: []reconstore.Row{{Version: 2, Value: inhibition}}}
		_, err = store.Apply(ctx, reconstore.ChangeID{11}, reconstore.Expect{VersionSet: versions}, applied)
		reconError(t, err, reconstore.ErrConflict)
		applied.Delta, err = assignment.Reduce(state.State, remove)
		reconCheck(t, err)
		_, err = store.Apply(ctx, reconstore.ChangeID{11}, reconstore.Expect{VersionSet: versions}, applied)
		reconCheck(t, err)
		state, _, err = store.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{author, member}})
		reconCheck(t, err)
		if !state.Assignments[parent].Retired || state.Assignments[child].Subscription || len(state.ActiveSubscriptions()) != 0 ||
			state.Outbox()[effect.Key.ID()].State != assignment.EffectConfirmed ||
			state.Records[cursor.Key()].Value != cursor || state.Records[secondRecipient.Key()].Value != secondRecipient {
			t.Fatal("retirement or effect confirmation changed independent durable evidence")
		}
	}) {
		t.FailNow()
	}

	if !t.Run("hard-restart-redelivery-and-import", func(t *testing.T) {
		before, err := store.Export(ctx)
		reconCheck(t, err)
		reconCheck(t, store.Close())
		docker, err := tc.NewDockerClientWithOpts(ctx)
		reconCheck(t, err)
		defer docker.Close()
		_, err = docker.ContainerKill(ctx, db.GetContainerID(), client.ContainerKillOptions{Signal: "SIGKILL"})
		reconCheck(t, err)
		reconCheck(t, db.Start(ctx))
		dsn = db.MustConnectionString(ctx)
		admin = reconSQL(t, dsn)
		defer admin.Close()
		writer, err := reconstore.Open(ctx, dsn, meta)
		reconCheck(t, err)
		defer writer.Close()

		after, err := writer.Export(ctx)
		reconCheck(t, err)
		if !bytes.Equal(before, after) {
			t.Fatal("restart changed durable state")
		}
		got, found, err := writer.Receipt(ctx, initialReceipt.ID)
		reconCheck(t, err)
		if !found || got != initialReceipt {
			t.Fatal("committed receipt missing after restart")
		}
		_, err = writer.ObserveAndFanout(ctx, reconstore.ChangeID{12}, meta.Epoch, batch)
		reconCheck(t, err)
		conflict := batch
		conflict.Delivery.Proof = assignment.Digest{25}
		_, err = writer.ObserveAndFanout(ctx, reconstore.ChangeID{13}, meta.Epoch, conflict)
		reconError(t, err, reconstore.ErrConflict)
		state, _, err := writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{member, author}})
		reconCheck(t, err)
		if state.Records[firstRecipient.Key()].Value != firstRecipient || state.Records[secondRecipient.Key()].Value != secondRecipient ||
			len(state.Outbox()) != 1 {
			t.Fatal("redelivery changed dispositions or duplicated an effect")
		}
		changed := meta
		changed.Epoch++
		_, err = reconstore.Open(ctx, dsn, changed)
		reconError(t, err, reconstore.ErrSchema)
		changed = meta
		changed.Schema++
		_, err = reconstore.Initialize(ctx, dsn, changed)
		reconError(t, err, reconstore.ErrSchema)

		cfg, err := mysql.ParseDSN(dsn)
		reconCheck(t, err)
		rootConfig := *cfg
		rootConfig.User, rootConfig.Passwd = "root", ""
		root := reconSQL(t, rootConfig.FormatDSN())
		defer root.Close()
		_, err = root.ExecContext(ctx, "CREATE DATABASE recon_staging")
		reconCheck(t, err)
		_, err = root.ExecContext(ctx, "GRANT SELECT, INSERT, UPDATE, CREATE ON recon_staging.* TO 'fixture'@'%'")
		reconCheck(t, err)
		cfg.DBName = "recon_staging"
		staging, err := reconstore.Initialize(ctx, cfg.FormatDSN(), meta)
		reconCheck(t, err)
		defer staging.Close()
		full, err := writer.Export(ctx)
		reconCheck(t, err)
		corrupt := bytes.Clone(full)
		i := bytes.Index(corrupt, []byte(`"Sequence":`))
		if i < 0 {
			t.Fatal("fixture archive lacks sequence")
		}
		corrupt[i] = '!'
		reconError(t, staging.Import(ctx, corrupt), reconstore.ErrInvalid)
		reconCheck(t, staging.Import(ctx, full))
		reconCheck(t, staging.Import(ctx, full))
		copied, err := staging.Export(ctx)
		reconCheck(t, err)
		if !reflect.DeepEqual(full, copied) {
			t.Fatal("staging round trip changed the authoritative state")
		}
		_, err = staging.AllocateRead(ctx, scan)
		reconCheck(t, err)
		reconError(t, staging.Import(ctx, full), reconstore.ErrConflict)
	}) {
		t.FailNow()
	}
}

func reconError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want %v", err, want)
	}
}

func reconApply(t *testing.T, s *reconstore.Store, scope reconstore.Scope, id byte, input assignment.Input) {
	t.Helper()
	state, versions, err := s.Snapshot(t.Context(), scope)
	reconCheck(t, err)
	delta, err := assignment.Reduce(state.State, input)
	reconCheck(t, err)
	_, err = s.Apply(t.Context(), reconstore.ChangeID{id}, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta})
	reconCheck(t, err)
}
