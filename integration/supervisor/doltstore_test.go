package supervisor_test

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/doltstore"
	"github.com/mdelapenya/olympus/internal/wake"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dolt"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestDoltStore(t *testing.T) {
	ctx := t.Context()
	db, err := dolt.Run(ctx, "dolthub/dolt-sql-server:2.9.1@sha256:faab64857f646e482eb0fc3d17250f5ad99f3f4a59fdaccd39360bc734f0e610", dolt.WithDatabase("review"), dolt.WithUsername("fixture"), dolt.WithPassword("fixture"),
		tc.WithEnv(map[string]string{"DOLT_ROOT_HOST": "%"}), tc.WithWaitStrategy(wait.ForLog("Dolt init process done. Ready for connections.")),
		tc.WithHostConfigModifier(func(cfg *container.HostConfig) {
			loopback := []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			cfg.PortBindings = network.PortMap{network.MustParsePort("3306/tcp"): loopback, network.MustParsePort("33060/tcp"): loopback}
		}))
	tc.CleanupContainer(t, db)
	if err != nil {
		t.Fatal(err)
	}

	dsn := db.MustConnectionString(ctx)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	open := func() *doltstore.Store {
		s, err := doltstore.Open(ctx, dsn)
		check(err)
		return s
	}
	s := open()
	defer func() { check(s.Close()) }()
	page := func(host, after string, limit int, want int) ([]wake.Item, string) {
		t.Helper()
		items, next, err := s.Pending(ctx, host, after, limit)
		check(err)
		if len(items) != want {
			t.Fatalf("host %s got %v, want %d items", host, items, want)
		}
		return items, next
	}
	one := func(host string) wake.Item {
		t.Helper()
		items, _ := page(host, "", wake.PageSize, 1)
		return items[0]
	}

	original := wake.Delivery{
		Key:  wake.Key{Observer: "first", InstallationID: 1, RepositoryID: 2, Kind: wake.PR, Number: 3},
		GUID: "a", Hosts: []string{"alpha", "beta"}, Digest: [32]byte{0, 255, 1},
	}
	d := original
	// Fail the second INSERT and retry the entire fan-out after rollback.
	broken := d
	broken.Hosts = []string{"alpha", strings.Repeat("x", 49)}
	if err := s.Accept(ctx, broken); err == nil {
		t.Fatal("expected second destination to fail")
	}
	page("alpha", "", 1, 0)
	check(s.Accept(ctx, d))
	first := one("alpha")
	check(s.Close())
	check(db.Stop(ctx, nil))
	check(db.Start(ctx))
	// Published ports can change. Startup logs may belong to the previous
	// process, so wait for the new SQL endpoint before opening the store.
	dsn = db.MustConnectionString(ctx)
	admin, err := sql.Open("mysql", dsn)
	check(err)
	defer admin.Close()
	ready, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		err = admin.PingContext(ready)
		if err == nil {
			break
		}
		select {
		case <-ready.Done():
			t.Fatalf("Dolt restart: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	var version string
	check(admin.QueryRow("SELECT DOLT_VERSION()").Scan(&version))
	t.Log("Restarted Dolt", version)
	s = open()
	if first.Generation != 1 || first.Key != d.Key || first != one("alpha") || first != one("beta") || first.FirstPending.IsZero() {
		t.Fatal(first)
	}
	check(s.Accept(ctx, d))
	conflict := d
	conflict.Digest[0]++
	if !errors.Is(s.Accept(ctx, conflict), wake.ErrConflict) {
		t.Fatal("expected conflicting receipt")
	}
	if first != one("alpha") {
		t.Fatal("retry mutated pending item")
	}
	check(s.Ack(ctx, "alpha", []wake.Item{first}))
	check(s.Accept(ctx, d))
	page("alpha", "", 1, 0)
	if first != one("beta") {
		t.Fatal("ack removed another host's pending item")
	}

	d.GUID = "b"
	d.Digest = conflict.Digest
	check(s.Accept(ctx, d))
	second := one("beta")
	if second.Generation != 2 || second.FirstPending != first.FirstPending {
		t.Fatal(second)
	}
	d.GUID = "c"
	d.Digest = original.Digest
	results := make(chan error, 10)
	for range 8 {
		go func() { results <- s.Accept(ctx, d) }()
	}
	for range 2 {
		go func() { results <- s.Ack(ctx, "alpha", []wake.Item{first, second}) }()
	}
	for range 10 {
		check(<-results)
	}
	third := one("alpha")
	if third.Generation != 3 || one("beta").Generation != 3 {
		t.Fatal(third)
	}
	check(s.Prune(ctx, first.FirstPending))
	check(s.Accept(ctx, original))
	if third != one("alpha") {
		t.Fatal("pruned receipt on cutoff")
	}
	check(s.Prune(ctx, time.Now().Add(time.Hour)))
	if third != one("alpha") {
		t.Fatal("prune deleted dirty item")
	}
	check(s.Accept(ctx, d))
	if one("alpha").Generation != 4 {
		t.Fatal("pruned delivery did not advance sequence")
	}

	d.Hosts = []string{"gamma"}
	for _, n := range []int{20, 1, 3} {
		d.Number = n
		d.GUID = strconv.Itoa(n)
		check(s.Accept(ctx, d))
	}
	items, next := page("gamma", "", 2, 2)
	if next == "" || items[0].Number != 1 || items[1].Number != 3 {
		t.Fatal(items, next)
	}
	check(s.Ack(ctx, "gamma", items))
	items, next = page("gamma", next, 2, 1)
	if next != "" || items[0].Number != 20 {
		t.Fatal(items, next)
	}

	// Same GUID in a second observer must fan out independently.
	d.Observer = "second"
	d.Number = 1
	check(s.Accept(ctx, d))
	items, next = page("gamma", "", 1, 1)
	if items[0].Observer != "first" || next == "" {
		t.Fatal(items, next)
	}
	tail, end := page("gamma", next, 1, 1)
	if tail[0].Observer != "second" || end != "" {
		t.Fatal(tail, end)
	}
	wrong := tail[0]
	wrong.RepositoryID++
	check(s.Ack(ctx, "gamma", []wake.Item{wrong}))
	page("gamma", "", 2, 2)
	check(s.Ack(ctx, "gamma", tail))

	_, err = admin.Exec("UPDATE wake_counter SET generation=? WHERE singleton=1", int64(math.MaxInt64))
	check(err)
	d.GUID = "overflow"
	if err := s.Accept(ctx, d); err == nil {
		t.Fatal("sequence overflow accepted")
	}
	if one("gamma") != items[0] {
		t.Fatal("overflow mutated dirty item")
	}
}
