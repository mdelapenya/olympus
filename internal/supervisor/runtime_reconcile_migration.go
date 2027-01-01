package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"golang.org/x/sys/unix"
)

const frozenSourceFile = "reconciliation-legacy-snapshot.json"

type runtimeMigrationSpec struct {
	Installation string
	Epoch        uint64
	Inventory    reconmigration.Inventory
}

func runtimeCommand(ctx context.Context, op, root string, out io.Writer) error {
	switch op {
	case "reconcile-status", "reconcile-report", "reconcile-export":
		return inspectRuntime(ctx, op, root, out)
	}
	lock, err := lockRuntimeRoot(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	actual, err := filepath.EvalSymlinks(root)
	if err != nil {
		return invalid
	}
	if selected, found, err := selectedRoot(actual); err != nil || found && selected != actual {
		return errors.Join(errSelected, err)
	}
	s, selected, err := readRuntimeSelector(root)
	if err != nil {
		return err
	}
	switch op {
	case "reconcile-stage", "reconcile-stage-shadow", "reconcile-select", "reconcile-select-shadow":
		if selected {
			return errSelected
		}
	case "reconcile-activate":
		if !selected || s.Mode != "delivery-only" {
			return errSelected
		}
	case "reconcile-resolve-launch":
		if !selected || !s.Dirty || s.Mode == "shadow" {
			return errSelected
		}
		return resolveRuntimeLaunch(ctx, actual, s, out)
	case "reconcile-delivery-only":
		if !selected || s.Mode == "shadow" {
			return errSelected
		}
		s.Mode = "delivery-only"
		return privatejson.WriteDurable(filepath.Join(root, selectorFile), s, 0600)
	case "reconcile-rollback-check", "reconcile-restore-legacy":
		if !selected {
			return invalid
		}
		if s.Dirty {
			return json.NewEncoder(out).Encode(reconmigration.DeliveryOnly)
		}
	default:
		return invalid
	}

	groups, err := loadGroups(root)
	if err != nil {
		return err
	}
	release, err := drainMigrationMembers(groups)
	if err != nil {
		return err
	}
	defer release()
	if op == "reconcile-activate" && s.Dirty {
		return activateDirtyRuntime(ctx, root, s, groups, out)
	}
	current, prepared, err := prepareRuntimeMigration(root, groups)
	if err != nil {
		return err
	}
	mode := "delivery-only"
	if strings.HasSuffix(op, "-shadow") {
		mode = "shadow"
	}
	next := runtimeSelector{Version: 1, Backend: "dolt", Mode: mode, Metadata: prepared.Metadata()}
	if selected && prepared.Metadata() != s.Metadata {
		return reconmigration.ErrSnapshot
	}
	if strings.HasPrefix(op, "reconcile-stage") {
		if err := freezeSource(root, current); err != nil {
			return err
		}
		dsn, err := privateDSN(root, runtimeSQLFile(next))
		if err != nil {
			return err
		}
		store, err := reconstore.Initialize(ctx, dsn, next.Metadata)
		if err != nil {
			return errStore
		}
		defer store.Close()
		if err = prepared.Stage(ctx, store); err != nil {
			return reconmigration.ErrStage
		}
		return json.NewEncoder(out).Encode(prepared.Report())
	}
	var frozen json.RawMessage
	if readPrivate(filepath.Join(root, frozenSourceFile), &frozen) != nil || !bytes.Equal(frozen, current) {
		return reconmigration.ErrSnapshot
	}
	if selected {
		next = s
	}
	var cfg runtimeConfig
	if readPrivate(filepath.Join(root, "reconciliation-config.json"), &cfg) != nil {
		return invalid
	}
	store, err := openRuntimeStore(ctx, root, runtimeSQLFile(next), next.Metadata)
	if err != nil {
		return err
	}
	defer store.Close()
	reader, err := reconmigration.OpenInspection(ctx, next.Metadata, store)
	if err != nil {
		return errStore
	}
	rollback, err := prepared.Rollback(ctx, reader, next.Dirty, frozen)
	if err != nil || rollback != reconmigration.LegacyRestore {
		return errors.Join(reconmigration.ErrStage, err)
	}
	switch op {
	case "reconcile-rollback-check":
		return json.NewEncoder(out).Encode(rollback)
	case "reconcile-restore-legacy":
		// Exact recapture already proved the original files survived. Removing
		// the clean selector re-enables precisely that frozen legacy state.
		if err := os.Remove(filepath.Join(root, selectorFile)); err != nil {
			return err
		}
		return syncRuntimeRoot(root)
	}
	rt, err := newSelectedRuntime(root, next, cfg, groups, store)
	if err != nil {
		return err
	}
	if op == "reconcile-activate" {
		report := prepared.Report()
		if report.Counts.Quarantines > 0 || report.Counts.UncertainWrites > 0 {
			return reconmigration.ErrStage
		}
		if report.Counts.RelayHints > 0 {
			// Check the frozen obligations against current route and reader
			// pins. The dirty selector fences rollback before startup copies
			// them to SQL. No selected consumer runs until that copy commits.
			hub, err := rt.loadRelayInbox()
			if err != nil || hub == nil {
				return errors.Join(reconmigration.ErrStage, err)
			}
			defer hub.client.CloseIdleConnections()
			if len(hub.state.Pending) != report.Counts.RelayHints {
				return reconmigration.ErrStage
			}
			for _, work := range hub.state.Pending {
				if !hub.authorized(work) {
					return reconmigration.ErrStage
				}
			}
		}
		next.Mode, next.Dirty = "active", true
	}
	if next.Mode == "shadow" {
		next.Dirty = true
	}
	if err := privatejson.WriteDurable(filepath.Join(root, selectorFile), next, 0600); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(prepared.Report())
}

func freezeSource(root string, current []byte) error {
	path := filepath.Join(root, frozenSourceFile)
	var frozen json.RawMessage
	if err := readPrivate(path, &frozen); os.IsNotExist(err) {
		return privatejson.WriteDurable(path, json.RawMessage(current), 0600)
	} else if err != nil || !bytes.Equal(frozen, current) {
		return reconmigration.ErrSnapshot
	}
	return nil
}

func syncRuntimeRoot(root string) error {
	f, err := os.Open(root)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func prepareRuntimeMigration(root string, groups map[string]*channelGroup) ([]byte, reconmigration.Prepared, error) {
	var spec runtimeMigrationSpec
	var prepared reconmigration.Prepared
	if readPrivate(filepath.Join(root, "reconciliation-migration.json"), &spec) != nil || !name.MatchString(spec.Installation) || spec.Epoch == 0 {
		return nil, prepared, invalid
	}
	sources, err := migrationSources(root, groups)
	if err != nil {
		return nil, prepared, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, prepared, err
	}
	defer dir.Close()
	image, err := reconmigration.Capture(dir, spec.Installation, spec.Epoch, sources)
	if err != nil {
		return nil, prepared, err
	}
	prepared, err = reconmigration.Prepare(image, spec.Inventory)
	return image, prepared, err
}

func migrationSources(root string, groups map[string]*channelGroup) ([]reconmigration.Source, error) {
	var sources []reconmigration.Source
	add := func(base, member string, accept func(string) bool) error {
		entries, err := os.ReadDir(filepath.Join(root, base))
		if os.IsNotExist(err) && base != "." {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if accept(entry.Name()) {
				sources = append(sources, reconmigration.Source{Path: filepath.Join(base, entry.Name()), Member: member})
			}
		}
		return nil
	}
	if err := add(".", "", func(file string) bool {
		return file == "daemon.json" || file == "github-inbox.json" || file == "github-wake.json" ||
			strings.HasPrefix(file, "channel-") && strings.HasSuffix(file, ".json")
	}); err != nil {
		return nil, err
	}
	files := []string{"policy.json", "mentions.json", "journal.json", "review-sessions.json", "review-repositories.json",
		"session-ticket.json", "session.json", "assignment.json", "author-handoff.json", "dispatch.json", "retry.json", "slack-retry.json",
		"paused", "pause-author", "pause-reviewer", "drain"}
	for _, g := range groups {
		for _, f := range g.members {
			handle := f.policy.Handle
			if err := add(handle, handle, func(file string) bool {
				return slices.Contains(files, file) || strings.HasPrefix(file, "turn-") && strings.HasSuffix(file, ".json")
			}); err != nil {
				return nil, err
			}
			for _, nested := range []string{"sessions", "implementations"} {
				base := filepath.Join(handle, nested)
				if err := add(base, handle, func(file string) bool { return strings.HasSuffix(file, ".json") }); err != nil {
					return nil, err
				}
			}
		}
	}
	return sources, nil
}

func cutoverLock(dir string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "reconciliation-cutover.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		f.Close()
		return nil, invalid
	}
	flag := unix.LOCK_SH
	if exclusive {
		flag = unix.LOCK_EX
	}
	if err := unix.Flock(int(f.Fd()), flag|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("member cutover lock unavailable")
	}
	return f, nil
}

func drainMigrationMembers(groups map[string]*channelGroup) (func(), error) {
	var locks []*os.File
	release := func() {
		for _, l := range locks {
			l.Close()
		}
	}
	for _, g := range groups {
		for _, f := range g.members {
			legacy, err := cutoverLock(f.dir, true)
			if err != nil {
				release()
				return nil, err
			}
			locks = append(locks, legacy)
			session, err := sessionLock(f.dir)
			if err != nil {
				release()
				return nil, err
			}
			locks = append(locks, session)
		}
	}
	return release, nil
}
