package supervisor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// Emergency pause uses the existing local authorization gate. Clearing it
// requires positively available typed authority, with the daemon drained.
func resumeRuntimeMember(ctx context.Context, root, dir, op string) error {
	lock, err := lockRuntimeRoot(root)
	if err != nil {
		return err
	}
	defer lock.Close()
	selector, found, err := readRuntimeSelector(root)
	if err != nil || !found || !selector.Dirty || selector.Mode == "shadow" {
		return errSelected
	}
	store, err := openRuntimeStore(ctx, root, runtimeSQLFile(selector), selector.Metadata)
	if err != nil {
		return err
	}
	defer store.Close()
	handle := filepath.Base(dir)
	var roster []string
	if !name.MatchString(handle) || readPrivate(filepath.Join(root, "daemon.json"), &roster) != nil || !slices.Contains(roster, handle) {
		return invalid
	}
	actual, err := filepath.EvalSymlinks(dir)
	if err != nil || actual != filepath.Join(root, handle) {
		return invalid
	}
	targets := []string{"paused", "drain"}
	switch op {
	case "resume-author":
		targets = []string{"pause-author"}
	case "resume-reviewer":
		targets = []string{"pause-reviewer"}
	}
	gate, err := authorizationGate(ctx, dir)
	if err != nil {
		return err
	}
	defer gate.Close()
	ctx, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	member := assignment.MemberKey{Installation: selector.Metadata.Installation, Member: handle}
	record := reconstore.Member{Member: member}
	scope := reconstore.Scope{Members: []assignment.MemberKey{member}, Records: []reconstore.RecordKey{record.Key()}}
	state, versions, err := store.Snapshot(ctx, scope)
	if err != nil {
		return errStore
	}
	row := state.Records[record.Key()]
	if current, ok := row.Value.(reconstore.Member); ok {
		record = current
	}
	stillPaused := false
	for _, key := range []string{"paused", "drain", "pause-author", "pause-reviewer"} {
		if _, err := os.Lstat(filepath.Join(dir, key)); !os.IsNotExist(err) && !slices.Contains(targets, key) {
			stillPaused = true
		}
	}
	change := reconciliationDigest("operator-control", handle, op, fmt.Sprint(row.Version), fmt.Sprint(selector.Metadata.Epoch))
	if record.Paused && !stillPaused {
		record.Paused = stillPaused
		record.Evidence = change
		owner := reconciliationOwner{writer: store, epoch: selector.Metadata.Epoch}
		if err := owner.write(ctx, change, reconstore.Expect{VersionSet: versions},
			reconstore.Delta{Records: []reconstore.Row{{Value: record, Version: row.Version + 1}}}); err != nil {
			return errStore
		}
	}
	for _, path := range targets {
		if err := os.Remove(filepath.Join(dir, path)); err != nil && !os.IsNotExist(err) {
			return invalid
		}
	}
	return syncRuntimeRoot(dir)
}
