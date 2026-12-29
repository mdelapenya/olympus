// Package wake defines the relay's durable store and consumer protocol.
package wake

import (
	"context"
	"errors"
	"time"
)

const (
	Version  = 1
	PageSize = 100
	Issue    = "issue"
	PR       = "pr"
)

type Key struct {
	Observer       string `json:"observer"`
	InstallationID int64  `json:"installation_id"`
	RepositoryID   int64  `json:"repository_id"`
	Kind           string `json:"kind"`
	Number         int    `json:"number"`
}

type Item struct {
	Key
	Generation   int64     `json:"generation"`
	FirstPending time.Time `json:"first_pending"`
}

type Batch struct {
	Version int    `json:"version"`
	Epoch   string `json:"epoch"`
	Items   []Item `json:"items"`
	Next    string `json:"next"`
}

// Delivery is local to ingress and storage. Only Batch crosses the consumer API.
type Delivery struct {
	Key
	GUID   string   `json:"guid"`
	Digest [32]byte `json:"digest"`
	Hosts  []string `json:"hosts"`
}

var ErrConflict = errors.New("delivery conflict")

type Store interface {
	Accept(context.Context, Delivery) error
	Pending(ctx context.Context, host string, after string, limit int) (items []Item, next string, err error)
	Ack(ctx context.Context, host string, items []Item) error
	Prune(ctx context.Context, before time.Time) error
	Close() error
}
