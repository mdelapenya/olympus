package sandboxinventory

import (
	"context"
	"errors"
	"net/http"

	sandbox "github.com/docker/sandbox-sdk/go"
)

type Binding struct {
	Env         string `json:"env"`
	Placeholder string `json:"placeholder"`
}

var ErrNoScopedList = errors.New("sandbox-scoped secret listing unavailable")

func Bindings(ctx context.Context, name, id string) ([]Binding, error) {
	if _, err := Target(ctx, name, id); err != nil {
		return nil, err
	}
	client, err := localClient()
	if err != nil {
		return nil, err
	}
	return bindings(ctx, client, id)
}

func bindings(ctx context.Context, client *sandbox.Client, id string) ([]Binding, error) {
	var result []Binding
	for secret, err := range client.Secrets.List(ctx, sandbox.ListSecretsOptions{SandboxID: id}) {
		if err != nil {
			// Some local daemons reject sandbox_id filters. Never widen the query.
			var api *sandbox.Error
			if errors.Is(err, sandbox.ErrNotSupported) || (errors.As(err, &api) && api.Method == http.MethodGet && api.Path == "/v0/secrets" && api.StatusCode == 400 && api.Code == sandbox.ErrorCodeInvalidArgument) {
				return nil, ErrNoScopedList
			}
			return nil, err
		}
		info := secret.Info()
		if info.SandboxID != id {
			return nil, errors.New("unexpected secret scope")
		}
		if info.Type == sandbox.SecretTypeCustom && info.Injection != nil {
			result = append(result, Binding{Env: info.Injection.EnvVar, Placeholder: info.Placeholder})
		}
	}
	return result, nil
}
