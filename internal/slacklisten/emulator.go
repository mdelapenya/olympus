//go:build slackintegration

package slacklisten

import (
	"context"
	"net/http"
	"net/url"
)

// EmulatorDependencies connects the integration suite to its disposable workspace.
// Run still validates the original Socket Mode ticket before calling dial.
func EmulatorDependencies(client *http.Client, host string) Dependencies {
	return Dependencies{
		client: client,
		dial: func(ctx context.Context, ticket string) (socket, error) {
			u, err := url.Parse(ticket)
			if err != nil {
				return nil, err
			}
			u.Scheme, u.Host = "ws", host
			return dial(ctx, u.String())
		},
	}
}
