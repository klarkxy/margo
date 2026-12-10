package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

type modelTarget struct {
	index int
	label string
}

func listToolModels(ctx context.Context, cfg store.Config) ([]llm.ProviderModel, error) {
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	type providerResult struct {
		provider llm.Provider
		models   []llm.ProviderModel
		err      error
	}
	results := make([]providerResult, len(providers))
	var wg sync.WaitGroup
	for i, provider := range providers {
		wg.Add(1)
		go func(idx int, prov llm.Provider) {
			defer wg.Done()
			pCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			models, err := llm.ListProviderModels(pCtx, prov, false)
			results[idx] = providerResult{provider: prov, models: models, err: err}
		}(i, provider)
	}
	wg.Wait()

	var all []llm.ProviderModel
	var firstErr error
	var warnings []string
	multi := len(providers) > 1
	for _, res := range results {
		if res.err != nil {
			if firstErr == nil {
				firstErr = res.err
			}
			name := res.provider.Name
			if name == "" {
				name = "default"
			}
			warnings = append(warnings, fmt.Sprintf("%s: %v", name, res.err))
			continue
		}
		for _, m := range res.models {
			if m.ToolCall != nil && !*m.ToolCall {
				continue
			}
			if multi || res.provider.Name == "" || strings.Contains(m.ID, "/") {
				m.ID = llm.FormatModelSelection(res.provider.Name, m.ID)
			}
			all = append(all, m)
		}
	}
	if len(all) == 0 && firstErr != nil {
		return nil, firstErr
	}
	for _, w := range warnings {
		fmt.Fprintf(os.Stderr, "warning: failed to list models from %s\n", w)
	}
	return all, nil
}

func resolveModelTarget(ctx context.Context, cfg *store.Config, value string) (modelTarget, error) {
	if value == "" {
		return modelTarget{index: -1, label: "global default"}, nil
	}
	isPath := value == "." || pathExists(value)
	if strings.Contains(value, "/") && !isPath {
		if _, _, ok := runner.SplitRepoName(value); !ok {
			return modelTarget{}, fmt.Errorf("--repo value %q is not owner/repo", value)
		}
		for i := range cfg.Repos {
			if strings.EqualFold(cfg.Repos[i].Name, value) {
				return modelTarget{index: i, label: "repo " + cfg.Repos[i].Name}, nil
			}
		}
		cfg.Repos = append(cfg.Repos, store.RepoConfig{Name: value})
		return modelTarget{index: len(cfg.Repos) - 1, label: "repo " + value}, nil
	}
	if !isPath {
		return modelTarget{}, fmt.Errorf("--repo value %q is neither an existing path nor owner/repo", value)
	}
	top, err := runner.GitTopLevel(ctx, value)
	if err != nil {
		return modelTarget{}, err
	}
	top = filepath.Clean(top)
	for i := range cfg.Repos {
		if cfg.Repos[i].Path != "" && runner.SameRepoPath(cfg.Repos[i].Path, top) {
			label := cfg.Repos[i].Name
			if label == "" {
				label = cfg.Repos[i].Path
			}
			return modelTarget{index: i, label: "repo " + label}, nil
		}
	}
	remotes, err := runner.GitRemoteEntries(ctx, top)
	if err != nil {
		return modelTarget{}, err
	}
	name := ""
	for _, remote := range remotes {
		if owner, repo, ok := gh.ParseRemote(remote.URL); ok {
			name = owner + "/" + repo
			break
		}
	}
	cfg.Repos = append(cfg.Repos, store.RepoConfig{Path: top, Name: name})
	label := name
	if label == "" {
		label = top
	}
	return modelTarget{index: len(cfg.Repos) - 1, label: "repo " + label}, nil
}

func saveModelSelection(cfg store.Config, revision string, target modelTarget, model string) error {
	if target.index >= 0 {
		cfg.Repos[target.index].Model = model
	} else {
		cfg.Model = model
	}
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		return err
	}
	configPath, err := store.ConfigPath()
	if err != nil {
		configPath = "config.json"
	}
	if target.index >= 0 {
		fmt.Printf("model saved: %s (%s in %s)\n", model, target.label, configPath)
	} else {
		fmt.Printf("default model saved: %s (global default in %s)\n", model, configPath)
	}
	return nil
}

func runModels(args []string) int {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	setFlag := fs.String("set", "", "model ID or provider/model ID to save without listing models")
	repoFlag := fs.String("repo", "", "owner/repo or repository path to configure")
	if err := fs.Parse(args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	var setRequested bool
	fs.Visit(func(f *flag.Flag) { setRequested = setRequested || f.Name == "set" })
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	target, err := resolveModelTarget(ctx, &cfg, *repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if setRequested {
		providers, err := llm.ProvidersForConfig(ctx, cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if _, _, err := llm.ResolveModel(*setFlag, providers); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err := saveModelSelection(cfg, revision, target, *setFlag); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	models, err := listToolModels(ctx, cfg)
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
	if err := saveModelSelection(cfg, revision, target, models[choice-1].ID); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
