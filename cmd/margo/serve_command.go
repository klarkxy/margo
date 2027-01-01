package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/serve"
	"github.com/klarkxy/margo/internal/store"
)

func runServe(args []string) int {
	if len(args) == 1 && args[0] == "stop" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := serve.Stop(ctx); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Fprintln(os.Stdout, "Margo service is stopped.")
		return 0
	}
	if len(args) == 1 && args[0] == "restart" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runServeRestart(ctx, os.Stdout, os.Stderr)
	}
	// Only the detached replacement receives this argument. It is an
	// instance identifier, never a command, a PID to signal or a credential.
	if len(args) == 1 && strings.HasPrefix(args[0], "--handoff=") {
		id := strings.TrimPrefix(args[0], "--handoff=")
		if len(id) != 32 || strings.Trim(id, "0123456789abcdef") != "" {
			fmt.Fprintln(os.Stderr, "invalid service handoff identifier")
			return 2
		}
		return serveForeground(id)
	}
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo serve [status|stop|restart]\n\nPausing discovery in the tray stops polling for new PR work. It does not stop the service or cancel requested or running review attempts.")
	}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() == 1 && fs.Arg(0) == "status" {
		return runServeStatus(context.Background(), os.Stdout, os.Stderr)
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	return serveForeground("")
}

func serveForeground(predecessor string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve.RunReplacing(ctx, os.Stderr, predecessor); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	return 0
}

func runServeRestart(ctx context.Context, stdout, stderr io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	s, err := api.RestartService(ctx, exe)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "Service ready (%s). Running: %d, ready: %d, discovery paused: %t\n", s.Version, s.Running, s.Ready, s.Paused)
	return 0
}

func runServeStatus(ctx context.Context, stdout, stderr io.Writer) int {
	if path, err := api.ServeLogPath(); err == nil {
		fmt.Fprintf(stdout, "Log file: %s\n", path)
	}
	fmt.Fprintf(stdout, "CLI build: %s\n", api.BuildVersion())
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
	if status.APIVersion > 0 {
		fmt.Fprintf(stdout, "API version: %d\n", status.APIVersion)
	}
	if status.FormatVersion > 0 {
		fmt.Fprintf(stdout, "State format: %d\n", status.FormatVersion)
	}
	if status.SnapshotAt != nil {
		fmt.Fprintf(stdout, "Engine snapshot: %s, queued events: %d\n", status.SnapshotAt.Format(time.RFC3339), status.EventBacklog)
	}
	if snapshot, err := client.Perf(ctx); err == nil {
		system := "n/a"
		if snapshot.Live.SystemCPU >= 0 {
			system = fmt.Sprintf("%.0f%%", snapshot.Live.SystemCPU)
		}
		priority := snapshot.Priority
		if priority == "" {
			priority = "unknown"
		}
		fmt.Fprintf(stdout, "Load: system %s, margo %.0f%%, subprocesses %d active, workers %d/%d, memory %.0f MB, priority %s\n",
			system, snapshot.Live.MargoCPU, snapshot.Live.SubprocsActive, snapshot.Live.Workers, snapshot.Live.WorkerLimit, snapshot.Live.MemoryMB, priority)
	}
	fmt.Fprintf(stdout, "Readiness: %s\n", status.Readiness)
	paused := "no"
	if status.Paused {
		paused = "yes (watch discovery paused)"
	}
	fmt.Fprintf(stdout, "Paused: %s\n", paused)
	fmt.Fprintf(stdout, "Running: %d/%d, ready: %d\n", status.Running, status.Concurrency, status.Ready)
	if w := status.Workers; w != nil {
		printWorkerSlots(stdout, *w)
	}
	if len(status.Models) > 0 || status.WaitingPRs > 0 {
		printModelStatuses(stdout, status.Models, status.WaitingPRs)
	}
	hasLiveActivity := status.Running > 0 || (status.Workers != nil && (status.Workers.Active > 0 || status.Workers.Waiting > 0))
	if hasLiveActivity {
		if live, err := client.Live(ctx); err == nil {
			printLiveRuntime(stdout, live)
		}
	}
	if len(status.Attempts) > 0 {
		fmt.Fprint(stdout, "Attempts:")
		for _, outcome := range []string{"succeeded", "failed", "timed_out", "stopped", "superseded", "interrupted", "running"} {
			if n := status.Attempts[outcome]; n > 0 {
				fmt.Fprintf(stdout, " %s=%d", outcome, n)
			}
		}
		fmt.Fprintln(stdout)
	}
	fmt.Fprintf(stdout, "Watch quota: %d/%d this hour, %d/%d today\n", status.Watch.Hour, status.Watch.HourLimit, status.Watch.Day, status.Watch.DayLimit)
	if status.Watch.DayTokenLimit > 0 || status.Watch.DayTokens > 0 {
		if status.Watch.DayTokenLimit > 0 {
			fmt.Fprintf(stdout, "Token budget (today): %s / %s\n", store.FormatTokenCount(status.Watch.DayTokens), store.FormatTokenCount(status.Watch.DayTokenLimit))
		} else {
			fmt.Fprintf(stdout, "Token usage (today): %s (unlimited)\n", store.FormatTokenCount(status.Watch.DayTokens))
		}
	}
	if len(status.Watch.RepoDayTokens) > 0 {
		repos := make([]string, 0, len(status.Watch.RepoDayTokens))
		for repo := range status.Watch.RepoDayTokens {
			repos = append(repos, repo)
		}
		slices.Sort(repos)
		for _, repo := range repos {
			fmt.Fprintf(stdout, "  %s: %s\n", repo, store.FormatTokenCount(status.Watch.RepoDayTokens[repo]))
		}
	}
	for _, owner := range slices.Sorted(maps.Keys(status.Watch.OwnerDayTokenLimits)) {
		fmt.Fprintf(stdout, "Owner budget (today) %s: %s / %s\n", owner,
			store.FormatTokenCount(status.Watch.OwnerDayTokens[owner]),
			store.FormatTokenCount(status.Watch.OwnerDayTokenLimits[owner]))
	}
	if health := status.Health; health != nil {
		printDaemonHealth(stdout, health)
	}
	var inventory api.WatchInventory
	if status.InventoryVersion != "" {
		inventory, err = client.WatchRepos(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "Discovery inventory: %v\n", err)
		}
	}
	printDiscoveryCoverage(stdout, status, inventory)
	for _, access := range status.RepoAccess {
		fmt.Fprintf(stdout, "Repo %s: read pulls %s, write review %s\n", access.Repo, access.ReadPulls, access.WriteReview)
	}
	switch status.Compatibility() {
	case api.ServiceSchemaOlder:
		fmt.Fprintln(stderr, "The running service uses an older API or state format. Back up the Margo state directory before restarting with the updated binary.")
	case api.ServiceSchemaNewer:
		fmt.Fprintln(stderr, "The running service uses a newer API or state format than this CLI supports. Update the CLI and restart the service with a matching build.")
	case api.LegacyServiceBuild:
		fmt.Fprintf(stderr, "The running service build (%s) predates this release. Restart the service with the updated binary.\n", status.Version)
	case api.ServiceBuildUnreported:
		fmt.Fprintln(stderr, "The running service does not report its build. Restart the service with the updated binary.")
	}

	return 0
}

