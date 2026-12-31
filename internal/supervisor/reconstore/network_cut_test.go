package reconstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"modernc.org/sqlite"
)

func TestNetworkCutRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		want     error
		applied  bool
		sequence uint64
	}{
		{"before-dispatch", ErrUnavailable, false, 2},
		{"after-durable-commit", ErrUnknownCommit, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			meta, _ := storeFixture()
			primaryCut := &networkCut{}
			primary := openNetworkCutStore(t, meta, primaryCut)
			independent := openNetworkCutStore(t, meta, &networkCut{})
			networkCutInit(t, independent)
			change := newNetworkCutChange(meta, 1, "1.1", "primary", "secondary")
			other := newNetworkCutChange(meta, 2, "2.1", "independent")

			primaryCut.offline.Store(!tc.applied)
			primaryCut.dropCommit.Store(tc.applied)
			if receipt, err := change.apply(ctx, primary); receipt != (CommitReceipt{}) ||
				!errors.Is(err, tc.want) || !errors.Is(err, io.ErrClosedPipe) {
				t.Fatalf("apply across cut = %+v, %v, want zero receipt and %v wrapping the cut", receipt, err, tc.want)
			}
			if got := primaryCut.commits.Load(); (got == 1) != tc.applied || got > 1 {
				t.Fatalf("faulted writer committed %d transactions", got)
			}
			if receipt, found, err := primary.Receipt(ctx, change.id); receipt != (CommitReceipt{}) || found || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("receipt during cut = %+v, %v, %v", receipt, found, err)
			}

			// Store availability and recovery are independent for the unaffected scope.
			otherReceipt, err := other.apply(ctx, independent)
			networkCutCheck(t, err)
			if otherReceipt.Sequence != 3-tc.sequence {
				t.Fatalf("independent sequence = %d, want %d", otherReceipt.Sequence, 3-tc.sequence)
			}
			assertNetworkCutScope(t, independent, other, true)
			assertNetworkCutScope(t, independent, change, tc.applied)

			networkCutCheck(t, primary.Close())
			reconnected := openNetworkCutStore(t, meta, &networkCut{})
			// Resolve the exact ChangeID after reconnect before permitting replay.
			if receipt, found, err := reconnected.Receipt(ctx, other.id); err != nil || !found || receipt != otherReceipt {
				t.Fatalf("independent receipt after reconnect = %+v, %v, %v", receipt, found, err)
			}
			recovered, found, err := reconnected.Receipt(ctx, change.id)
			networkCutCheck(t, err)
			if found != tc.applied || !found && recovered != (CommitReceipt{}) {
				t.Fatalf("exact receipt after reconnect = %+v, found %v, want found %v", recovered, found, tc.applied)
			}
			if !found {
				recovered, err = change.apply(ctx, reconnected)
				networkCutCheck(t, err)
			}
			if recovered.ID != change.id || recovered.Epoch != meta.Epoch || recovered.Sequence != tc.sequence ||
				recovered.Digest == (assignment.Digest{}) || recovered.Digest == otherReceipt.Digest {
				t.Fatalf("unexpected exact receipt after recovery: %+v", recovered)
			}

			// Deliberate redelivery after resolution must keep both durable scopes intact.
			replayed, err := change.apply(ctx, reconnected)
			networkCutCheck(t, err)
			if replayed != recovered {
				t.Fatalf("redelivery receipt = %+v, want %+v", replayed, recovered)
			}
			assertNetworkCutScope(t, reconnected, change, true)
			assertNetworkCutScope(t, reconnected, other, true)
			state, _, err := reconnected.Snapshot(ctx, Scope{All: true})
			networkCutCheck(t, err)
			if len(state.Records) != 7 || len(state.Outbox()) != 2 {
				t.Fatalf("after redelivery: %d rows and %d effects, want 7 rows and 2 effects", len(state.Records), len(state.Outbox()))
			}
			t.Logf("first apply: %v; exact receipt found before retry: %v; sequences: affected=%d independent=%d; after replay: 3 recipients, 2 effects", tc.want, found, recovered.Sequence, otherReceipt.Sequence)
		})
	}
}

type networkCutChange struct {
	id     ChangeID
	expect Expect
	batch  Fanout
	effect ThreadEffect
}

