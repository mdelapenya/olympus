package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/internal/factory"
	"github.com/mdelapenya/olympus/observatory"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	args := os.Args[1:]
	var code int
	if len(args) > 0 && args[0] == "factory" {
		code = factory.Run(ctx, args[1:], os.Stdin, os.Stdout, os.Stderr, factory.Deps{})
	} else {
		code = observatory.Run(ctx, args, os.Stdout, os.Stderr)
	}
	stop()
	os.Exit(code)
}
