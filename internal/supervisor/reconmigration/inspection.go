package reconmigration

import (
	"context"
	"io/fs"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// InspectionVersion identifies the compatible rollback reader's API.
const InspectionVersion = 1

// LegacyFile is an exact private source file from the frozen snapshot.
type LegacyFile struct {
	Source
	Mode    fs.FileMode
	Version int
	Digest  assignment.Digest
	Data    []byte
}

// LegacyFiles exposes the matching original bytes for offline inspection. Any
// restore still requires Rollback under the drained selector's maintenance lock.
func (p Prepared) LegacyFiles(snapshot []byte) ([]LegacyFile, error) {
	image, source, err := openSnapshot(snapshot)
	if err != nil || source != p.source {
		return nil, ErrSnapshot
	}
	files := make([]LegacyFile, 0, len(image.Files))
	for _, file := range image.Files {
		files = append(files, LegacyFile{file.Source, fs.FileMode(file.Mode), file.Version, file.Digest, file.Data})
	}
	return files, nil
}

// InspectionStore contains only read operations. The underlying Store must be
// opened against the exact durable selector using reconstore.Open.
type InspectionStore interface {
	Snapshot(context.Context, reconstore.Scope) (reconstore.State, reconstore.VersionSet, error)
	Receipt(context.Context, reconstore.ChangeID) (reconstore.CommitReceipt, bool, error)
	Export(context.Context) ([]byte, error)
}

type Inspection struct {
	store    InspectionStore
	metadata reconstore.Metadata
}

func OpenInspection(ctx context.Context, selected reconstore.Metadata, store InspectionStore) (Inspection, error) {
	if store == nil || selected.Schema != reconstore.SchemaVersion || !validInstallation(selected.Installation) ||
		selected.Epoch == 0 || selected.Manifest == (assignment.Digest{}) {
		return Inspection{}, ErrSnapshot
	}
	reader := Inspection{store, selected}
	if _, _, err := reader.Snapshot(ctx, reconstore.Scope{}); err != nil {
		return Inspection{}, err
	}
	return reader, nil
}

func (r Inspection) Snapshot(ctx context.Context, scope reconstore.Scope) (reconstore.State, reconstore.VersionSet, error) {
	if r.store == nil {
		return reconstore.State{}, reconstore.VersionSet{}, ErrSnapshot
	}
	state, versions, err := r.store.Snapshot(ctx, scope)
	if err != nil {
		return reconstore.State{}, reconstore.VersionSet{}, err
	}
	if state.Metadata != r.metadata || versions.Epoch != r.metadata.Epoch {
		return reconstore.State{}, reconstore.VersionSet{}, reconstore.ErrSchema
	}
	return state, versions, nil
}

func (r Inspection) Receipt(ctx context.Context, id reconstore.ChangeID) (reconstore.CommitReceipt, bool, error) {
	if r.store == nil {
		return reconstore.CommitReceipt{}, false, ErrSnapshot
	}
	receipt, ok, err := r.store.Receipt(ctx, id)
	if err == nil && ok && (receipt.ID != id || receipt.Epoch != r.metadata.Epoch) {
		return reconstore.CommitReceipt{}, false, reconstore.ErrSchema
	}
	return receipt, ok, err
}

// Export returns the exact selected store's private S7 archive of durable
// state and receipts. The selected store remains authoritative.
func (r Inspection) Export(ctx context.Context) ([]byte, error) {
	if r.store == nil {
		return nil, ErrSnapshot
	}
	return r.store.Export(ctx)
}

type RollbackMode string

const (
	LegacyRestore RollbackMode = "legacy-restore"
	DeliveryOnly  RollbackMode = "delivery-only"
)

// Rollback determines whether a matching frozen legacy snapshot is eligible
// for restoration. The caller must hold the root maintenance lock, drain
// writers and check the durable selector. Dirty means writes were enabled or
// continuity could not be established. Any advanced store stays authoritative.
func (p Prepared) Rollback(ctx context.Context, reader Inspection, dirty bool, legacySnapshot []byte) (RollbackMode, error) {
	if reader.store == nil || len(p.archive) == 0 || reader.metadata != p.metadata {
		return DeliveryOnly, ErrSnapshot
	}
	if dirty {
		return DeliveryOnly, nil
	}
	_, source, err := openSnapshot(legacySnapshot)
	if err != nil || source != p.source {
		return DeliveryOnly, ErrSnapshot
	}
	if err := p.verify(ctx, reader); err != nil {
		return DeliveryOnly, err
	}
	return LegacyRestore, nil
}
