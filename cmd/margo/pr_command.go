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
	backend := fsFlag(fs)
	verbose := fs.Bool("v", false, "verbose output")
	asJSON := fs.Bool("json", false, "write JSON")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "active review time limit")
	intensityFlag := fs.String("intensity", "", "review intensity: light, medium, or heavy")
	queue := fs.Bool("queue", false, "queue review in margo serve and exit")
	full := fs.Bool("full", false, "force a full review")
	fresh := fs.Bool("fresh", false, "ignore any saved review checkpoint and start from scratch")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{"model": true, "effort": true, "plan": true, "timeout": true, "intensity": true, "fs": true})); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: margo pr <owner/repo#N | PR URL> [--fs BACKEND] [--json] [--model ID] [--effort LEVEL] [--plan survey|groups] [--intensity light|medium|heavy] [--timeout DURATION] [--full] [--fresh] [--queue] [-v]")
		return 2
	}
	ref := fs.Arg(0)
	owner, repo, number, err := gh.ParseRef(ref)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *queue && *backend == "layerfs-strict" {
		fmt.Fprintln(os.Stderr, "--fs=layerfs-strict cannot be used with --queue")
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
		Model: *modelFlag, Effort: *effortFlag, Plan: *planFlag,
		Timeout: *timeoutFlag, Full: *full, Fresh: *fresh, Intensity: *intensityFlag, FSBackend: *backend,
	}
	if err := runner.ValidatePRRequest(cfg, req); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	params := state.ReviewParams{Model: *modelFlag, Effort: *effortFlag, Plan: *planFlag, Timeout: *timeoutFlag, Full: *full, Fresh: *fresh, Intensity: *intensityFlag, FSBackend: *backend}

	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if req.FSBackend == "layerfs-strict" {
		gitx.SetGitHubUser(cfg.GitHub.User)
		// Populate HasPostedDraft from the running service (per-PR view) or
		// read-only local PR state so who: requested rules stay accurate beyond
		// the newest 200 drafts and without matching untracked drafts. Keep Me
		// scoped to local config / local GitHub client VerifyIdentity instead of
		// borrowing the daemon's active identity.
		prKey := state.NewPRKey(owner, repo, number)
		hasPostedResolved := false
		if client, derr := api.DiscoverContext(ctx); derr == nil {
			if pv, perr := client.PR(ctx, prKey); perr == nil && pv.HasPostedDraft != nil {
				req.HasPostedDraft = pv.Tracked && *pv.HasPostedDraft
				req.HasPostedDraftKnown = true
				hasPostedResolved = true
			}
		}
		if !hasPostedResolved {
			if stateDir, serr := store.StateDir(); serr == nil {
				if tracked, posted, ferr := state.ReadPRFacts(stateDir, prKey); ferr == nil {
					req.HasPostedDraft = tracked && posted
					req.HasPostedDraftKnown = true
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
		return printLocalResult(pr.Review, pr.Model, false, *asJSON, false, *verbose, sink.ReportLanguage(pr.Language))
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
	meta := sink.Metadata{Model: attempt.Model, Usage: llmUsage(attempt.Usage), Assessment: finding.CloneAssessment(draft.ForReport().Assessment), Excluded: sinkExcluded(draft.Excluded), IncompleteDirections: draft.IncompleteDirections, Coverage: store.CloneCoverageSummary(draft.Coverage), Warnings: draft.Warnings, LogDir: attempt.LogDir}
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
	l := sink.ReportLanguage(draft.Language)
	fmt.Printf("%s: %s\n\n", l.Text("Draft saved", "草稿已保存", "下書きを保存しました"), draft.ID)
	fmt.Print(preview)
	if len(draft.Rechecks) > 0 {
		fmt.Printf("\n%s:\n", l.Text("Rechecks", "复核结果", "再確認の結果"))
		for _, recheck := range draft.Rechecks {
			fmt.Printf("- %s %s: %s %s\n", l.RecheckStatus(recheck.Status), recheck.ID, recheck.Title, recheck.Note)
		}
	}
	fmt.Printf("\n%s: margo post %s\n", l.Text("Post with", "发布命令", "投稿コマンド"), draft.ID)
	printExcluded(l, excludedOutsideCoverage(sinkExcluded(draft.Excluded), meta.Coverage))
	printIncompleteDirections(l, directionsOutsideCoverage(draft.IncompleteDirections, meta.Coverage))
	if preview == "" {
		if cov := l.CoverageTerminal(meta.Coverage); cov != "" {
			fmt.Print(cov)
		}
	}
	printWarnings(l, draft.Warnings)
	if verbose {
		usage := llmUsage(attempt.Usage)
		fmt.Printf("model=%s duration=%s %s: total=%d tokens (uncached_input=%d cache_read=%d cache_write=%d output=%d reasoning=%d)\n",
			attempt.Model, attempt.FinishedAt.Sub(attempt.StartedAt).Round(time.Millisecond), l.Text("usage", "用量", "使用量"), usage.Total(), usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning)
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
