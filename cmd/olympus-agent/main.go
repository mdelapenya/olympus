package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/internal/automation"
	"github.com/mdelapenya/olympus/internal/slacklisten"
	"github.com/mdelapenya/olympus/internal/slackpost"
	"github.com/mdelapenya/olympus/internal/supervisor"
	"github.com/mdelapenya/olympus/internal/teamcontext"
	"github.com/mdelapenya/olympus/internal/teamlan"
	"github.com/mdelapenya/olympus/internal/teamwatch"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:]))
}

func run(ctx context.Context, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "t3-tunnel":
			if len(args) != 2 || teamlan.ServeTunnel(ctx, args[1], os.Stdin, os.Stdout) != nil {
				return 1
			}
			return 0
		case "t3-stream":
			if len(args) != 2 || teamlan.Stream(ctx, args[1], os.Stdin, os.Stdout) != nil {
				return 1
			}
			return 0
		case "review-api":
			if len(args) != 3 || supervisor.ReviewAPI(ctx, args[1], args[2], os.Getenv("GH_TOKEN"), os.Getenv("SLACK_BOT_TOKEN"), os.Stdin, os.Stdout) != nil {
				return 1
			}
			return 0
		case "assignment-worker":
			if len(args) != 1 {
				return 2
			}
			if err := supervisor.AssignmentGuest(ctx, os.Stdin, os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		case "worker-status":
			if len(args) != 2 || supervisor.RuntimeStatus(ctx, args[1], os.Stdout) != nil {
				return 1
			}
			return 0
		case "author-worker":
			if len(args) != 1 || supervisor.AuthorGuest(ctx, os.Stdin, os.Stdout) != nil {
				return 1
			}
			return 0
		case "review-worker":
			if len(args) != 1 || supervisor.Guest(ctx, os.Stdin, os.Stdout) != nil {
				return 1
			}
			return 0
		case "automation":
			return automation.Run(ctx, args[1:])
		case "ping":
			return slackpost.Ping(ctx, args[1:], os.Stdout, os.Stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
		case "slack-post":
			return slackpost.Run(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
		case "slack-listen":
			return slacklisten.Run(ctx, args[1:], os.Stdout, os.Stderr, slacklisten.Dependencies{})
		case "slack":
			if len(args) > 1 && args[1] == "listen" {
				return slacklisten.Run(ctx, args[2:], os.Stdout, os.Stderr, slacklisten.Dependencies{})
			}
			if len(args) > 1 && args[1] == "post" {
				return slackpost.Run(ctx, args[2:], os.Stdin, os.Stdout, os.Stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
			}
		case "team-watch":
			return teamwatch.Run(ctx, args[1:], os.Stdout, os.Stderr, teamwatch.Dependencies{})
		case "team":
			if len(args) > 1 && args[1] == "watch" {
				return teamwatch.Run(ctx, args[2:], os.Stdout, os.Stderr, teamwatch.Dependencies{})
			}
			return teamcontext.RunTeam(ctx, "olympus-agent", args[1:], os.Stdout, os.Stderr, teamcontext.Dependencies{})
		case "team-context":
			return teamcontext.RunTeam(ctx, "olympus-agent", append([]string{"context"}, args[1:]...), os.Stdout, os.Stderr, teamcontext.Dependencies{})
		}
	}
	fmt.Fprintln(os.Stderr, "usage: olympus-agent team context EXTENSION-DIR ROLE [MEMBER]")
	return 1
}
