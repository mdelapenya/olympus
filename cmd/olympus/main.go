package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/observatory"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := observatory.Run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
