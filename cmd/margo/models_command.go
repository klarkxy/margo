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
			for _, p := range cfg.Providers {
				if p.Name == prefix {
					return rest
				}
			}
		}
	}
	return model
}

func applyConcreteModelSettings(cfg *store.Config, model, protocol string, effort *string, maxConcurrency, maxPRConcurrency *int) string {
	canon := store.CanonicalModelEndpoint(*cfg, model)
	bare := concreteModelBareKey(*cfg, model, canon)
	isDoubleSlash := strings.HasPrefix(model, "//")
	// Do not migrate an escaped //vendor/x key onto bare vendor/x when vendor
	// is another configured provider, which would move settings across providers.
	bareCollides := bare != "" && bare != model &&
		store.ValidateModelSelection(*cfg, bare) == nil &&
		store.CanonicalModelEndpoint(*cfg, bare) != canon

	// A bare key can be the fallback for multiple providers. Only an explicit
	// edit of that key may change it, including when clearing an override.
	settingsKey := model
	ms, exists := cfg.Models[model]
	_, hasFallback := cfg.Models[bare]
	clearing := (maxConcurrency != nil && *maxConcurrency == 0) || (maxPRConcurrency != nil && *maxPRConcurrency == 0)
	if !clearing && !bareCollides && bare != model &&
		isDoubleSlash && exists && !hasFallback && len(cfg.Providers) == 1 {
		// Migrating a legacy //ID to a bare ID is safe only with one provider.
		settingsKey = bare
		delete(cfg.Models, model)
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
	if maxConcurrency != nil || maxPRConcurrency != nil {
		// A new //ID limit belongs to the first provider's bucket, and if canon
		// already carries the same requested limit field, keep updating canon
		// instead of writing a shadowed limit onto bare after migration.
		// Keep explicitly stored //ID overrides addressable for removal even
		// when canon carries a different limit field.
		canonEntry := cfg.Models[canon]
		canonHasRequestedLimit := model != canon && ((maxConcurrency != nil && canonEntry.MaxConcurrency > 0) ||
			(maxPRConcurrency != nil && canonEntry.MaxPRConcurrency > 0))
		msHasRequestedLimit := (maxConcurrency != nil && ms.MaxConcurrency > 0) ||
			(maxPRConcurrency != nil && ms.MaxPRConcurrency > 0)
		clearingExplicitOverride := (maxConcurrency != nil && *maxConcurrency == 0 && ms.MaxConcurrency > 0) ||
			(maxPRConcurrency != nil && *maxPRConcurrency == 0 && ms.MaxPRConcurrency > 0)
		if isDoubleSlash && !bareCollides && model != canon && !clearingExplicitOverride &&
			((settingsKey == model && !msHasRequestedLimit) || canonHasRequestedLimit) {
			if settingsKey != canon {
				putModelSettings(cfg, settingsKey, ms)
			}
			settingsKey = canon
			ms = cfg.Models[canon]
		}
		if maxConcurrency != nil {
			ms.MaxConcurrency = *maxConcurrency
		}
		if maxPRConcurrency != nil {
			ms.MaxPRConcurrency = *maxPRConcurrency
		}
	}
	putModelSettings(cfg, settingsKey, ms)
	return settingsKey
}

func putModelSettings(cfg *store.Config, settingsKey string, ms store.ModelSettings) {
	if ms == (store.ModelSettings{}) {
		delete(cfg.Models, settingsKey)
		if len(cfg.Models) == 0 {
			cfg.Models = nil
		}
	} else {
		if cfg.Models == nil {
			cfg.Models = map[string]store.ModelSettings{}
		}
		cfg.Models[settingsKey] = ms
	}
}

func reportInheritedConcurrency(cfg store.Config, model string, requested, requestedPR *int) {
	ms := store.ResolveModelSettings(cfg, model)
	if requested != nil && *requested == 0 && ms.MaxConcurrency > 0 {
		msg := helpText{
			"warning: %q still has an inherited concurrency limit of %d from models[%q].\n",
			"警告：%q 仍受继承的并发上限 %d 约束，来源为 models[%q]。\n",
			"警告: %q には同時実行数の上限 %d が models[%q] から引き続き継承されます。\n",
		}
		fmt.Fprintf(os.Stderr, msg[cliHelpLanguage()], model, ms.MaxConcurrency, ms.ConcurrencyKey)
	}
	if requestedPR != nil && *requestedPR == 0 && ms.MaxPRConcurrency > 0 {
		msg := helpText{
			"warning: %q still has an inherited PR concurrency limit of %d from models[%q].\n",
			"警告：%q 仍受继承的 PR 并发上限 %d 约束，来源为 models[%q]。\n",
			"警告: %q には同時 PR 数の上限 %d が models[%q] から引き続き継承されます。\n",
		}
		fmt.Fprintf(os.Stderr, msg[cliHelpLanguage()], model, ms.MaxPRConcurrency, ms.PRConcurrencyKey)
	}
}

func saveConcreteModelSettings(cfg store.Config, revision, model, protocol string, effort *string, maxConcurrency, maxPRConcurrency *int) error {
	settingsKey := applyConcreteModelSettings(&cfg, model, protocol, effort, maxConcurrency, maxPRConcurrency)
	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		return err
	}
	configPath, err := store.ConfigPath()
	if err != nil {
		configPath = "config.json"
	}
	fmt.Printf("model settings saved: %s (in %s)\n", settingsKey, configPath)
	reportInheritedConcurrency(cfg, model, maxConcurrency, maxPRConcurrency)
	return nil
}