func printDiscoveryCoverage(w io.Writer, status api.Status, inventory api.WatchInventory) {
	coverage := "unknown"
	if status.Health != nil && status.Health.LastFullCoverageAt != nil {
		coverage = status.Health.LastFullCoverageAt.Local().Format(time.RFC3339)
	}
	fmt.Fprintf(w, "Last full coverage: %s\n", coverage)
	// A poll success is not evidence of complete coverage. Never stitch
	// together status and scan counters from different generations.
	if status.InventoryVersion == "" || status.InventoryVersion != inventory.InventoryVersion || inventory.State == "loading" {
		fmt.Fprintln(w, "Scan buckets: unknown; pending probes: unknown")
		return
	}
	s := inventory.Summary
	fmt.Fprintf(w, "Scan buckets: success: %d, blocked: %d, rate limited: %d, failed: %d, not attempted: %d; pending probes: %d\n", s.Success, s.Blocked, s.RateLimited, s.Failed, s.NotAttempted, s.PendingProbes)
}

func printDaemonHealth(w io.Writer, health *api.DaemonHealth) {
	readiness := "unknown"
	switch health.Readiness {
	case api.DaemonStarting:
		readiness = "starting"
	case api.DaemonReady:
		readiness = "ready"
	case api.DaemonRecoveryFailed:
		readiness = "job recovery failed"
	}
	fmt.Fprintf(w, "Service readiness: %s\n", readiness)
	discovery := "enabled"
	if health.DiscoveryPaused {
		discovery = "paused (queued jobs can still run)"
	}
	fmt.Fprintf(w, "Discovery: %s\n", discovery)
	lastSuccess := "not yet successful"
	if health.LastSuccessfulPollAt != nil {
		lastSuccess = health.LastSuccessfulPollAt.Local().Format(time.RFC3339)
	}
	fmt.Fprintf(w, "Last successful poll: %s\n", lastSuccess)
	if summary := health.PollSummary; summary != nil {
		fmt.Fprint(w, "Poll summary:")
		switch summary.FailureKind {
		case "settings":
			fmt.Fprint(w, " settings failed;")
		case "identity":
			fmt.Fprint(w, " GitHub identity lookup failed;")
		case "open_pulls":
			fmt.Fprint(w, " could not read open pull requests;")
		case "timeout":
			fmt.Fprint(w, " scan timed out;")
		}
		fmt.Fprintf(w, " failed owners: %d, failed repos: %d, skipped repos: %d", summary.FailedOwners, summary.FailedRepos, summary.SkippedRepos)
		if summary.RateLimited {
			fmt.Fprint(w, "; GitHub rate limit")
			if summary.RateLimitResetAt != nil {
				fmt.Fprintf(w, " (reset %s)", summary.RateLimitResetAt.Local().Format(time.RFC3339))
			}
		}
		fmt.Fprintln(w)
	}
}

