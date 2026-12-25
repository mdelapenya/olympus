// The offline adoption fixture intentionally runs synthetic git and sbx
// executables on PATH. This adapter is never linked into the production CLI.
package main

import (
	"context"
	"os"
	"os/exec"

	"github.com/mdelapenya/olympus/internal/factory"
)

func main() {
	ctx := context.Background()
	deps := factory.Deps{Runner: factory.RunnerFunc(func(ctx context.Context, program string, args []string, opts factory.ExecOptions) ([]byte, error) {
		cmd := exec.CommandContext(ctx, program, args...)
		cmd.Dir, cmd.Env, cmd.Stdin = opts.Dir, opts.Env, opts.Stdin
		return cmd.Output()
	})}
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "factory" {
		os.Exit(factory.Run(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr, deps))
	}
	os.Exit(factory.RunCanonical(ctx, args, os.Stdin, os.Stdout, os.Stderr, deps))
}