func saveModelSelection(cfg store.Config, revision string, target modelTarget, model, protocol, effort string, maxConcurrency, maxPRConcurrency *int) error {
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
	if protocol != "" || maxConcurrency != nil || maxPRConcurrency != nil {
		applyConcreteModelSettings(&cfg, model, protocol, nil, maxConcurrency, maxPRConcurrency)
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
	reportInheritedConcurrency(cfg, model, maxConcurrency, maxPRConcurrency)
	return nil
}

func init() {
	helpFlagText["models/max-concurrency"] = helpText{
		"Cap concurrent workers for this model. 0 clears this override. Inherited and global worker limits still apply.",
		"设置此模型的并发工作数上限。0 清除当前覆盖，继承的上限和全局工作数上限仍生效。",
		"モデルの同時ワーカー数の上限。0 で個別設定を解除します。継承した上限と全体の上限は引き続き適用されます。",
	}
	helpFlagText["models/max-pr-concurrency"] = helpText{
		"Cap concurrent primary PRs for this model. 0 clears this override. Inherited and global concurrency limits still apply.",
		"设置此模型的主 PR 并发上限。0 清除当前覆盖，继承的上限和全局并发上限仍生效。",
		"モデルの同時メイン PR 数の上限。0 で個別設定を解除します。継承した上限と全体の上限は引き続き適用されます。",
	}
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
	concurrencyFlag := fs.Int("max-concurrency", 0, helpFlagText["models/max-concurrency"][helpEnglish])
	prConcurrencyFlag := fs.Int("max-pr-concurrency", 0, helpFlagText["models/max-pr-concurrency"][helpEnglish])
	jsonOut := fs.Bool("json", false, "write JSON model list")
	valueFlags := map[string]bool{"set": true, "model": true, "repo": true, "author": true, "filter": true, "provider": true, "protocol": true, "effort": true, "max-concurrency": true, "max-pr-concurrency": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	query := strings.TrimSpace(*filterFlag)
	var setRequested, modelRequested, protocolRequested, effortRequested bool
	var maxConcurrency, maxPRConcurrency *int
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
		case "max-pr-concurrency":
			maxPRConcurrency = prConcurrencyFlag
		}
	})
	if maxConcurrency != nil && *maxConcurrency < 0 {
		fmt.Fprintln(os.Stderr, "--max-concurrency must not be negative")
		return 2
	}
	if maxPRConcurrency != nil && *maxPRConcurrency < 0 {
		fmt.Fprintln(os.Stderr, "--max-pr-concurrency must not be negative")
		return 2
	}
	if modelRequested {
		if setRequested || *repoFlag != "" || *authorFlag != "" || query != "" || *jsonOut {
			fmt.Fprintln(os.Stderr, "--model cannot be combined with --set, --repo, --author, --filter, or --json")
			return 2
		}
		if !protocolRequested && !effortRequested && maxConcurrency == nil && maxPRConcurrency == nil {
			fmt.Fprintln(os.Stderr, "--model requires at least one of --max-pr-concurrency, --max-concurrency, --protocol, or --effort")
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
		if err := saveConcreteModelSettings(cfg, revision, modelSel, proto, effortPtr, maxConcurrency, maxPRConcurrency); err != nil {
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
			if strings.TrimSpace(*protocolFlag) != "" || maxConcurrency != nil || maxPRConcurrency != nil {
				fmt.Fprintln(os.Stderr, "--protocol, --max-concurrency, and --max-pr-concurrency apply to concrete models, not @pool references")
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
		if err := saveModelSelection(cfg, revision, target, *setFlag, strings.TrimSpace(*protocolFlag), strings.TrimSpace(*effortFlag), maxConcurrency, maxPRConcurrency); err != nil {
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
	if err := saveModelSelection(cfg, revision, target, models[choice-1].ID, strings.TrimSpace(*protocolFlag), strings.TrimSpace(*effortFlag), maxConcurrency, maxPRConcurrency); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
