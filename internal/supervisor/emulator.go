//go:build slackintegration

package supervisor

import (
	"context"
	"net/http"
)

// EmulatorRequests tests recovery independently of the Socket Mode cursor.
func EmulatorRequests(ctx context.Context, p Policy, token string, client *http.Client) (map[string]Receipt, error) {
	snap := Snapshot{Requests: map[string]Receipt{}, Posts: map[string]bool{}}
	s := service{Policy: p, reader: token, client: client}
	return snap.Requests, s.messages(ctx, snap, "")
}
