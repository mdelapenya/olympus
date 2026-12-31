package supervisor_test

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dolt"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestReconciliationStoreNetworkCut(t *testing.T) {
	db, err := dolt.Run(t.Context(), reconDoltImage, dolt.WithDatabase("network_cut"), dolt.WithUsername("fixture"), dolt.WithPassword("fixture"),
		tc.WithEnv(map[string]string{"DOLT_ROOT_HOST": "%"}), tc.WithWaitStrategy(wait.ForLog("Dolt init process done. Ready for connections.")),
		tc.WithHostConfigModifier(func(cfg *container.HostConfig) {
			loopback := []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			cfg.PortBindings = network.PortMap{network.MustParsePort("3306/tcp"): loopback, network.MustParsePort("33060/tcp"): loopback}
		}))
	tc.CleanupContainer(t, db)
	reconCheck(t, err)
	dsn, err := mysql.ParseDSN(db.MustConnectionString(t.Context()))
	reconCheck(t, err)
	_, port, err := net.SplitHostPort(dsn.Addr)
	reconCheck(t, err)
	dsn.Addr = net.JoinHostPort("127.0.0.1", port)
	dsn.Timeout, dsn.ReadTimeout, dsn.WriteTimeout = 5*time.Second, 5*time.Second, 5*time.Second
	reconCheck(t, reconSQL(t, dsn.FormatDSN()).Close())

	meta := reconstore.Metadata{Schema: reconstore.SchemaVersion, Installation: "fixture", Epoch: 1}
	observer, err := reconstore.Initialize(t.Context(), dsn.FormatDSN(), meta)
	reconCheck(t, err)
	defer observer.Close()
	for _, tc := range []struct {
		name      string
		ordinal   byte
		root      string
		otherRoot string
		want      error
		committed bool
	}{
		{"pre-dispatch", 1, "1.1", "1.2", reconstore.ErrUnavailable, false},
		{"lost-commit-response", 3, "2.1", "2.2", reconstore.ErrUnknownCommit, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cfg := dsn.Clone()
			cfg.Net = "reconstore-network-cut-fixture"
			cut := &reconNetworkCut{}
			mysql.RegisterDialContext(cfg.Net, cut.dial)
			t.Cleanup(func() { mysql.DeregisterDialContext(cfg.Net) })
			writer, err := reconstore.Open(ctx, cfg.FormatDSN(), meta)
			reconCheck(t, err)
			defer writer.Close()

			id, otherID := reconstore.ChangeID{tc.ordinal}, reconstore.ChangeID{tc.ordinal + 1}
			batch := reconNetworkFanout(meta, tc.root, tc.name+"-one", tc.name+"-two")
			other := reconNetworkFanout(meta, tc.otherRoot, tc.name+"-independent")
			recipient := batch.Recipients[0].Member
			ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: recipient, Source: batch.Delivery.Delivery.Source}, Revision: batch.Delivery.Delivery.Revision}
			effectKey := assignment.EffectKey{Thread: assignment.ThreadKey{Member: recipient, Workspace: "workspace", Channel: "channel", Root: tc.root},
				Action: "slack-only-turn", Destination: assignment.Destination{Member: recipient, Provider: "slack", Target: tc.root}, Events: []assignment.EventRef{ref}}
			effect := reconstore.ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: ref,
				EffectIntent: assignment.EffectIntent{Key: effectKey, Payload: assignment.Digest{tc.ordinal}}}}
			expect := reconstore.Expect{VersionSet: reconstore.VersionSet{Epoch: meta.Epoch, Records: map[reconstore.RecordKey]assignment.Version{effect.Key(): 0}}}
			delta := reconstore.Delta{Fanout: []reconstore.Fanout{batch}, Records: []reconstore.Row{{Version: 1, Value: effect}}}

			cut.offline.Store(!tc.committed)
			cut.dropCommit.Store(tc.committed)
			failed, err := writer.Apply(ctx, id, expect, delta)
			reconError(t, err, tc.want)
			if failed != (reconstore.CommitReceipt{}) || cut.swallowedOK.Load() != tc.committed {
				t.Fatalf("cut apply returned %+v, swallowed commit OK: %v", failed, cut.swallowedOK.Load())
			}
			if result, found, err := writer.Receipt(ctx, id); found || result != (reconstore.CommitReceipt{}) {
				t.Fatalf("receipt path across cut returned %+v, found %v, error %v", result, found, err)
			} else {
				reconError(t, err, reconstore.ErrUnavailable)
			}

			otherReceipt, err := observer.ObserveAndFanout(ctx, otherID, meta.Epoch, other)
			reconCheck(t, err)
			reconCheck(t, writer.Close())
			reconnected, err := reconstore.Open(ctx, dsn.FormatDSN(), meta)
			reconCheck(t, err)
			defer reconnected.Close()
			exact, found, err := reconnected.Receipt(ctx, id)
			reconCheck(t, err)
			if found != tc.committed {
				t.Fatalf("exact receipt after reconnect: found %v, want %v", found, tc.committed)
			}
			if !found {
				state, _, err := reconnected.Snapshot(ctx, reconstore.Scope{Members: batch.Delivery.Recipients})
				reconCheck(t, err)
				if len(state.Records) != 0 {
					t.Fatalf("pre-dispatch disconnect left %d partial rows", len(state.Records))
				}
				exact, err = reconnected.Apply(ctx, id, expect, delta)
				reconCheck(t, err)
			}
			repeated, err := reconnected.Apply(ctx, id, expect, delta)
			reconCheck(t, err)
			if exact != repeated || exact.ID != id || exact.Epoch != meta.Epoch || exact.Digest == otherReceipt.Digest {
				t.Fatalf("exact receipt %+v, redelivery receipt %+v, independent receipt %+v", exact, repeated, otherReceipt)
			}
			if tc.committed && exact.Sequence+1 != otherReceipt.Sequence || !tc.committed && otherReceipt.Sequence+1 != exact.Sequence {
				t.Fatalf("unexpected affected sequence %d and independent sequence %d", exact.Sequence, otherReceipt.Sequence)
			}
			members := append(batch.Delivery.Recipients, other.Delivery.Recipients...)
			snapshot, _, err := reconnected.Snapshot(ctx, reconstore.Scope{Members: members})
			reconCheck(t, err)
			for _, rec := range append(batch.Recipients, other.Recipients...) {
				if got := snapshot.Records[rec.Key()]; got != (reconstore.Row{Version: 1, Value: rec}) {
					t.Fatalf("recipient %s: got %+v, want version 1 and %+v", rec.Member.Member, got, rec)
				}
			}
			outbox := snapshot.Outbox()
			if len(snapshot.Records) != 6 || len(outbox) != 1 || outbox[effectKey.ID()].Payload != effect.Effect.Payload ||
				outbox[effectKey.ID()].State != assignment.EffectPending {
				t.Fatalf("after reconnect and redelivery: %d rows and %d effects, want 6 rows and one matching pending effect", len(snapshot.Records), len(outbox))
			}
			t.Logf("first apply: %v; exact receipt found before retry: %v; sequences: affected=%d independent=%d; after replay: 3 recipients, 1 effect", tc.want, found, exact.Sequence, otherReceipt.Sequence)
		})
	}
}