func printWorkerSlots(w io.Writer, pool review.PoolSnapshot) {
	line := fmt.Sprintf("Worker slots: %d/%d active", pool.Active, pool.Limit)
	if pool.Waiting > 0 {
		line += fmt.Sprintf(", %d waiting", pool.Waiting)
	}
	if len(pool.Buckets) > 0 {
		parts := make([]string, 0, len(pool.Buckets))
		for _, b := range pool.Buckets {
			s := fmt.Sprintf("%s %d/%d", b.Model, b.Active, b.Limit)
			if b.Waiting > 0 {
				s += fmt.Sprintf(" (+%d waiting)", b.Waiting)
			}
			parts = append(parts, s)
		}
		line += " (" + strings.Join(parts, ", ") + ")"
	}
	fmt.Fprintln(w, line)
}

func formatCap(inUse, limit int) string {
	if limit > 0 {
		return fmt.Sprintf("%d/%d", inUse, limit)
	}
	return fmt.Sprintf("%d/global only", inUse)
}

func printModelStatuses(w io.Writer, models []engine.ModelStatus, uniqueWaiting int) {
	header := fmt.Sprintf("Models (%d), per-model limits subject to global capacity", len(models))
	if uniqueWaiting > 0 {
		header += fmt.Sprintf(", waiting PRs: %d", uniqueWaiting)
	}
	fmt.Fprintln(w, header+":")
	for _, m := range models {
		line := fmt.Sprintf("  %s [%s] PR %s, workers %s", m.Model, m.Health, formatCap(m.PRInUse, m.PRLimit), formatCap(m.WorkerInUse, m.WorkerLimit))
		if m.WorkerReserved > 0 {
			line += fmt.Sprintf(" (+%d reserved)", m.WorkerReserved)
		}
		if m.WaitingPRs > 0 {
			line += fmt.Sprintf(", waiting %d", m.WaitingPRs)
		}
		if m.Cause != "" && m.Health != "healthy" {
			line += fmt.Sprintf(", cause=%s", m.Cause)
		}
		if !m.Until.IsZero() {
			line += fmt.Sprintf(", recheck %s", m.Until.Local().Format(time.RFC3339))
		}
		fmt.Fprintln(w, line)
	}
}

func printLiveRuntime(w io.Writer, live api.LiveSnapshot) {
	now := time.Now()
	if len(live.PRs) > 0 {
		fmt.Fprintf(w, "Active PRs (%d/%d):\n", len(live.PRs), live.PRConcurrency)
		for _, pr := range live.PRs {
			stage := pr.Stage
			if stage == "" {
				stage = "running"
			}
			elapsed := ""
			if !pr.StartedAt.IsZero() && !now.Before(pr.StartedAt) {
				elapsed = fmt.Sprintf(" %s", now.Sub(pr.StartedAt).Truncate(time.Second))
			}
			workers := ""
			if pr.TotalWorkers > 0 {
				workers = fmt.Sprintf(" [workers: %d active", pr.ActiveWorkers)
				if pr.WaitingWorkers > 0 {
					workers += fmt.Sprintf(", %d waiting", pr.WaitingWorkers)
				}
				workers += "]"
			}
			fmt.Fprintf(w, "  %s [%s]%s%s\n", pr.PR, stage, elapsed, workers)
		}
	}
	var activeWorkers []review.LiveWorker
	for _, worker := range live.Workers {
		if !worker.State.Terminal() {
			activeWorkers = append(activeWorkers, worker)
		}
	}
	if len(activeWorkers) > 0 {
		fmt.Fprintf(w, "Active workers (%d):\n", len(activeWorkers))
		for _, worker := range activeWorkers {
			role := worker.Name
			if worker.Label != "" {
				role += " (" + worker.Label + ")"
			}
			model := worker.Model
			if worker.Spilled && model != "" {
				model += " overflow"
			}
			detail := string(worker.State)
			if worker.Turn > 0 {
				detail += fmt.Sprintf(" turn %d", worker.Turn)
			}
			if worker.LastActivity != "" {
				detail += " - " + worker.LastActivity
			}
			fmt.Fprintf(w, "  %s %s [%s] %s\n", worker.PR, role, model, detail)
		}
	}
}
