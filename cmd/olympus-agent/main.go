package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/internal/teamcontext"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "team":
			return teamcontext.RunTeam(ctx, "olympus-agent", args[1:], os.Stdout, os.Stderr, teamcontext.Dependencies{})
		case "team-context":
			return teamcontext.RunTeam(ctx, "olympus-agent", append([]string{"context"}, args[1:]...), os.Stdout, os.Stderr, teamcontext.Dependencies{})
		}
	}
	fmt.Fprintln(os.Stderr, "usage: olympus-agent team context EXTENSION-DIR ROLE [MEMBER]")
	return 1
}