func newNetworkCutChange(meta Metadata, ordinal byte, root string, names ...string) networkCutChange {
	source := assignment.SourceKey{Slack: assignment.SlackKey{Workspace: "workspace", Channel: "channel", RootTS: root, MessageTS: root}}
	delivery := Delivery{Delivery: DeliveryKey{Source: source, Revision: assignment.Digest{ordinal}}, Proof: assignment.Digest{10, ordinal}}
	var recipients []Recipient
	for _, name := range names {
		member := assignment.MemberKey{Installation: meta.Installation, Member: name}
		delivery.Recipients = append(delivery.Recipients, member)
		recipients = append(recipients, Recipient{Delivery: delivery.Delivery, Member: member, State: assignment.EventPending})
	}
	member := recipients[0].Member
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: member, Source: source}, Revision: delivery.Delivery.Revision}
	key := assignment.EffectKey{Thread: assignment.ThreadKey{Member: member, Workspace: "workspace", Channel: "channel", Root: root},
		Action: "slack-only-turn", Destination: assignment.Destination{Member: member, Provider: "slack", Target: root}, Events: []assignment.EventRef{ref}}
	effect := ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: ref,
		EffectIntent: assignment.EffectIntent{Key: key, Payload: assignment.Digest{20, ordinal}}}}
	return networkCutChange{id: ChangeID{ordinal}, batch: Fanout{Delivery: delivery, Recipients: recipients}, effect: effect,
		expect: Expect{VersionSet: VersionSet{Epoch: meta.Epoch, Records: map[RecordKey]assignment.Version{effect.Key(): 0}}}}
}

func (c networkCutChange) apply(ctx context.Context, store *Store) (CommitReceipt, error) {
	return store.Apply(ctx, c.id, c.expect, Delta{Fanout: []Fanout{c.batch}, Records: []Row{{Version: 1, Value: c.effect}}})
}

func assertNetworkCutScope(t *testing.T, store *Store, change networkCutChange, present bool) {
	t.Helper()
	state, _, err := store.Snapshot(t.Context(), Scope{Members: change.batch.Delivery.Recipients})
	networkCutCheck(t, err)
	if !present {
		if len(state.Records) != 0 {
			t.Fatalf("unapplied scope has %d records", len(state.Records))
		}
		return
	}
	if len(state.Records) != len(change.batch.Recipients)+2 || len(state.Outbox()) != 1 {
		t.Fatalf("committed scope has %d rows and %d effects, want %d rows and 1 effect", len(state.Records), len(state.Outbox()), len(change.batch.Recipients)+2)
	}
	for _, recipient := range change.batch.Recipients {
		if got := state.Records[recipient.Key()]; got != (Row{Version: 1, Value: recipient}) {
			t.Fatalf("recipient %s: got %+v, want version 1 and %+v", recipient.Member.Member, got, recipient)
		}
	}
	effect := state.Outbox()[change.effect.Effect.Key.ID()]
	if effect.State != assignment.EffectPending || effect.Payload != change.effect.Effect.Payload {
		t.Fatalf("outbox has incorrect effect: %+v", effect)
	}
}

// Back the real Store transactions with isolated in-memory SQL. Only its
// advisory lock calls are emulated because these scenarios serialize writers.
func networkCutInit(t *testing.T, store *Store) {
	t.Helper()
	schema := strings.NewReplacer(" BIGINT UNSIGNED", " BIGINT", " INT UNSIGNED", " INT",
		",\n  INDEX by_member (member_id, kind, id)", "", "UNIQUE KEY by_sequence (sequence)", "UNIQUE (sequence)").Replace(schemaSQL)
	for stmt := range strings.SplitSeq(schema, ";") {
		if strings.TrimSpace(stmt) != "" {
			_, err := store.db.ExecContext(t.Context(), stmt)
			networkCutCheck(t, err)
		}
	}
	meta := store.metadata
	_, err := store.db.ExecContext(t.Context(), "INSERT INTO recon_metadata VALUES (1,?,?,?,?,0,?)",
		meta.Schema, meta.Installation, meta.Epoch, meta.Manifest[:], make([]byte, 32))
	networkCutCheck(t, err)
}

func openNetworkCutStore(t *testing.T, meta Metadata, cut *networkCut) *Store {
	t.Helper()
	store := &Store{db: sql.OpenDB(cut), metadata: meta, lockName: "network-cut-fixture"}
	t.Cleanup(func() { networkCutCheck(t, store.Close()) })
	return store
}

func networkCutCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type networkCut struct {
	offline    atomic.Bool
	dropCommit atomic.Bool
	commits    atomic.Uint32
}

func (c *networkCut) Driver() driver.Driver { return &sqlite.Driver{} }

func (c *networkCut) Connect(context.Context) (driver.Conn, error) {
	if c.offline.Load() {
		return nil, io.ErrClosedPipe
	}
	conn, err := c.Driver().Open("file:recon-network-cut?mode=memory&cache=shared")
	if err != nil {
		return nil, err
	}
	return &networkCutConn{Conn: conn, cut: c}, nil
}

type networkCutConn struct {
	driver.Conn
	cut *networkCut
}

func (c *networkCutConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.cut.offline.Load() {
		return nil, io.ErrClosedPipe
	}
	switch query {
	case "SELECT GET_LOCK(?, 1)", "SELECT RELEASE_LOCK(?)":
		query, args = "SELECT 1", nil
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c *networkCutConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c *networkCutConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &networkCutTx{Tx: tx, cut: c.cut}, nil
}

type networkCutTx struct {
	driver.Tx
	cut *networkCut
}

func (tx *networkCutTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	tx.cut.commits.Add(1)
	if tx.cut.dropCommit.Swap(false) {
		tx.cut.offline.Store(true)
		return io.ErrClosedPipe
	}
	return nil
}
