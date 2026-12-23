package sandboxinventory

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"

	sandbox "github.com/docker/sandbox-sdk/go"
)

// ErrNoProcesses means the backend declined process creation before execution.
// Never retry a failed attachment, exit status, or ambiguous transport failure.
var ErrNoProcesses = errors.New("backend cannot start SDK processes")

func Target(ctx context.Context, name, id string) (*sandbox.Sandbox, error) {
	client, err := localClient()
	if err != nil {
		return nil, err
	}
	h, err := client.Sandboxes.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if id == "" || h.ID() != id || h.DisplayName() != name || h.Status() != sandbox.SandboxStatusRunning {
		return nil, errors.New("sandbox identity or state changed")
	}
	return h, nil
}

func Run(ctx context.Context, name, id string, argv, env []string, input io.Reader, stdout, stderr io.Writer) error {
	h, err := Target(ctx, name, id)
	if err != nil {
		return err
	}
	cmd := h.Command(argv[0], argv[1:]...)
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, input, stdout, stderr
	return processError(id, cmd.Run(ctx))
}

func processError(id string, err error) error {
	var api *sandbox.Error
	if errors.As(err, &api) && api.Method == http.MethodPost && api.Path == "/v0/sandboxes/"+url.PathEscape(id)+"/processes" && api.StatusCode == 501 && api.Code == sandbox.ErrorCodeUnimplemented {
		return ErrNoProcesses
	}
	return err
}

// Interactive uses the kit's declared command only when the SDK can tie it
// to the installed revision. Never guess a command or resolve a floating tag.
func Interactive(ctx, attach context.Context, name, id string, env []string) error {
	h, err := Target(ctx, name, id)
	if err != nil {
		return err
	}
	kits, err := h.KitCommands(ctx)
	if err != nil {
		var api *sandbox.Error
		if errors.Is(err, sandbox.ErrNotSupported) || (errors.As(err, &api) && api.Path == "/v0/kits/resolve" && api.StatusCode == 400 && api.Code == sandbox.ErrorCodeInvalidArgument) {
			return ErrNoProcesses
		}
		return err
	}
	cmd := kits.Interactive()
	if len(cmd.Args) == 0 {
		return ErrNoProcesses
	}
	cmd.Env = env
	cmd.Console = sandbox.CurrentConsole()
	if err := ctx.Err(); err != nil {
		return err
	}
	return processError(id, cmd.Run(attach))
}
