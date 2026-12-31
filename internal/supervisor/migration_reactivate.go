package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/supervisor/reconmigration"
)

// The caller holds root maintenance ownership and drained member locks. The
// operator's private export must still equal the exact selected authority.
func activateDirtyRuntime(ctx context.Context, root string, selector runtimeSelector, groups map[string]*channelGroup, out io.Writer) error {
	var expected json.RawMessage
	if readPrivate(filepath.Join(root, "reconciliation-export.json"), &expected) != nil {
		return reconmigration.ErrSnapshot
	}
	var cfg runtimeConfig
	if readPrivate(filepath.Join(root, "reconciliation-config.json"), &cfg) != nil {
		return invalid
	}
	store, err := openRuntimeStore(ctx, root, runtimeSQLFile(selector), selector.Metadata)
	if err != nil {
		return err
	}
	defer store.Close()
	rt, err := newSelectedRuntime(root, selector, cfg, groups, store)
	if err != nil {
		return err
	}
	hub, err := rt.loadRelayInbox()
	if err != nil {
		return err
	}
	if hub != nil {
		defer hub.client.CloseIdleConnections()
	}
	current, err := store.Export(ctx)
	if err != nil {
		return errors.Join(reconmigration.ErrStage, err)
	}
	if !bytes.Equal(expected, current) {
		return reconmigration.ErrSnapshot
	}
	// The selected runtime already drains pending retirement and recovers
	// uncertain attempts before executing further work for each member.
	selector.Mode = "active"
	if err := privatejson.WriteDurable(filepath.Join(root, selectorFile), selector, 0600); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(selector.Mode)
}
