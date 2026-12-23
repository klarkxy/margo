package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

var prPollInterval = time.Second
var prepareLocalPR = runner.PreparePRReview

const maxPRPollErrors = 5

func isFatalPollError(err error) bool {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return true
		}
	}
	return false
}

func runPR(args []string) int {
	return runPRContext(context.Background(), args)
}

func runPRContext(parent context.Context, args []string) int {
	fs := flag.NewFlagSet("pr", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	backend := snapshotFlag(fs)
	verbose := fs.Bool("v", false, "verbose output")
	asJSON := fs.Bool("json", false, "write JSON")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	ptc := fs.Bool("ptc", false, "enable programmatic tool calling")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "active review time limit")
	intensityFlag := fs.String("intensity", "", "review intensity: light, medium, or heavy")
	queue := fs.Bool("queue", false, "queue review in margo serve and exit")
	full := fs.Bool("full", false, "force a full review")
	fresh := fs.Bool("fresh", false, "ignore any saved review checkpoint and start from scratch")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true, "intensity": true, "snapshot-backend": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo pr <owner/repo#N | PR URL> [--snapshot-backend BACKEND] [--json] [--model ID] [--effort LEVEL] [--plan survey|groups] [--ptc=true|false] [--intensity light|medium|heavy] [--timeout DURATION] [--full] [--fresh] [--queue] [-v]")
		return 2
	}
	ref := fs.Arg(0)
	owner, repo, number, err := gh.ParseRef(ref)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *queue && *backend == "layerfs-strict" {
		fmt.Fprintln(os.Stderr, "--snapshot-backend=layerfs-strict cannot be used with --queue")
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	req := runner.PRRequest{
		Owner: owner, Repo: repo, Number: number,
		Me:    strings.TrimSpace(cfg.GitHub.User),
		Model: *modelFlag, Effort: *effortFlag, Plan: *planFlag, PTC: ptcOverride(fs, ptc),
		Timeout: *timeoutFlag, Full: *full, Fresh: *fresh, Intensity: *intensityFlag, SnapshotBackend: *backend,
	}
	if err := runner.ValidatePRRequest(cfg, req); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	params := state.ReviewParams{Model: *modelFlag, Effort: *effortFlag, Plan: *planFlag, PTC: req.PTC, Timeout: *timeoutFlag, Full: *full, Fresh: *fresh, Intensity: *intensityFlag, SnapshotBackend: *backend}

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if req.SnapshotBackend == "layerfs-strict" {
		gitx.SetGitHubUser(cfg.GitHub.User)
		// Populate HasPostedDraft from existing local state or running service
		// so who: requested rules still match after GitHub drops the request.
		prKey := state.NewPRKey(owner, repo, number)
		if client, derr := api.DiscoverContext(ctx); derr == nil {
			if drafts, lerr := client.Drafts(ctx); lerr == nil {
				for _, d := range drafts {
					if state.NewPRKey(d.Owner, d.Repo, d.Number) == prKey && d.Status == store.DraftPosted {
						req.HasPostedDraft = true
						break
					}
				}
			}
			if cfgSnap, cerr := client.Config(ctx); cerr == nil && strings.TrimSpace(cfgSnap.ActiveGitHubUser) != "" {
				req.Me = strings.TrimSpace(cfgSnap.ActiveGitHubUser)
			}
		} else if stateDir, serr := store.StateDir(); serr == nil {
			if st, oerr := state.Open(stateDir); oerr == nil {
				if book, berr := state.OpenBook(st, time.Now); berr == nil {
					tracked, posted, _ := book.Facts(prKey)
					req.HasPostedDraft = tracked && posted
				}
			}
		}
		// Local reviews have no service attempt or persisted draft.
		deps := runner.Deps{Config: cfg, Ledger: &state.Book{}, Stderr: os.Stderr}
		pr, err := prepareLocalPR(ctx, deps, req)
		if err != nil {
			fmt.Fprintln(os.Stderr, llm.SanitizeErrorText(err.Error()))
			return exitCode(err)
		}
		return printLocalResult(pr.Review, pr.Model, false, *asJSON, false, *verbose)
	}
	client, code := mustServiceClient(ctx, os.Stderr)
	if client == nil {
		return code
	}
	seenAttempts := map[string]bool{}
	if !*queue {
		if preView, preErr := client.PR(ctx, state.NewPRKey(owner, repo, number)); preErr == nil {
			if preView.Last != nil && preView.Last.ID != "" {
				seenAttempts[preView.Last.ID] = true
			}
			if preView.Running != nil && preView.Running.ID != "" {
				seenAttempts[preView.Running.ID] = true
			}
		}
	}
	requestedAt := time.Now()
	key, attemptID, err := client.RequestReview(ctx, ref, params, "cli")
	if err != nil {
		if ctx.Err() != nil {
			cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 5*time.Second)
			_ = client.CancelReview(cancelCtx, state.NewPRKey(owner, repo, number).String())
			cancelTimeout()
			fmt.Fprintln(os.Stderr, "Canceled review request.")
			return 3
		}
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	if *queue {
		if *asJSON {
			if err := writeJSON(map[string]string{"pr": key.String(), "attempt_id": attemptID}); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		} else {
			fmt.Printf("Queued review of %s\n", key.String())
		}
		return 0
	}

	progress := reviewProgress(os.Stderr, *asJSON)
	lastStage := ""
	pollErrors := 0
	for {
		if ctx.Err() != nil {
			cancelCtx, cancelTimeout := context.WithTimeout(context.Background(), 5*time.Second)
			_ = client.CancelReview(cancelCtx, key.String())
			cancelTimeout()
			fmt.Fprintln(os.Stderr, "Canceled review request.")
			return 3
		}
		if attemptID == "" {
			view, err := client.PR(ctx, key)
			if err != nil {
				if ctx.Err() != nil {
					continue
				}
				pollErrors++
				if isFatalPollError(err) || pollErrors >= maxPRPollErrors {
					fmt.Fprintln(os.Stderr, err)
					return exitCode(err)
				}
			} else {
				pollErrors = 0
				matchesRequest := func(attempt *engine.AttemptView) bool {
					return attempt != nil && !seenAttempts[attempt.ID] && attempt.Trigger == "manual" && !attempt.StartedAt.Before(requestedAt.Add(-time.Second))
				}
				if matchesRequest(view.Running) {
					attemptID = view.Running.ID
				} else if matchesRequest(view.Last) {
					attemptID = view.Last.ID
				}
				if attemptID == "" && view.Request == nil && view.Running == nil {
					fmt.Fprintln(os.Stderr, "Review request was cleared before an attempt started (the PR may be closed).")
					return 3
				}
			}
		} else {
			attempt, err := client.Attempt(ctx, attemptID)
			if err != nil {
				if ctx.Err() != nil {
					continue
				}
				pollErrors++
				if isFatalPollError(err) || pollErrors >= maxPRPollErrors {
					fmt.Fprintln(os.Stderr, err)
					return exitCode(err)
				}
			} else {
				pollErrors = 0
				if attempt.Stage != "" && attempt.Stage != lastStage {
					progress(attempt.Stage)
					lastStage = attempt.Stage
				}
				if !attempt.FinishedAt.IsZero() {
					switch attempt.Outcome {
					case state.OutcomeSucceeded:
						if attempt.DraftID == "" {
							fmt.Fprintln(os.Stderr, "Review finished without a draft.")
							return 1
						}
						return printPRResult(ctx, client, attempt, *asJSON, *verbose)
					case state.OutcomeSuperseded, state.OutcomeInterrupted, state.OutcomeStopped:
						seenAttempts[attempt.ID] = true
						view, viewErr := client.PR(ctx, key)
						if viewErr == nil && view.Request != nil {
							fmt.Fprintf(os.Stderr, "Attempt %s ended (%s); waiting for the next attempt.\n", attempt.ID, attempt.Outcome)
							attemptID = ""
							lastStage = ""
							break
						}
						fmt.Fprintf(os.Stderr, "Review attempt %s (%s).\n", attempt.Outcome, attemptID)
						return 3
					default:
						message := attemptErrorText(attempt, cfg.Language)
						if message != "" {
							fmt.Fprintln(os.Stderr, message)
						}
						if attempt.ErrorClass == "refused" {
							return 3
						}
						if attempt.ErrorClass == "usage" {
							return 2
						}
						return 1
					}
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(prPollInterval):
		}
	}
}

func printPRResult(ctx context.Context, client interface {
	Draft(context.Context, string) (store.Draft, string, error)
}, attempt engine.AttemptView, asJSON, verbose bool) int {
	draft, preview, err := client.Draft(ctx, attempt.DraftID)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	meta := sink.Metadata{Model: attempt.Model, Usage: llmUsage(attempt.Usage), Assessment: finding.CloneAssessment(draft.Assessment), Excluded: sinkExcluded(draft.Excluded), IncompleteDirections: draft.IncompleteDirections, LogDir: attempt.LogDir}
	if asJSON {
		payload := struct {
			DraftID    string            `json:"draft_id"`
			AttemptID  string            `json:"attempt_id"`
			Findings   []finding.Finding `json:"findings"`
			Metadata   sink.Metadata     `json:"metadata"`
			Since      string            `json:"since,omitempty"`
			FullReason string            `json:"full_reason,omitempty"`
			Rechecks   []finding.Recheck `json:"rechecks,omitempty"`
		}{DraftID: draft.ID, AttemptID: attempt.ID, Findings: draft.Findings, Metadata: meta, Since: draft.Since, FullReason: draft.FullReason, Rechecks: draft.Rechecks}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(string(data))
		return 0
	}
	fmt.Printf("Draft saved: %s\n\n", draft.ID)
	fmt.Print(preview)
	if len(draft.Rechecks) > 0 {
		fmt.Println("\nRechecks:")
		for _, recheck := range draft.Rechecks {
			fmt.Printf("- %s %s: %s %s\n", recheck.Status, recheck.ID, recheck.Title, recheck.Note)
		}
	}
	fmt.Printf("\nPost with: margo post %s\n", draft.ID)
	printExcluded(sinkExcluded(draft.Excluded))
	printIncompleteDirections(draft.IncompleteDirections)
	if verbose {
		usage := llmUsage(attempt.Usage)
		fmt.Printf("model=%s duration=%s usage: total=%d tokens (uncached_input=%d cache_read=%d cache_write=%d output=%d reasoning=%d)\n",
			attempt.Model, attempt.FinishedAt.Sub(attempt.StartedAt).Round(time.Millisecond), usage.Total(), usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning)
	}
	return 0
}

func llmUsage(u *state.Usage) llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	return llm.Usage{UncachedInput: u.UncachedInput, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, Reasoning: u.Reasoning}
}

func sinkExcluded(excluded []store.DraftExcluded) []sink.ExcludedFile {
	out := make([]sink.ExcludedFile, 0, len(excluded))
	for _, e := range excluded {
		out = append(out, sink.ExcludedFile{Path: e.Path, Reason: e.Reason})
	}
	return out
}
