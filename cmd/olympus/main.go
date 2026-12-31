package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"

	"github.com/mdelapenya/olympus/internal/factory"
	"github.com/mdelapenya/olympus/internal/slacklisten"
	"github.com/mdelapenya/olympus/internal/slackpost"
	"github.com/mdelapenya/olympus/internal/supervisor"
	"github.com/mdelapenya/olympus/internal/teamcontext"
	"github.com/mdelapenya/olympus/internal/teamwatch"
	"github.com/mdelapenya/olympus/observatory"
)

func main() {
	termination, stopTermination := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	ctx, stop := signal.NotifyContext(termination, os.Interrupt)
	code := dispatch(ctx, termination, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, factory.Deps{})
	stop()
	stopTermination()
	os.Exit(code)
}

func dispatch(ctx, termination context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, deps factory.Deps) int {
	deps.AttachContext = termination
	var code int
	if len(args) > 0 && args[0] == "lan" {
		code = supervisor.LAN(ctx, args[1:], stdout, stderr)
	} else if len(args) > 0 && args[0] == "daemon" {
		code = supervisor.Daemon(ctx, args[1:], stderr)
	} else if len(args) > 0 && args[0] == "ping" {
		code = slackpost.Ping(ctx, args[1:], stdout, stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
	} else if len(args) > 1 && args[0] == "slack" && args[1] == "listen" {
		code = slacklisten.Run(ctx, args[2:], stdout, stderr, slacklisten.Dependencies{})
	} else if len(args) > 1 && args[0] == "slack" && args[1] == "post" {
		code = slackpost.Run(ctx, args[2:], stdin, stdout, stderr, slackpost.Dependencies{Token: os.Getenv("SLACK_BOT_TOKEN")})
	} else if len(args) > 1 && args[0] == "team" && args[1] == "supervise" {
		code = supervisor.Run(ctx, args[2:], stdout, stderr)
	} else if len(args) > 1 && args[0] == "team" && args[1] == "watch" {
		code = teamwatch.Run(ctx, args[2:], stdout, stderr, teamwatch.Dependencies{})
	} else if len(args) > 0 && args[0] == "team" {
		code = teamcontext.RunTeam(ctx, "olympus", args[1:], stdout, stderr, teamcontext.Dependencies{})
	} else if len(args) > 0 && args[0] == "manifest" {
		code = factory.RunManifest(args[1:], stdout, stderr)
	} else if len(args) > 0 && args[0] == "factory-github-provider" {
		code = factory.RunGitHubProvider(ctx, args[1:], stdout, stderr)
	} else if len(args) > 0 && args[0] == "factory" {
		// During attach, the terminal delivers Ctrl+C directly to the foreground child.
		code = factory.Run(ctx, args[1:], stdin, stdout, stderr, deps)
	} else if len(args) > 0 && args[0] == "serve" {
		if len(args) != 2 || args[1] != "--help" && args[1] != "-h" {
			root, err := observatory.ServeTeamRoot(args[1:])
			if err == nil && root != "" {
				_, err = factory.CanonicalTeamRoot(ctx, root, deps)
			}
			if err != nil {
				fmt.Fprintln(stderr, "olympus: "+strings.Map(func(r rune) rune {
					if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
						return ' '
					}
					return r
				}, err.Error()))
				return 1
			}
		}
		code = observatory.Run(ctx, args, stdout, stderr)
	} else if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" || args[0] == "doctor" || args[0] == "init" || args[0] == "agent" || args[0] == "sandbox" || args[0] == "github" {
		code = factory.RunCanonical(ctx, args, stdin, stdout, stderr, deps)
	} else {
		code = observatory.Run(ctx, args, stdout, stderr)
	}
	return code
}
