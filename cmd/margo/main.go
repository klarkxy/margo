package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		return runReview(args)
	}
	switch args[0] {
	case "review":
		return runReview(args[1:])
	case "models":
		return runModels(args[1:])
	case "doctor":
		return runDoctor(args[1:])
	case "help", "--help", "-h":
		usage()
		return 0
	default:
		if strings.HasPrefix(args[0], "-") {
			return runReview(args)
		}
		fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `Usage:
  margo review [--base REV] [--head REV] [--json|--md] [-v] [--model ID] [--effort LEVEL] [--verify independent|fork]
  margo models
  margo doctor [model]

With no command, margo review is implied.
`)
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
	verifyFlag := fs.String("verify", "", "verification mode: independent or fork")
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
	model := firstNonEmpty(*modelFlag, cfg.Model)
	if model == "" {
		fmt.Fprintln(os.Stderr, "no model configured; run margo models or pass --model")
		return 2
	}
	effort := cfg.Effort
	if *effortFlag != "" {
		effort = *effortFlag
	}
	verify := cfg.Verify
	if *verifyFlag != "" {
		verify = *verifyFlag
	}
	if verify == "" {
		verify = "independent"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	resolved, err := llm.ClientForModel(ctx, cfg, model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	input, cleanup, err := source.Prepare(ctx, source.Options{Base: *base, Head: *head})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cleanup()
	result, err := review.Run(ctx, review.Options{
		Input:         input,
		Client:        resolved.Client,
		Model:         resolved.Model,
		Effort:        effort,
		Language:      cfg.Language,
		VerifyMode:    verify,
		Concurrency:   cfg.Concurrency,
		ContextWindow: resolved.ContextWindow,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprintf(os.Stderr, "log artifacts: %s\n", result.LogDir)
		return 1
	}
	meta := sink.Metadata{Model: model, Effort: effort, Verify: verify, Usage: result.Usage, Excluded: result.Excluded, LogDir: result.LogDir}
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
		fmt.Print(sink.Terminal(result.Findings, *verbose))
		if len(result.Excluded) > 0 {
			fmt.Println("Not reviewed:")
			for _, f := range result.Excluded {
				if f.Reason == "agent failed" {
					fmt.Printf("Not reviewed (agent failed): %s\n", f.Path)
				} else {
					fmt.Printf("- %s: %s\n", f.Path, f.Reason)
				}
			}
		}
	}
	for _, failure := range result.Failures {
		fmt.Fprintf(os.Stderr, "%s failed for group %d: %s\n", failure.Agent, failure.Group, failure.Error)
	}
	if *verbose {
		fmt.Printf("log artifacts: %s\n", result.LogDir)
		fmt.Printf("usage: input=%d cache_read=%d cache_write=%d output=%d reasoning=%d cache_hit_rate=%.1f%% duration=%s\n",
			result.Usage.UncachedInput, result.Usage.CacheRead, result.Usage.CacheWrite, result.Usage.Output, result.Usage.Reasoning, result.Usage.CacheHitRate()*100, result.Duration.Round(time.Millisecond))
	}
	return 0
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func runModels(args []string) int {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	models, err := llm.ListMagpieModels(ctx, providers[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if len(models) == 0 {
		fmt.Fprintln(os.Stderr, "no tool-capable models found")
		return 1
	}
	interactive := false
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		interactive = true
	}
	for i, m := range models {
		fmt.Printf("%2d. %s", i+1, m.ID)
		if m.ContextWindow != 0 {
			fmt.Printf(" (context %d)", m.ContextWindow)
		}
		fmt.Println()
	}
	if !interactive {
		return 0
	}
	fmt.Print("Select a model number (empty to keep current): ")
	var choice int
	if _, err := fmt.Scanln(&choice); err != nil {
		return 0
	}
	if choice < 1 || choice > len(models) {
		fmt.Fprintln(os.Stderr, "invalid selection")
		return 2
	}
	cfg.Model = models[choice-1].ID
	if err := store.SaveConfig(cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("default model saved: %s\n", cfg.Model)
	return 0
}

func runDoctor(args []string) int {
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	model := cfg.Model
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		model = args[0]
	}
	if model == "" {
		fmt.Fprintln(os.Stderr, "no model configured; pass a model or run margo models")
		return 2
	}
	ctx := context.Background()
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	provider, modelID, err := llm.ResolveModel(model, providers)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	results, selected, err := llm.Doctor(ctx, provider, modelID)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("model: %s\nprovider: %s\nselected protocol: %s\n", modelID, provider.Name, selected)
	for _, r := range results {
		fmt.Printf("%s: system=%v tools=%v cache=%v", r.Protocol, r.SystemOK, r.ToolsOK, r.CacheOK)
		if r.Error != "" {
			fmt.Printf(" (%s)", r.Error)
		}
		fmt.Println()
	}
	return 0
}
