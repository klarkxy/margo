package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/service"
	"github.com/klarkxy/margo/internal/store"
)

func runServe(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: margo serve")
		return 2
	}
	cache, err := store.CacheDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	lock := flock.New(filepath.Join(state, "serve.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if !locked {
		fmt.Fprintln(os.Stderr, "margo serve is already running")
		return 1
	}
	defer lock.Unlock()
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	github, err := gh.NewClient(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	svc := service.New(service.Options{DB: db, GitHub: github, LoadConfig: store.LoadConfig, Review: nil, Logf: func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, time.Now().Format("2006-01-02 15:04:05")+" "+format+"\n", args...)
	}})
	handler := api.NewServer(db, github, store.LoadConfig)
	addr, stopServer, err := api.Listen(ctx, handler, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer stopServer()
	fmt.Fprintf(os.Stderr, "Margo service listening on %s\n", addr)
	if err := svc.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
