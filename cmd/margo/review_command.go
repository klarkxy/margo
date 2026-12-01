package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type reviewOptions struct {
	Model       string
	Effort      string
	Plan        string
	ModelSource string
	IdleTimeout time.Duration
	Timeout     time.Duration
}

func resolvePlan(configPlan, flagPlan string) string {
	plan := configPlan
	if flagPlan != "" {
		plan = flagPlan
	}
	if plan == "" {
		plan = "survey"
	}
	return plan
}

func executeReview(ctx context.Context, cfg store.Config, opts reviewOptions, input *source.ReviewInput) (review.Result, error) {
	fmt.Fprintf(os.Stderr, "model: %s (%s)\n", opts.Model, opts.ModelSource)
	resolved, err := llm.ClientForModel(ctx, cfg, opts.Model)
	if err != nil {
		return review.Result{}, err
	}
	return review.Run(ctx, review.Options{
		Input:         input,
		Client:        resolved.Client,
		Model:         resolved.Model,
		Effort:        opts.Effort,
		Language:      cfg.Language,
		Plan:          opts.Plan,
		Concurrency:   cfg.Concurrency,
		ContextWindow: resolved.ContextWindow,
		IdleTimeout:   opts.IdleTimeout,
		Timeout:       opts.Timeout,
	})
}

func printExcluded(excluded []sink.ExcludedFile) {
	if len(excluded) == 0 {
		return
	}
	fmt.Println("Not reviewed:")
	for _, f := range excluded {
		if f.Reason == "agent failed" {
			fmt.Printf("Not reviewed (agent failed): %s\n", f.Path)
		} else {
			fmt.Printf("- %s: %s\n", f.Path, f.Reason)
		}
	}
}

func printIncompleteDirections(directions []string) {
	if len(directions) == 0 {
		return
	}
	fmt.Println("Incomplete directions:")
	for _, d := range directions {
		fmt.Printf("- %s\n", d)
	}
}

func printFailures(result review.Result) {
	for _, failure := range result.Failures {
		fmt.Fprintf(os.Stderr, "%s failed for group %d: %s\n", failure.Agent, failure.Group, failure.Error)
	}
}

func printVerboseReview(result review.Result) {
	fmt.Printf("log artifacts: %s\n", result.LogDir)
	fmt.Printf("usage: input=%d cache_read=%d cache_write=%d output=%d reasoning=%d cache_hit_rate=%.1f%% duration=%s\n",
		result.Usage.UncachedInput, result.Usage.CacheRead, result.Usage.CacheWrite, result.Usage.Output, result.Usage.Reasoning, result.Usage.CacheHitRate()*100, result.Duration.Round(time.Millisecond))
}

func runReview(args []string) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	base := fs.String("base", "", "base revision")
	head := fs.String("head", "", "head revision")
	asJSON := fs.Bool("json", false, "write JSON")
	asMarkdown := fs.Bool("md", false, "write Markdown")
	verbose := fs.Bool("v", false, "verbose output")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "whole review timeout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *asJSON && *asMarkdown {
		fmt.Fprintln(os.Stderr, "--json and --md cannot be used together")
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	repoEntry, err := matchRepoEntryForReview(ctx, cfg, cwd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	settings, err := store.ResolveRun(cfg, repoEntry, store.RunFlags{Model: *modelFlag, Effort: *effortFlag, Timeout: *timeoutFlag})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	reviewOpts := reviewOptions{Model: settings.Model, Effort: settings.Effort, Plan: resolvePlan(cfg.Plan, *planFlag), ModelSource: settings.ModelSource, IdleTimeout: settings.IdleTimeout, Timeout: settings.Timeout}
	input, cleanup, err := source.Prepare(ctx, source.Options{Base: *base, Head: *head})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cleanup()
	result, err := executeReview(ctx, cfg, reviewOpts, input)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if result.LogDir != "" {
			fmt.Fprintf(os.Stderr, "log artifacts: %s\n", result.LogDir)
		}
		return 1
	}
	meta := sink.Metadata{Model: reviewOpts.Model, Effort: reviewOpts.Effort, Usage: result.Usage, Excluded: result.Excluded, IncompleteDirections: result.IncompleteDirections, LogDir: result.LogDir}
	switch {
	case *asJSON:
		payload := struct {
			Findings []finding.Finding `json:"findings"`
			Metadata sink.Metadata     `json:"metadata"`
		}{Findings: result.Findings, Metadata: meta}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(string(data))
	case *asMarkdown:
		fmt.Print(sink.Markdown(result.Findings, meta))
	default:
		fmt.Print(sink.Terminal(result.Findings, *verbose, result.IncompleteDirections...))
		printExcluded(result.Excluded)
	}
	printFailures(result)
	if *verbose {
		printVerboseReview(result)
	}
	return 0
}
