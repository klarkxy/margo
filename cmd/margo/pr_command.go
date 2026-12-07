package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

type jobTracker struct {
	db       *store.DB
	id       int64
	stderr   *os.File
	once     sync.Once
	progress func(string)
}

func (t *jobTracker) update(u store.JobUpdate) {
	if err := t.db.UpdateJob(t.id, u); err != nil {
		t.once.Do(func() {
			fmt.Fprintf(t.stderr, "warning: could not update job %d: %v\n", t.id, err)
		})
	}
}

func (t *jobTracker) Stage(stage string) {
	t.update(store.JobUpdate{Stage: &stage})
	t.progress(stage)
}

func (t *jobTracker) Head(sha string) {
	t.update(store.JobUpdate{HeadSHA: &sha})
}

func startJobHeartbeat(db *store.DB, id int64) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = db.HeartbeatJob(id)
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-stopped
	}
}

func runPR(args []string) int {
	fs := flag.NewFlagSet("pr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	verbose := fs.Bool("v", false, "verbose output")
	asJSON := fs.Bool("json", false, "write JSON")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "active review time limit (time waiting for a worker slot does not count)")
	intensityFlag := fs.String("intensity", "", "review intensity: light, medium, or heavy")
	queue := fs.Bool("queue", false, "queue review in margo serve")
	full := fs.Bool("full", false, "force a full review")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true, "intensity": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo pr <owner/repo#N | PR URL> [--json] [--model ID] [--effort LEVEL] [--plan survey|groups] [--intensity light|medium|heavy] [--timeout DURATION] [--full] [--queue] [-v]")
		return 2
	}
	owner, repo, number, err := gh.ParseRef(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	req := runner.PRRequest{Owner: owner, Repo: repo, Number: number, Model: *modelFlag, Effort: *effortFlag, Plan: *planFlag, Timeout: *timeoutFlag, Full: *full, Intensity: *intensityFlag}
	if err := runner.ValidatePRRequest(cfg, req); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	if *queue {
		client, err := api.Discover()
		if err != nil {
			fmt.Fprintln(os.Stderr, "margo serve is not running; start it or run without --queue")
			return 1
		}
		ctx := context.Background()
		id, err := client.EnqueueJob(ctx, owner+"/"+repo+"#"+strconv.Itoa(number), *modelFlag, *effortFlag, *planFlag, *timeoutFlag, *intensityFlag, *full)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			var apiErr *api.Error
			if errors.As(err, &apiErr) {
				switch apiErr.Status {
				case 400:
					return 2
				case 409:
					return 3
				}
			}
			return 1
		}
		if *asJSON {
			if err := writeJSON(map[string]int64{"job_id": id}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		} else {
			fmt.Printf("Queued job %d\n", id)
		}
		return 0
	}
	gitx.SetGitHubUser(cfg.GitHub.User)
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	requestJSON, _ := json.Marshal(map[string]any{"model": *modelFlag, "effort": *effortFlag, "plan": *planFlag, "timeout": *timeoutFlag, "full": *full, "intensity": *intensityFlag})
	jobID, err := db.StartDirectJob(owner+"/"+repo, number, string(requestJSON))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "Job: %d\n", jobID)
	stopHeartbeat := startJobHeartbeat(db, jobID)
	tracker := &jobTracker{db: db, id: jobID, stderr: os.Stderr, progress: reviewProgress(os.Stderr, *asJSON)}
	defer func() { store.CleanupLogs(time.Now(), logSettings) }()
	result, err := runner.ReviewPR(ctx, runner.Deps{Config: cfg, DB: db, Tracker: tracker, Stderr: os.Stderr}, req)
	if err != nil {
		update := store.JobUpdate{}
		if result.Model != "" {
			update.Model = &result.Model
		}
		if result.ModelSource != "" {
			update.ModelSource = &result.ModelSource
		}
		if result.Review.LogDir != "" {
			update.LogDir = &result.Review.LogDir
			fmt.Fprintln(os.Stderr, "log artifacts: "+result.Review.LogDir)
		}
		if update.Model != nil || update.ModelSource != nil || update.LogDir != nil {
			tracker.update(update)
		}
		status := store.JobStatusError
		if errors.Is(err, context.Canceled) {
			status = store.JobStatusCanceled
		}
		if finishErr := db.FinishJob(jobID, status, llm.SanitizeErrorText(err.Error())); finishErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not finish job %d: %v\n", jobID, finishErr)
		}
		stopHeartbeat()
		fmt.Fprintln(os.Stderr, llm.SanitizeErrorText(err.Error()))
		return exitCode(err)
	}
	tracker.update(store.JobUpdate{
		Model:       &result.Model,
		ModelSource: &result.ModelSource,
		DraftID:     &result.Draft.ID,
		LogDir:      &result.Review.LogDir,
	})
	if err := db.FinishJob(jobID, store.JobStatusDone, ""); err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not finish job %d: %v\n", jobID, err)
	}
	stopHeartbeat()
	meta := sink.Metadata{Model: result.Model, Effort: result.Effort, Usage: result.Review.Usage, Excluded: result.Review.Excluded, IncompleteDirections: result.Review.IncompleteDirections, LogDir: result.Review.LogDir}
	if *asJSON {
		payload := struct {
			DraftID    string            `json:"draft_id"`
			JobID      int64             `json:"job_id"`
			Findings   []finding.Finding `json:"findings"`
			Metadata   sink.Metadata     `json:"metadata"`
			Since      string            `json:"since,omitempty"`
			FullReason string            `json:"full_reason,omitempty"`
			Rechecks   []finding.Recheck `json:"rechecks,omitempty"`
		}{DraftID: result.Draft.ID, JobID: jobID, Findings: result.Review.Findings, Metadata: meta, Since: result.Draft.Since, FullReason: result.Draft.FullReason, Rechecks: result.Review.Rechecks}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(string(data))
		return 0
	}
	fmt.Printf("Draft saved: %s\n\n", result.Draft.ID)
	preview, err := runner.PreviewDraft(db, result.Draft, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	fmt.Print(preview)
	if len(result.Review.Rechecks) > 0 {
		fmt.Println("\nRechecks:")
		for _, recheck := range result.Review.Rechecks {
			fmt.Printf("- %s %s: %s %s\n", recheck.Status, recheck.ID, recheck.Title, recheck.Note)
		}
	}
	fmt.Printf("\nPost with: margo post %s\n", result.Draft.ID)
	printExcluded(result.Review.Excluded)
	printIncompleteDirections(result.Review.IncompleteDirections)
	printFailures(result.Review)
	printReviewSummary(os.Stdout, result.Review, *verbose)
	return 0
}
