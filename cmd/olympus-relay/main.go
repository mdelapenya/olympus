package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/mdelapenya/olympus/internal/doltstore"
	"github.com/mdelapenya/olympus/internal/relay"
)

func main() {
	path := flag.String("config", "", "path to private JSON configuration")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *path); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, path string) error {
	srv, dsn, err := relay.Load(path)
	if err != nil {
		return errors.New("invalid relay configuration")
	}
	store, err := doltstore.Open(ctx, dsn)
	if err != nil {
		return errors.New("relay storage unavailable")
	}
	err = srv.Serve(ctx, store)
	if closeErr := store.Close(); err != nil || closeErr != nil {
		return errors.New("relay stopped with an error")
	}
	return nil
}
