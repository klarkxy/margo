package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/serve"
)

func runServe(args []string) int {
	if len(args) == 1 && args[0] == "status" {
		return runServeStatus(context.Background(), os.Stdout, os.Stderr)
	}
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: margo serve [status]")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve.Run(ctx, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	return 0
}

func runServeStatus(ctx context.Context, stdout, stderr io.Writer) int {
	client, err := api.DiscoverContext(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	status, err := client.Status(ctx)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitCode(err)
	}
	build := status.Version
	if build == "" {
		build = "unknown"
	}
	fmt.Fprintf(stdout, "Service build: %s\n", build)
	if status.SchemaVersion > 0 {
		fmt.Fprintf(stdout, "Database schema: %d\n", status.SchemaVersion)
	} else {
		fmt.Fprintln(stdout, "Database schema: unknown")
	}
	switch status.Compatibility() {
	case api.ServiceSchemaOlder:
		fmt.Fprintln(stderr, "The service schema is older than this CLI expects. Back up the database before restarting with the updated CLI.")
	case api.ServiceSchemaNewer:
		fmt.Fprintln(stderr, "The service schema is newer than this CLI supports. Update the CLI to match the service.")
	case api.ServiceBuildMismatch:
		fmt.Fprintln(stderr, "The running service build differs from this CLI. If you just upgraded, restart the service with the updated CLI.")
	}
	return 0
}
