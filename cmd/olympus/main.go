package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/internal/factory"
	"github.com/mdelapenya/olympus/internal/slacklisten"
	"github.com/mdelapenya/olympus/internal/slackpost"
	"github.com/mdelapenya/olympus/internal/teamcontext"
	"github.com/mdelapenya/olympus/internal/teamwatch"
	"github.com/mdelapenya/olympus/observatory"
)

func main() {
	termination, stopTermination := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	ctx, stop := signal.NotifyContext(termination, os.Interrupt)
	args := os.Args[1:]
	var code int
	if len(args) > 1 && args[0] == "slack" && args[1] == "listen" {
		code = slacklisten.Run(ctx, args[2:], os.Stdout, os.Stderr, slacklisten.Dependencies{})
	} else if len(args) > 1 && args[0] == "slack" && args[1] == "post" {
		code = slackpost.Run(ctx, args[2:], os.Stdin, os.Stdout, os.Stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
	} else if len(args) > 1 && args[0] == "team" && args[1] == "watch" {
		code = teamwatch.Run(ctx, args[2:], os.Stdout, os.Stderr, teamwatch.Dependencies{})
	} else if len(args) > 0 && args[0] == "team" {
		code = teamcontext.RunTeam(ctx, "olympus", args[1:], os.Stdout, os.Stderr, teamcontext.Dependencies{})
	} else if len(args) > 0 && args[0] == "manifest" {
		code = factory.RunManifest(args[1:], os.Stdout, os.Stderr)
	} else if len(args) > 0 && args[0] == "factory-github-provider" {
		code = factory.RunGitHubProvider(ctx, args[1:], os.Stdout, os.Stderr)
	} else if len(args) > 0 && args[0] == "factory" {
		// During attach, the terminal delivers Ctrl+C directly to the foreground child.
		code = factory.Run(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr, factory.Deps{AttachContext: termination})
	} else {
		code = observatory.Run(ctx, args, os.Stdout, os.Stderr)
	}
	stop()
	stopTermination()
	os.Exit(code)
}
