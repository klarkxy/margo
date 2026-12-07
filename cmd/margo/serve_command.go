package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/serve"
)

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo serve [status]\n\nPausing discovery in the tray stops polling for new PR work. It does not stop the service or prevent it from processing queued jobs.")
	}
	if err := fs.Parse(interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() == 1 && fs.Arg(0) == "status" {
		return runServeStatus(context.Background(), os.Stdout, os.Stderr)
	}
	if fs.NArg() != 0 {
		fs.Usage()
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
		fmt.Fprintln(stderr, "The service reports an older database schema. Back up the database before restarting with the updated CLI; a backup made after migration cannot be used to roll back the schema.")
	case api.ServiceSchemaNewer:
		fmt.Fprintln(stderr, "The database schema is newer than this CLI supports. Update the CLI and restart the service with a build that supports this schema.")
	case api.LegacyServiceBuild:
		fmt.Fprintf(stderr, "The running service build (%s) predates this release. Restart the service with the updated binary.\n", status.Version)
	case api.ServiceBuildUnreported:
		fmt.Fprintln(stderr, "The running service does not report its build. Restart the service with the updated binary.")
	}
	return 0
}
