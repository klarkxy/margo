package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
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
	case "pr":
		return runPR(args[1:])
	case "drafts":
		return runDrafts(args[1:])
	case "post":
		return runPost(args[1:])
	case "discard":
		return runDiscard(args[1:])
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
  margo pr <owner/repo#N | PR URL> [-v] [--model ID] [--effort LEVEL] [--verify independent|fork]
  margo drafts [draft ID]
  margo post <draft ID> [--drop finding-id[,finding-id...]] [--yes]
  margo discard <draft ID>
  margo models
  margo doctor [model]

With no command, margo review is implied.
`)
}

func interspersedFlagArgs(args []string, valueFlags map[string]bool) []string {
	flags := make([]string, 0, len(args))
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && strings.HasPrefix(arg, "-") {
			flags = append(flags, arg)
			name := strings.TrimLeft(arg, "-")
			hasInlineValue := false
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
				hasInlineValue = true
			}
			if !hasInlineValue && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positional = append(positional, arg)
	}
	return append(flags, positional...)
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
