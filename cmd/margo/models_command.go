package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

type modelTargetKind int

const (
	targetGlobal modelTargetKind = iota
	targetRepo
	targetAuthor
)

type modelTarget struct {
	kind  modelTargetKind
	index int
	label string
}

func listToolModelsFiltered(ctx context.Context, cfg store.Config, providerFilter, query string) ([]llm.ProviderModel, error) {
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	multi := len(providers) > 1
	var selected []llm.Provider
	for _, p := range providers {
		if providerFilter == "" || strings.EqualFold(p.Name, providerFilter) {
			selected = append(selected, p)
		}
	}
	if providerFilter != "" && len(selected) == 0 {
		return nil, fmt.Errorf("unknown provider %q", providerFilter)
	}
	type providerResult struct {
		provider llm.Provider
		models   []llm.ProviderModel
		err      error
	}
	results := make([]providerResult, len(selected))
	var wg sync.WaitGroup
	for i, provider := range selected {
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

	q := strings.ToLower(strings.TrimSpace(query))
	var all []llm.ProviderModel
	var firstErr error
	var warnings []string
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
			if m.ProviderRejectsTools() {
				continue
			}
			if multi || res.provider.Name == "" || strings.Contains(m.ID, "/") {
				m.ID = llm.FormatModelSelection(res.provider.Name, m.ID)
			}
			if q != "" && !strings.Contains(strings.ToLower(m.ID), q) {
				continue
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

func resolveAuthorTarget(cfg *store.Config, raw string) (modelTarget, error) {
	login := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if login == "" || strings.ContainsAny(login, " \t\r\n/") {
		return modelTarget{}, fmt.Errorf("--author value %q is not a valid GitHub login", raw)
	}
	for i := range cfg.People {
		if strings.EqualFold(cfg.People[i].Login, login) {
			return modelTarget{kind: targetAuthor, index: i, label: "author @" + cfg.People[i].Login}, nil
		}
	}
	cfg.People = append(cfg.People, store.PersonConfig{Login: login})
	return modelTarget{kind: targetAuthor, index: len(cfg.People) - 1, label: "author @" + login}, nil
}

func resolveModelTarget(ctx context.Context, cfg *store.Config, repoValue, authorValue string) (modelTarget, error) {
	if repoValue != "" && authorValue != "" {
		return modelTarget{}, fmt.Errorf("--repo and --author cannot be combined in margo models")
	}
	if authorValue != "" {
		return resolveAuthorTarget(cfg, authorValue)
	}
	if repoValue == "" {
		return modelTarget{kind: targetGlobal, index: -1, label: "global default"}, nil
	}
	isPath := repoValue == "." || pathExists(repoValue)
	if strings.Contains(repoValue, "/") && !isPath {
		if _, _, ok := runner.SplitRepoName(repoValue); !ok {
			return modelTarget{}, fmt.Errorf("--repo value %q is not owner/repo", repoValue)
		}
		if !store.ValidRepoName(repoValue) {
			return modelTarget{}, fmt.Errorf("invalid repository %q", repoValue)
		}
		if matches := store.RepoIndices(*cfg, repoValue); len(matches) > 1 {
			return modelTarget{}, fmt.Errorf("conflicting repository indices %v", matches)
		} else if len(matches) == 1 {
			i := matches[0]
			return modelTarget{kind: targetRepo, index: i, label: "repo " + cfg.Repos[i].Name}, nil
		}
		newEntry := store.RepoConfig{Name: repoValue}
		if owner, _, ok := strings.Cut(strings.TrimSpace(repoValue), "/"); ok && !cfg.Watch.HasOwner(owner) {
			newEntry.SetWatchMode(store.RepoWatchInclude)
		}
		cfg.Repos = append(cfg.Repos, newEntry)
		return modelTarget{kind: targetRepo, index: len(cfg.Repos) - 1, label: "repo " + repoValue}, nil
	}
	if !isPath {
		return modelTarget{}, fmt.Errorf("--repo value %q is neither an existing path nor owner/repo", repoValue)
	}
	_, repoName, _, err := runner.ResolveLocalRepoIdentity(ctx, *cfg, repoValue)
	if err != nil {
		return modelTarget{}, err
	}
	if repoName == "" {
		return modelTarget{}, fmt.Errorf("--repo path %q has no GitHub remote", repoValue)
	}
	if matches := store.RepoIndices(*cfg, repoName); len(matches) > 1 {
		return modelTarget{}, fmt.Errorf("conflicting repository indices %v", matches)
	} else if len(matches) == 1 {
		i := matches[0]
		return modelTarget{kind: targetRepo, index: i, label: "repo " + cfg.Repos[i].Name}, nil
	}
	newEntry := store.RepoConfig{Name: repoName}
	if owner, _, ok := strings.Cut(strings.TrimSpace(repoName), "/"); ok && !cfg.Watch.HasOwner(owner) {
		newEntry.SetWatchMode(store.RepoWatchInclude)
	}
	cfg.Repos = append(cfg.Repos, newEntry)
	return modelTarget{kind: targetRepo, index: len(cfg.Repos) - 1, label: "repo " + repoName}, nil
}

func concreteModelBareKey(cfg store.Config, model, canon string) string {
	if trimmed, ok := strings.CutPrefix(model, "//"); ok {
		return trimmed
	}
	if canon != "" {
		if prefix, rest, ok := strings.Cut(canon, "/"); ok && prefix != "" && rest != "" {
			if prefix == store.LocalMagpieProviderName && len(cfg.Providers) == 0 {
				return rest
			}
			for _, p := range cfg.Providers {
				if p.Name == prefix {
					return rest
				}
			}
		}
	}
	return model
}

func applyConcreteModelSettings(cfg *store.Config, model, protocol string, effort *string, maxConcurrency *int) string {
	if cfg.Models == nil {
		cfg.Models = map[string]store.ModelSettings{}
	}
	canon := store.CanonicalModelEndpoint(*cfg, model)
	bare := concreteModelBareKey(*cfg, model, canon)
	isDoubleSlash := strings.HasPrefix(model, "//")
	// Do not migrate an escaped //vendor/x key onto bare vendor/x when vendor
	// is another configured provider, which would move settings across providers.
	bareCollides := bare != "" && bare != model &&
		store.ValidateModelSelection(*cfg, bare) == nil &&
		store.CanonicalModelEndpoint(*cfg, bare) != canon

	// Pick a storage key visible to both LookupModelSettings (selection, bare)
	// and ModelConcurrency (selection, canon, bare). Avoid moving an existing
	// bare key to canon (which breaks bare LookupModelSettings) or creating a
	// canon key that shadows an existing bare key's protocol/effort. For //
	// selections, store under bare only when bare does not collide with another
	// configured provider.
	var settingsKey string
	switch {
	case isDoubleSlash:
		if bare != "" && !bareCollides {
			settingsKey = bare
		} else {
			settingsKey = model
		}
	case func() bool { _, ok := cfg.Models[model]; return ok }():
		settingsKey = model
	case bare != "" && !bareCollides && func() bool { _, ok := cfg.Models[bare]; return ok }():
		settingsKey = bare
	case canon != "" && func() bool { _, ok := cfg.Models[canon]; return ok }():
		// Only reuse canon when the caller already passed canon or a qualified
		// form; bare callers would miss canon in LookupModelSettings.
		if model == canon {
			settingsKey = canon
		} else {
			settingsKey = model
		}
	default:
		settingsKey = model
		if settingsKey == "" {
			settingsKey = canon
		}
	}

	ms := cfg.Models[settingsKey]
	if isDoubleSlash && !bareCollides && settingsKey != model {
		if legacy, ok := cfg.Models[model]; ok {
			if ms.Protocol == "" {
				ms.Protocol = legacy.Protocol
			}
			if ms.Effort == "" {
				ms.Effort = legacy.Effort
			}
			if ms.IdleTimeout == "" {
				ms.IdleTimeout = legacy.IdleTimeout
			}
			if ms.MaxConcurrency == 0 {
				ms.MaxConcurrency = legacy.MaxConcurrency
			}
			if ms.ContextWindow == 0 {
				ms.ContextWindow = legacy.ContextWindow
			}
			if ms.MaxOutput == 0 {
				ms.MaxOutput = legacy.MaxOutput
			}
			delete(cfg.Models, model)
		}
	}
	if strings.EqualFold(protocol, "auto") {
		ms.Protocol = ""
	} else if protocol != "" {
		ms.Protocol = protocol
	}
	if effort != nil {
		e := strings.TrimSpace(*effort)
		if strings.EqualFold(e, "default") || strings.EqualFold(e, "auto") {
			ms.Effort = ""
		} else {
			ms.Effort = e
		}
	}
	if maxConcurrency != nil {
		ms.MaxConcurrency = *maxConcurrency
		if *maxConcurrency == 0 {
			siblings := []string{model, canon}
			if !bareCollides {
				siblings = append(siblings, bare)
			}
			for _, sibling := range siblings {
				if sibling == "" || sibling == settingsKey {
					continue
				}
				if sib, ok := cfg.Models[sibling]; ok && sib.MaxConcurrency > 0 {
					sib.MaxConcurrency = 0
					if sib == (store.ModelSettings{}) {
						delete(cfg.Models, sibling)
					} else {
						cfg.Models[sibling] = sib
					}
				}
			}
		}
	}
	if ms == (store.ModelSettings{}) {
		delete(cfg.Models, settingsKey)
		if len(cfg.Models) == 0 {
			cfg.Models = nil
		}
	} else {
		cfg.Models[settingsKey] = ms
	}
	return settingsKey
}

func saveConcreteModelSettings(cfg store.Config, revision, model, protocol string, effort *string, maxConcurrency *int) error {
	settingsKey := applyConcreteModelSettings(&cfg, model, protocol, effort, maxConcurrency)
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		return err
	}
	configPath, err := store.ConfigPath()
	if err != nil {
		configPath = "config.json"
	}
	fmt.Printf("model settings saved: %s (in %s)\n", settingsKey, configPath)
	return nil
}

func saveModelSelection(cfg store.Config, revision string, target modelTarget, model, protocol, effort string, maxConcurrency *int) error {
	switch target.kind {
	case targetRepo:
		cfg.Repos[target.index].Model = model
		if effort != "" {
			cfg.Repos[target.index].Effort = effort
		}
	case targetAuthor:
		cfg.People[target.index].Model = model
		if effort != "" {
			cfg.People[target.index].Effort = effort
		}
	default:
		cfg.Model = model
		if effort != "" {
			cfg.Effort = effort
		}
	}
	if protocol != "" || maxConcurrency != nil {
		applyConcreteModelSettings(&cfg, model, protocol, nil, maxConcurrency)
	}
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		return err
	}
	configPath, err := store.ConfigPath()
	if err != nil {
		configPath = "config.json"
	}
	if target.kind != targetGlobal {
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
	modelFlag := fs.String("model", "", "concrete model ID or provider/model ID to configure per-model settings without changing default/repo/author selection")
	repoFlag := fs.String("repo", "", "owner/repo or repository path to configure")
	authorFlag := fs.String("author", "", "GitHub author login to configure")
	filterFlag := fs.String("filter", "", "case-insensitive substring to filter listed models")
	providerFlag := fs.String("provider", "", "filter listed models to a specific provider")
	protocolFlag := fs.String("protocol", "", "optional protocol override for this model (auto, openai-chat, openai-responses, anthropic)")
	effortFlag := fs.String("effort", "", "optional effort override (low, medium, high)")
	concurrencyFlag := fs.Int("max-concurrency", 0, "optional cap on concurrent workers for this model (0 restores unlimited)")
	jsonOut := fs.Bool("json", false, "write JSON model list")
	valueFlags := map[string]bool{"set": true, "model": true, "repo": true, "author": true, "filter": true, "provider": true, "protocol": true, "effort": true, "max-concurrency": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	query := strings.TrimSpace(*filterFlag)
	var setRequested, modelRequested, protocolRequested, effortRequested bool
	var maxConcurrency *int
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "set":
			setRequested = true
		case "model":
			modelRequested = true
		case "protocol":
			protocolRequested = true
		case "effort":
			effortRequested = true
		case "max-concurrency":
			maxConcurrency = concurrencyFlag
		}
	})
	if maxConcurrency != nil && *maxConcurrency < 0 {
		fmt.Fprintln(os.Stderr, "--max-concurrency must not be negative")
		return 2
	}
	if modelRequested {
		if setRequested || *repoFlag != "" || *authorFlag != "" || query != "" || *jsonOut {
			fmt.Fprintln(os.Stderr, "--model cannot be combined with --set, --repo, --author, --filter, or --json")
			return 2
		}
		if !protocolRequested && !effortRequested && maxConcurrency == nil {
			fmt.Fprintln(os.Stderr, "--model requires at least one of --max-concurrency, --protocol, or --effort")
			return 2
		}
	}
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if modelRequested {
		modelSel := strings.TrimSpace(*modelFlag)
		if modelSel == "" {
			fmt.Fprintln(os.Stderr, "--model must not be empty")
			return 2
		}
		if store.IsPoolSyntax(modelSel) {
			fmt.Fprintln(os.Stderr, "--model applies to concrete models, not @pool references")
			return 2
		}
		providers, err := llm.ProvidersForConfig(ctx, cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if _, _, err := llm.ResolveModel(modelSel, providers); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		proto := strings.ToLower(strings.TrimSpace(*protocolFlag))
		if protocolRequested {
			switch proto {
			case "", "auto", store.ProtocolOpenAIChat, store.ProtocolOpenAIResponses, store.ProtocolAnthropic:
			default:
				fmt.Fprintf(os.Stderr, "unsupported --protocol %q (use auto, %s, %s, or %s)\n", *protocolFlag, store.ProtocolOpenAIChat, store.ProtocolOpenAIResponses, store.ProtocolAnthropic)
				return 2
			}
		}
		var effortPtr *string
		if effortRequested {
			e := strings.ToLower(strings.TrimSpace(*effortFlag))
			switch e {
			case "", "default", "auto", "low", "medium", "high":
				effortPtr = &e
			default:
				fmt.Fprintf(os.Stderr, "invalid --effort %q (use default, low, medium, or high)\n", *effortFlag)
				return 2
			}
		}
		if err := saveConcreteModelSettings(cfg, revision, modelSel, proto, effortPtr, maxConcurrency); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	target, err := resolveModelTarget(ctx, &cfg, *repoFlag, *authorFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if setRequested {
		if query != "" {
			fmt.Fprintln(os.Stderr, "--filter cannot be combined with --set")
			return 2
		}
		providers, err := llm.ProvidersForConfig(ctx, cfg)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if store.IsPoolSyntax(*setFlag) {
			if strings.TrimSpace(*protocolFlag) != "" || maxConcurrency != nil {
				fmt.Fprintln(os.Stderr, "--protocol and --max-concurrency apply to concrete models, not @pool references")
				return 2
			}
			members, _, _, perr := store.ExpandModelCandidates(cfg, *setFlag)
			if perr != nil {
				fmt.Fprintln(os.Stderr, perr)
				return 2
			}
			for _, member := range members {
				if _, _, err := llm.ResolveModel(member, providers); err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 2
				}
			}
		} else if _, _, err := llm.ResolveModel(*setFlag, providers); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if err := saveModelSelection(cfg, revision, target, *setFlag, strings.TrimSpace(*protocolFlag), strings.TrimSpace(*effortFlag), maxConcurrency); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	models, err := listToolModelsFiltered(ctx, cfg, strings.TrimSpace(*providerFlag), query)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *jsonOut {
		if models == nil {
			models = []llm.ProviderModel{}
		}
		data, _ := json.MarshalIndent(map[string]any{"models": models}, "", "  ")
		fmt.Println(string(data))
		return 0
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
	if err := saveModelSelection(cfg, revision, target, models[choice-1].ID, strings.TrimSpace(*protocolFlag), strings.TrimSpace(*effortFlag), maxConcurrency); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
