package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

const (
	defaultJobWaitTimeout = 45 * time.Minute
	jobWaitTimeoutExit    = 4
)

func runJobs(args []string) int {
	if len(args) > 0 && (args[0] == "wait" || args[0] == "retry" || args[0] == "discard") {
		return runJobsAction(args[0], args[1:])
	}
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo jobs [job ID] [--json]\n       margo jobs <wait|retry|discard> --help")
		fs.PrintDefaults()
	}
	if err := fs.Parse(interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		return reportJobError(*asJSON, 0, "", 2, errors.New("expected at most one job ID"))
	}
	var id int64
	if fs.NArg() == 1 {
		var err error
		id, err = parseJobID(fs.Arg(0))
		if err != nil {
			return reportJobError(*asJSON, 0, "", 2, err)
		}
	}
	db, err := store.Open()
	if err != nil {
		return reportJobError(*asJSON, id, "", exitCode(err), err)
	}
	defer db.Close()
	if id != 0 {
		job, err := db.GetJob(id)
		if err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), err)
		}
		perf, perfRecorded, perfErr := db.JobPerf(id)
		if perfErr != nil {
			return reportJobError(*asJSON, id, "", exitCode(perfErr), perfErr)
		}
		if *asJSON {
			return writeJobJSON(struct {
				store.Job
				Perf         store.JobPerf `json:"perf"`
				PerfRecorded bool          `json:"perf_recorded"`
			}{job, perf, perfRecorded}, 0)
		}
		printJobDetail(job, time.Now())
		printJobPerf(perf, perfRecorded)
		return 0
	}
	jobs, err := db.ListJobs(100)
	if err != nil {
		return reportJobError(*asJSON, 0, "", 1, err)
	}
	if *asJSON {
		if jobs == nil {
			jobs = []store.Job{}
		}
		return writeJobJSON(jobs, 0)
	}
	if len(jobs) == 0 {
		fmt.Println("No jobs.")
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tKIND\tPR\tHEAD\tSTATUS\tPUBLISH\tSTAGE\tSTAGE CHANGED\tCREATED")
	for _, job := range jobs {
		head := shortDraftSHA(job.HeadSHA)
		if head == "" {
			head = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s#%d\t%s\t%s\t%s\t%s\t%s\t%s\n", job.ID, job.Kind, job.Repo, job.Number, head, job.Status, job.PublishStatus, emptyDash(job.Stage), jobStageTime(job.StageChangedAt), job.CreatedAt.Format("2006-01-02 15:04"))
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func jobStageTime(changedAt *time.Time) string {
	if changedAt == nil {
		return "-"
	}
	return changedAt.Local().Format("2006-01-02 15:04:05")
}

func printJobDetail(job store.Job, now time.Time) {
	fmt.Printf("ID: %d\nKind: %s\nPR: %s#%d\nHead: %s\nStatus: %s\nStage: %s\nStage changed: %s\nAttempts: %d\nCancel requested: %v\nPID: %d\nModel: %s\nModel source: %s\nDraft: %s\nLog dir: %s\nError: %s\nCreated: %s\n",
		job.ID, job.Kind, job.Repo, job.Number, emptyDash(job.HeadSHA), emptyDash(job.Status), emptyDash(job.Stage), jobStageTime(job.StageChangedAt), job.Attempts, job.CancelRequested, job.PID, emptyDash(job.Model), emptyDash(job.ModelSource), emptyDash(job.DraftID), emptyDash(job.LogDir), emptyDash(job.Error), job.CreatedAt.Format("2006-01-02 15:04"))
	if notBefore := job.QueuedNotBefore(); notBefore != nil {
		fmt.Printf("Not before: %s\n", notBefore.Local().Format(time.DateTime))
	}
	if job.StartedAt != nil {
		fmt.Printf("Started: %s\n", job.StartedAt.Format("2006-01-02 15:04"))
	}
	if job.FinishedAt != nil {
		fmt.Printf("Finished: %s\n", job.FinishedAt.Format("2006-01-02 15:04"))
	}
	switch unknown := job.DirectExecutionUnknown(now); {
	case unknown && job.HeartbeatAt == nil:
		fmt.Println("Heartbeat: missing (execution status unknown)")
	case unknown:
		fmt.Printf("Heartbeat: %s (expired; execution status unknown)\n", job.HeartbeatAt.Format("2006-01-02 15:04"))
	case job.HeartbeatAt != nil:
		fmt.Printf("Heartbeat: %s\n", job.HeartbeatAt.Format("2006-01-02 15:04"))
	}
	printJobPublication(job.JobPublication)
}

func printJobPerf(perf store.JobPerf, recorded bool) {
	if !recorded {
		return
	}
	fmt.Printf("Local CPU: subprocesses %.1fs (%d started, peak %d), tools %.1fs (%d calls)\n",
		perf.SubprocCPUSec(), perf.Subprocs, perf.PeakSubprocs, perf.ToolSec(), perf.ToolCalls)
	if perf.Samples > 0 {
		fmt.Printf("System CPU during job: avg %.0f%%, peak %.0f%%; margo peak %.0f%%\n",
			perf.SysCPUAvg(), perf.SysCPUPeak, perf.MargoCPUPeak)
	}
}

func printJobPublication(publication store.JobPublication) {
	fmt.Printf("Publish status: %s\n", publication.PublishStatus)
	if publication.PublishError != "" {
		fmt.Printf("Publish error: %s\n", publication.PublishError)
	}
	for _, warning := range publication.PublishWarnings {
		fmt.Printf("Publish warning: %s\n", warning)
	}
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func jobTerminalExit(status string) (int, bool) {
	switch status {
	case store.JobStatusDone:
		return 0, true
	case store.JobStatusError:
		return 1, true
	case store.JobStatusCanceled, store.JobStatusDiscarded:
		return 3, true
	}
	return 0, false
}

func runJobsAction(action string, args []string) int {
	ctx := context.Background()
	if action == "wait" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	return runJobsActionContext(ctx, action, args)
}

func runJobsActionContext(ctx context.Context, action string, args []string) int {
	fs := flag.NewFlagSet("jobs "+action, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	usage := fmt.Sprintf("Usage: margo jobs %s <job ID> [--json]", action)
	var timeoutFlag *string
	if action == "wait" {
		timeoutFlag = fs.String("timeout", defaultJobWaitTimeout.String(), "maximum time polling for the job (e.g. 10m)")
		usage += " [--timeout DURATION]\n\nTimeout (exit 4) or Ctrl-C stops waiting without canceling the job."
	}
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"timeout": action == "wait"})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		return reportJobError(*asJSON, 0, "", 2, errors.New("expected one job ID"))
	}
	id, err := parseJobID(fs.Arg(0))
	if err != nil {
		return reportJobError(*asJSON, 0, "", 2, err)
	}
	var timeout time.Duration
	if timeoutFlag != nil {
		timeout, err = time.ParseDuration(*timeoutFlag)
		if err != nil || timeout <= 0 {
			return reportJobError(*asJSON, id, "", 2, errors.New("--timeout must be a positive duration (e.g. 10m)"))
		}
	}
	db, err := store.Open()
	if err != nil {
		return reportJobError(*asJSON, id, "", exitCode(err), err)
	}
	defer db.Close()
	switch action {
	case "retry":
		if err := db.RetryJob(id); err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), err)
		}
		return reportJobAction(*asJSON, id, store.JobStatusQueued, "Retried")
	case "discard":
		if err := db.DiscardJob(id); err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), err)
		}
		return reportJobAction(*asJSON, id, store.JobStatusDiscarded, "Discarded")
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	job, err := waitForJob(ctx, db, id)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return reportJobError(*asJSON, id, "timeout", jobWaitTimeoutExit, fmt.Errorf("timed out waiting for job %d", id))
	case errors.Is(err, context.Canceled):
		return reportJobError(*asJSON, id, "interrupted", 3, fmt.Errorf("stopped waiting for job %d", id))
	case err != nil:
		return reportJobError(*asJSON, id, "", exitCode(err), err)
	}
	code, _ := jobTerminalExit(job.Status)
	nextStep := ""
	if job.Status == store.JobStatusDone && job.DraftID != "" {
		nextStep = "margo drafts "
		if strings.HasPrefix(job.DraftID, "-") {
			nextStep += "-- "
		}
		nextStep += job.DraftID
	}
	if *asJSON {
		return writeJobJSON(struct {
			store.Job
			NextStep string `json:"next_step,omitempty"`
		}{job, nextStep}, code)
	}
	fmt.Printf("Job %d %s\n", id, job.Status)
	printJobPublication(job.JobPublication)
	if job.Error != "" {
		fmt.Fprintf(os.Stderr, "Error: %s\n", job.Error)
	}
	if nextStep != "" {
		fmt.Printf("Draft: %s\nNext: %s\n", job.DraftID, nextStep)
	}
	return code
}

