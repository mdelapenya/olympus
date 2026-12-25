// Package sandboxinventory reads the local Docker sandbox daemon directly.
package sandboxinventory

import (
	"context"
	"sync"

	sandbox "github.com/docker/sandbox-sdk/go"
)

type Box struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Status string `json:"status"`
}

// Share the local connection pool, never the inventory. Identity checks need
// a fresh list even within a single probe.
var localClient = sync.OnceValues(func() (*sandbox.Client, error) {
	return sandbox.NewLocalClient()
})

func List(ctx context.Context) ([]Box, error) {
	client, err := localClient()
	if err != nil {
		return nil, err
	}
	return list(ctx, client)
}

func list(ctx context.Context, client *sandbox.Client) ([]Box, error) {
	boxes := make([]Box, 0)
	for handle, err := range client.Sandboxes.List(ctx, sandbox.ListSandboxesOptions{}) {
		if err != nil {
			return nil, err
		}
		info := handle.Info()
		boxes = append(boxes, Box{Name: info.DisplayName, ID: info.ID, Status: string(info.Status)})
	}
	return boxes, nil
}