func reconNetworkFanout(meta reconstore.Metadata, root string, names ...string) reconstore.Fanout {
	batch := reconstore.Fanout{Delivery: reconstore.Delivery{Delivery: reconstore.DeliveryKey{
		Source:   assignment.SourceKey{Slack: assignment.SlackKey{Workspace: "workspace", Channel: "channel", RootTS: root, MessageTS: root}},
		Revision: assignment.Digest{1},
	}, Proof: assignment.Digest{2}}}
	for _, name := range names {
		member := assignment.MemberKey{Installation: meta.Installation, Member: name}
		batch.Delivery.Recipients = append(batch.Delivery.Recipients, member)
		batch.Recipients = append(batch.Recipients, reconstore.Recipient{Delivery: batch.Delivery.Delivery, Member: member, State: assignment.EventPending})
	}
	return batch
}

// Interrupt only the fixture client's SQL connection. The wrapped socket
// provides a deterministic cut at the COMMIT/OK boundary without a proxy or
// timing-based coordination with the server.
type reconNetworkCut struct {
	offline     atomic.Bool
	dropCommit  atomic.Bool
	swallowedOK atomic.Bool
}

func (c *reconNetworkCut) dial(ctx context.Context, address string) (net.Conn, error) {
	if c.offline.Load() {
		return nil, io.ErrClosedPipe
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	return &reconNetworkConn{Conn: conn, cut: c}, nil
}

type reconNetworkConn struct {
	net.Conn
	cut        *reconNetworkCut
	commitSent bool
}

func (c *reconNetworkConn) Write(p []byte) (int, error) {
	if c.cut.offline.Load() {
		_ = c.Close()
		return 0, io.ErrClosedPipe
	}
	n, err := c.Conn.Write(p)
	// The fixture DSN uses uncompressed, unencrypted MySQL protocol. The
	// packet contains a four-byte header and COM_QUERY (0x03) plus its SQL.
	if err == nil && n == len(p) && len(p) >= 5 && p[4] == 0x03 && string(p[5:]) == "COMMIT" {
		c.commitSent = c.cut.dropCommit.Swap(false)
	}
	return n, err
}

func (c *reconNetworkConn) Read(p []byte) (int, error) {
	if !c.commitSent {
		return c.Conn.Read(p)
	}
	c.commitSent = false
	// Read the packet header and result marker without passing either to the
	// client. MySQL's OK packet begins with 0x00 after its four-byte header.
	var response [5]byte
	_, err := io.ReadFull(c.Conn, response[:])
	c.cut.swallowedOK.Store(err == nil && response[4] == 0x00)
	c.cut.offline.Store(true)
	_ = c.Close()
	return 0, io.ErrUnexpectedEOF
}
