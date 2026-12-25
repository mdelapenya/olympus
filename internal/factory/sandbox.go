package factory

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/mdelapenya/olympus/internal/sandboxinventory"
)

// The injected runner supplies synthetic inventory and guest responses in
// offline tests. Production inventory always comes from the local daemon.
func (s Service) listSandboxes(ctx context.Context, canonical bool) ([]byte, error) {
	if s.Runner != nil {
		args := []string{"ls", "--format", "json"}
		if canonical {
			args = []string{"ls", "--json"}
		}
		return s.runSandbox(ctx, "sbx ls failed. Install or repair sbx, then retry discovery.", args...)
	}
	ctx, cancel := context.WithTimeout(ctx, 240*time.Second)
	defer cancel()
	rows, err := sandboxinventory.List(ctx)
	if err != nil {
		return nil, errors.New("Could not read the local sandbox inventory. Check the Docker sandbox daemon.")
	}
	return json.Marshal(rows)
}

func cliEnv(env []string) []string {
	var flags []string
	for _, v := range env {
		flags = append(flags, "--env", v)
	}
	return flags
}

func (s Service) guest(ctx context.Context, name, id, failure string, env []string, argv ...string) ([]byte, error) {
	if s.Runner == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 240*time.Second)
		defer cancel()
		var out, stderr capture
		err := sandboxinventory.Run(ctx, name, id, argv, env, nil, &out, &stderr)
		if err == nil && !out.overflow && !stderr.overflow {
			return out.data, nil
		}
		if !errors.Is(err, sandboxinventory.ErrNoProcesses) || ctx.Err() != nil {
			return nil, errors.New(failure)
		}
		if err := s.verifySandboxID(ctx, name, id); err != nil {
			return nil, err
		}
	}
	args := append([]string{"exec"}, cliEnv(env)...)
	args = append(args, name, "--")
	return s.runSandbox(ctx, failure, append(args, argv...)...)
}