func waitForJob(ctx context.Context, db *store.DB, id int64) (store.Job, error) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return store.Job{}, err
		}
		job, err := db.GetJobContext(ctx, id)
		if ctx.Err() != nil {
			return store.Job{}, ctx.Err()
		}
		if err != nil {
			return store.Job{}, err
		}
		if _, terminal := jobTerminalExit(job.Status); terminal {
			return job, nil
		}
		select {
		case <-ctx.Done():
			return store.Job{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func parseJobID(arg string) (int64, error) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid job id %q", arg)
	}
	return id, nil
}

func writeJobJSON(value any, code int) int {
	if err := writeJSON(value); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return code
}

func reportJobError(asJSON bool, id int64, status string, code int, err error) int {
	if asJSON {
		return writeJobJSON(struct {
			ID     int64  `json:"id,omitempty"`
			Status string `json:"status,omitempty"`
			Error  string `json:"error"`
		}{id, status, err.Error()}, code)
	}
	fmt.Fprintln(os.Stderr, err)
	return code
}

func reportJobAction(asJSON bool, id int64, status, verb string) int {
	if asJSON {
		return writeJobJSON(struct {
			ID     int64  `json:"id"`
			Status string `json:"status"`
		}{id, status}, 0)
	}
	fmt.Printf("%s job %d\n", verb, id)
	return 0
}
