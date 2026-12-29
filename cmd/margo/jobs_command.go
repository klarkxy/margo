package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
)

const (
	defaultJobWaitTimeout = 45 * time.Minute
	jobWaitTimeoutExit    = 4
)

var jobsLocation *time.Location

func attemptTimeLocation() *time.Location {
	if jobsLocation != nil {
		return jobsLocation
	}
	return time.Local
}

func formatAttemptTime(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	return t.In(loc).Format("2006-01-02 15:04")
}

func runJobs(args []string) int {
	if len(args) > 0 && (args[0] == "wait" || args[0] == "retry" || args[0] == "discard") {
		return runJobsAction(args[0], args[1:])
	}
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: margo jobs [attempt ID or request ID] [--json]\n       margo jobs <wait|retry> --help")
		fs.PrintDefaults()
	}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() > 1 {
		return reportJobError(*asJSON, "", "", 2, errors.New("expected at most one attempt ID or request ID"))
	}
	if fs.NArg() == 1 && !state.ValidAttemptID(fs.Arg(0)) && !state.ValidRequestID(fs.Arg(0)) {
		return reportJobError(*asJSON, fs.Arg(0), "", 2, fmt.Errorf("invalid attempt ID or request ID %q", fs.Arg(0)))
	}
	ctx := context.Background()
	reqID := ""
	if fs.NArg() == 1 {
		reqID = fs.Arg(0)
	}
	client, err := serviceClient(ctx)
	if err != nil {
		return reportJobError(*asJSON, reqID, "", 1, serviceStartError(err))
	}
	if state.ValidRequestID(reqID) {
		p, err := client.ReviewRequest(ctx, reqID)
		if err != nil {
			return reportJobError(*asJSON, reqID, "", exitCode(err), err)
		}
		if *asJSON {
			return writeJobJSON(p, 0)
		}
		fmt.Printf("Request %s for %s: %s\n", reqID, p.PR, describeRequest(p))
		if p.Attempt != nil {
			printAttemptDetail(*p.Attempt, cliLanguage())
		}
		return 0
	}
	if fs.NArg() == 1 {
		attempt, err := client.Attempt(ctx, fs.Arg(0))
		if err != nil {
			return reportJobError(*asJSON, fs.Arg(0), "", exitCode(err), err)
		}
		if *asJSON {
			return writeJobJSON(attempt, 0)
		}
		printAttemptDetail(attempt, cliLanguage())
		return 0
	}
	attempts, err := client.Attempts(ctx, 50, "")
	if err != nil {
		return reportJobError(*asJSON, "", "", 1, err)
	}
	if *asJSON {
		if attempts == nil {
			attempts = []engine.AttemptView{}
		}
		return writeJobJSON(attempts, 0)
	}
	if len(attempts) == 0 {
		fmt.Println("No attempts.")
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tPR\tTRIGGER\tOUTCOME\tSTARTED\tDURATION\tDRAFT")
	for _, a := range attempts {
		outcome := a.Outcome
		if outcome == "" {
			outcome = emptyDash(a.Stage)
		}
		duration := "-"
		if !a.StartedAt.IsZero() && !a.FinishedAt.IsZero() {
			duration = a.FinishedAt.Sub(a.StartedAt).Round(time.Second).String()
		}
		started := "-"
		if !a.StartedAt.IsZero() {
			started = formatAttemptTime(a.StartedAt, attemptTimeLocation())
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.PR, a.Trigger, outcome, started, duration, emptyDash(a.DraftID))
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func printAttemptDetail(a engine.AttemptView, lang string) {
	fmt.Printf("ID: %s\nPR: %s\nHead: %s\nTrigger: %s\nRetry: %d\nOutcome: %s\nStage: %s\nModel: %s\nModel source: %s\nDraft: %s\nLog dir: %s\nError: %s\n",
		a.ID, a.PR, emptyDash(a.Head), a.Trigger, a.Retry, emptyDash(a.Outcome), emptyDash(a.Stage), emptyDash(a.Model), emptyDash(a.ModelSource), emptyDash(a.DraftID), emptyDash(a.LogDir), emptyDash(attemptErrorText(a, lang)))
	if !a.StartedAt.IsZero() {
		fmt.Printf("Started: %s\n", formatAttemptTime(a.StartedAt, attemptTimeLocation()))
	}
	if !a.FinishedAt.IsZero() {
		fmt.Printf("Finished: %s\n", formatAttemptTime(a.FinishedAt, attemptTimeLocation()))
	}
	if a.Usage != nil {
		fmt.Printf("Usage: uncached %d, cache read %d, cache write %d, output %d, reasoning %d\n",
			a.Usage.UncachedInput, a.Usage.CacheRead, a.Usage.CacheWrite, a.Usage.Output, a.Usage.Reasoning)
	}
	if a.Perf != nil {
		fmt.Printf("Local CPU: subprocesses %.1fs (%d started, peak %d), tools %.1fs (%d calls)\n",
			float64(a.Perf.SubprocCPUMs)/1000, a.Perf.Subprocs, a.Perf.PeakSubprocs, float64(a.Perf.ToolMs)/1000, a.Perf.ToolCalls)
	}
	printPublication(a)
}

// printPublication writes the publication outcome, including the structured
// reason that decided a deferred or skipped automatic publication.
func printPublication(a engine.AttemptView) {
	if a.Publish == nil {
		return
	}
	fmt.Printf("Publish status: %s\n", a.Publish.Status)
	if a.Publish.Reason != "" {
		fmt.Printf("Publish reason: %s\n", a.Publish.Reason)
	}
	if a.Publish.Error != "" {
		fmt.Printf("Publish error: %s\n", a.Publish.Error)
	}
	for _, warning := range a.Publish.Warnings {
		fmt.Printf("Publish warning: %s\n", warning)
	}
}

func attemptTerminalExit(outcome string) (int, bool) {
	switch outcome {
	case state.OutcomeSucceeded:
		return 0, true
	case state.OutcomeFailed, state.OutcomeTimedOut:
		return 1, true
	case state.OutcomeStopped, state.OutcomeSuperseded, state.OutcomeInterrupted:
		return 3, true
	}
	return 0, false
}

func runJobsAction(action string, args []string) int {
	return runJobsActionContext(context.Background(), action, args)
}

func runJobsActionContext(ctx context.Context, action string, args []string) int {
	if action == "discard" {
		fmt.Fprintln(os.Stderr, "margo jobs discard was removed; discard a draft with margo discard <draft ID>")
		for _, arg := range args {
			if arg == "-h" || arg == "--help" {
				return 0
			}
		}
		return 2
	}
	fs := flag.NewFlagSet("jobs "+action, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	usage := fmt.Sprintf("Usage: margo jobs %s <attempt ID> [--json]", action)
	var timeoutFlag *string
	var freshFlag *bool
	if action == "wait" {
		usage = "Usage: margo jobs wait <attempt ID or request ID> [--json]"
		timeoutFlag = fs.String("timeout", defaultJobWaitTimeout.String(), "maximum time polling for the review (e.g. 10m)")
		usage += " [--timeout DURATION]\n\nTimeout (exit 4) or Ctrl-C stops waiting without canceling the attempt."
	} else if action == "retry" {
		freshFlag = fs.Bool("fresh", false, "ignore any saved review checkpoint and start from scratch")
		usage += " [--fresh]"
	}
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), usage)
		fs.PrintDefaults()
	}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, map[string]bool{"timeout": action == "wait"})); err != nil {
		return flagExitCode(err)
	}
	if action == "wait" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
	}
	if fs.NArg() != 1 {
		if action == "wait" {
			return reportJobError(*asJSON, "", "", 2, errors.New("expected one attempt ID or request ID"))
		}
		return reportJobError(*asJSON, "", "", 2, errors.New("expected one attempt ID"))
	}
	id := fs.Arg(0)
	byRequest := action == "wait" && state.ValidRequestID(id)
	if !byRequest && !state.ValidAttemptID(id) {
		if action == "wait" {
			return reportJobError(*asJSON, id, "", 2, fmt.Errorf("invalid attempt ID or request ID %q", id))
		}
		return reportJobError(*asJSON, id, "", 2, fmt.Errorf("invalid attempt ID %q", id))
	}
	var timeout time.Duration
	if timeoutFlag != nil {
		var err error
		timeout, err = time.ParseDuration(*timeoutFlag)
		if err != nil || timeout <= 0 {
			return reportJobError(*asJSON, id, "", 2, errors.New("--timeout must be a positive duration (e.g. 10m)"))
		}
	}
	client, err := serviceClient(ctx)
	if err != nil {
		return reportJobError(*asJSON, id, "", 1, serviceStartError(err))
	}
	switch action {
	case "retry":
		attempt, err := client.Attempt(ctx, id)
		if err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), err)
		}
		if attempt.ID != id {
			return reportJobError(*asJSON, id, "", 3, engine.ErrReviewChanged)
		}
		if attempt.Outcome == "" {
			return reportJobError(*asJSON, id, "", exitCode(runner.ErrRefused), fmt.Errorf("%w: attempt %s is still running", runner.ErrRefused, id))
		}
		if attempt.ErrorClass == policy.ErrClassTooLarge {
			message := attemptErrorText(attempt, cliLanguage())
			if message == "" {
				message = string(policy.ErrClassTooLarge)
			}
			return reportJobError(*asJSON, id, string(policy.ErrClassTooLarge), exitCode(runner.ErrRefused), errors.New(message))
		}
		// TargetedActions shipped with enforcement of max_lines for cli_retry.
		// Discovery pins this client to the same service via its per-start token.
		status, err := client.Status(ctx)
		if err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), fmt.Errorf("cannot verify retry limits, check or upgrade margo serve: %w", err))
		}
		if !status.TargetedActions {
			return reportJobError(*asJSON, id, "", 3, errors.New("upgrade and restart margo serve to enforce max_lines on retries"))
		}
		var params state.ReviewParams
		if attempt.Params != nil {
			params = *attempt.Params
			params.FollowAutoPost = false
		}
		params.Fresh = freshFlag != nil && *freshFlag
		receipt, err := client.RetryAttempt(ctx, attempt, params)
		if err != nil {
			return reportJobError(*asJSON, id, "", exitCode(err), err)
		}
		return printReceipt(receipt, "Retried", *asJSON)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var attempt engine.AttemptView
	kind := "attempt"
	if byRequest {
		kind = "request"
		wait := reviewWait{client: client, receipt: engine.ReviewReceipt{RequestID: id}}
		attempt, err = wait.wait(ctx, reviewProgress(os.Stderr, *asJSON))
	} else {
		attempt, err = waitForAttempt(ctx, client, id)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return reportJobError(*asJSON, id, "timeout", jobWaitTimeoutExit, fmt.Errorf("timed out waiting for %s %s", kind, id))
	case errors.Is(err, context.Canceled):
		return reportJobError(*asJSON, id, "interrupted", 3, fmt.Errorf("stopped waiting for %s %s", kind, id))
	case err != nil:
		return reportJobError(*asJSON, id, "", exitCode(err), err)
	}
	code, terminal := attemptTerminalExit(attempt.Outcome)
	if !terminal {
		return reportJobError(*asJSON, id, "", 1, fmt.Errorf("unknown review outcome %q", attempt.Outcome))
	}
	nextStep := ""
	if attempt.Outcome == state.OutcomeSucceeded && attempt.DraftID != "" {
		nextStep = "margo drafts "
		if strings.HasPrefix(attempt.DraftID, "-") {
			nextStep += "-- "
		}
		nextStep += attempt.DraftID
	}
	if *asJSON {
		return writeJobJSON(struct {
			engine.AttemptView
			NextStep string `json:"next_step,omitempty"`
		}{attempt, nextStep}, code)
	}
	fmt.Printf("Attempt %s %s\n", attempt.ID, emptyDash(attempt.Outcome))
	printPublication(attempt)
	if attempt.Error != "" {
		fmt.Fprintf(os.Stderr, "Error: %s\n", attemptErrorText(attempt, cliLanguage()))
	}
	if nextStep != "" {
		fmt.Printf("Draft: %s\nNext: %s\n", attempt.DraftID, nextStep)
	}
	return code
}

func waitForAttempt(ctx context.Context, client interface {
	Attempt(context.Context, string) (engine.AttemptView, error)
}, id string) (engine.AttemptView, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return engine.AttemptView{}, err
		}
		attempt, err := client.Attempt(ctx, id)
		if ctx.Err() != nil {
			return engine.AttemptView{}, ctx.Err()
		}
		if err != nil {
			return engine.AttemptView{}, err
		}
		if attempt.ID != id {
			return engine.AttemptView{}, engine.ErrReviewChanged
		}
		if !attempt.FinishedAt.IsZero() {
			return attempt, nil
		}
		select {
		case <-ctx.Done():
			return engine.AttemptView{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func writeJobJSON(value any, code int) int {
	if err := writeJSON(value); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return code
}

func reportJobError(asJSON bool, id, status string, code int, err error) int {
	if asJSON {
		return writeJobJSON(struct {
			ID     string `json:"id,omitempty"`
			Status string `json:"status,omitempty"`
			Error  string `json:"error"`
		}{id, status, err.Error()}, code)
	}
	fmt.Fprintln(os.Stderr, err)
	return code
}
