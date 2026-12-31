package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func runRepos(args []string) int {
	return runReposIO(args, os.Stdout, os.Stderr)
}

func runReposIO(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return runReposList(nil, stdout, stderr)
	}
	switch args[0] {
	case "list", "ls":
		return runReposList(args[1:], stdout, stderr)
	case "set":
		return runScopedSet("repos", args[1:], stdout, stderr)
	case "clear":
		return runReposClear(args[1:], stdout, stderr)
	default:
		if strings.HasPrefix(args[0], "-") {
			return runReposList(args, stdout, stderr)
		}
		fmt.Fprintf(stderr, "unknown repos subcommand %q\nusage: margo repos [list|set|clear]\n", args[0])
		return 2
	}
}

func runReposList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repos list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	jsonOut := fs.Bool("json", false, "write JSON")
	fs.Usage = func() { fmt.Fprintln(fs.Output(), "usage: margo repos [list] [--json]") }
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	repos := cfg.Repos
	if repos == nil {
		repos = []store.RepoConfig{}
	}
	if *jsonOut {
		data, err := json.MarshalIndent(map[string]any{"repos": repos}, "", "  ")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	if len(repos) == 0 {
		fmt.Fprintln(stdout, "no repositories configured (run: margo repos set <owner/repo|path> ...)")
		return 0
	}
	for _, r := range repos {
		label := r.Name
		if label == "" {
			label = "(unnamed)"
		}
		watchMode := r.EffectiveWatchMode()
		if watchMode == "" {
			if owner, _, ok := strings.Cut(strings.TrimSpace(r.Name), "/"); ok && cfg.Watch.HasOwner(owner) {
				watchMode = "owner"
			} else {
				watchMode = "unconfigured"
			}
		}
		writeScopeRow(stdout, label, r, []string{"watch=" + watchMode})
	}
	return 0
}

func writeScopeRow(stdout io.Writer, label string, r store.RepoConfig, parts []string) {
	if r.Model != "" {
		parts = append(parts, "model="+r.Model)
	}
	if r.Effort != "" {
		parts = append(parts, "effort="+r.Effort)
	}
	if r.Intensity != "" {
		parts = append(parts, "intensity="+r.Intensity)
	}
	if r.Plan != "" {
		parts = append(parts, "plan="+r.Plan)
	}
	if r.Timeout != "" {
		parts = append(parts, "timeout="+r.Timeout)
	}
	if r.IdleTimeout != "" {
		parts = append(parts, "idle_timeout="+r.IdleTimeout)
	}
	if r.Language != "" {
		parts = append(parts, "language="+r.Language)
	}
	if r.TokensPerDay > 0 {
		parts = append(parts, "tokens_per_day="+store.FormatTokenCount(r.TokensPerDay))
	}
	if r.MaxLines > 0 {
		parts = append(parts, "max_lines="+strconv.Itoa(r.MaxLines))
	}
	if r.InlineMinSeverity != "" {
		parts = append(parts, "inline_min_severity="+r.InlineMinSeverity)
	}
	if r.AutoReview != nil {
		parts = append(parts, fmt.Sprintf("auto_review=%t", *r.AutoReview))
	}
	if r.AutoPost != nil {
		parts = append(parts, fmt.Sprintf("auto_post=%t", *r.AutoPost))
	}
	if len(r.GeneratedGlobs) > 0 {
		parts = append(parts, "generated_globs="+strings.Join(r.GeneratedGlobs, ","))
	}
	fmt.Fprintf(stdout, "%-24s  %s\n", label, strings.Join(parts, "  "))
}

func runScopedSet(command string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(command+" set", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var watchFlag, includeForks *string
	if command == "owners" {
		includeForks = fs.String("include-forks", "", "discover forks for this owner: true/on, false/off, or default/inherit")
	} else {
		watchFlag = fs.String("watch", "", "watch mode: include or exclude")
	}
	autoReview := fs.String("auto-review", "", "automatic review fallback after explicit rules: true/on, false/off, or default/inherit")
	modelFlag := fs.String("model", "", "model ID, @pool, or default to clear")
	effortFlag := fs.String("effort", "", "reasoning effort: low, medium, high, or default to clear")
	intensityFlag := fs.String("intensity", "", "review intensity: light, medium, heavy, or default to clear")
	planFlag := fs.String("plan", "", "planning mode: survey, groups, or default to clear")
	timeoutFlag := fs.String("timeout", "", "active review timeout (e.g. 20m, 0s), or default to clear")
	idleTimeoutFlag := fs.String("idle-timeout", "", "model stream idle timeout (e.g. 3m), or default to clear")
	languageFlag := fs.String("language", "", "review language: zh, en, ja, or default to clear")
	tokensPerDayFlag := fs.String("tokens-per-day", "", "daily token budget (e.g. 500k, 2M, 0, unlimited, default)")
	autoPostFlag := fs.String("auto-post", "", "auto-post policy: true/on, false/off, or default/inherit")
	maxLinesFlag := fs.String("max-lines", "", "review-scope line limit for automatic reviews (N), or unlimited/default to clear the override and follow the global limit unless an owner limit applies")
	inlineMinSeverityFlag := fs.String("inline-min-severity", "", "lowest severity that still gets an inline review comment: critical, error, warning, info, none for summary only, or default to clear the override")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: margo %s set %s\n", command, helpPages[fs.Name()].args)
		fs.PrintDefaults()
	}
	valueFlags := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) { valueFlags[f.Name] = true })
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if len(visited) == 0 {
		fmt.Fprintln(stderr, "at least one setting flag is required")
		fs.Usage()
		return 2
	}

	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var entry *store.RepoConfig
	var owner *store.OwnerConfig
	var newOwner bool
	var label string
	if command == "owners" {
		name := strings.TrimSpace(fs.Arg(0))
		if !store.ValidOwner(name) {
			fmt.Fprintf(stderr, "invalid GitHub user or organization %q\n", name)
			return 2
		}
		owner = store.FindOwner(cfg, name)
		if owner == nil {
			newOwner = true
			cfg.Owners = append(cfg.Owners, store.OwnerConfig{Name: name})
			owner = &cfg.Owners[len(cfg.Owners)-1]
		}
		fields := ownerFields(*owner)
		entry = &fields
		label = "owner " + owner.Name
	} else {
		target, err := resolveReposSetTarget(ctx, &cfg, fs.Arg(0))
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		entry = &cfg.Repos[target.index]
		label = target.label
	}

	if visited["watch"] {
		mode := strings.ToLower(strings.TrimSpace(*watchFlag))
		switch mode {
		case store.RepoWatchInclude, store.RepoWatchExclude:
			entry.SetWatchMode(mode)
		default:
			fmt.Fprintf(stderr, "invalid --watch %q (must be include or exclude)\n", *watchFlag)
			return 2
		}
	}
	if visited["model"] {
		v := strings.TrimSpace(*modelFlag)
		if v == "" || strings.EqualFold(v, "default") {
			entry.Model = ""
		} else {
			if code, err := validateModelForConfig(ctx, cfg, v); err != nil {
				fmt.Fprintln(stderr, err)
				return code
			}
			entry.Model = v
		}
	}
	if visited["effort"] {
		v := strings.ToLower(strings.TrimSpace(*effortFlag))
		if v == "" || v == "default" {
			entry.Effort = ""
		} else if v != "low" && v != "medium" && v != "high" {
			fmt.Fprintf(stderr, "invalid --effort %q (must be low, medium, high, or default)\n", *effortFlag)
			return 2
		} else {
			entry.Effort = v
		}
	}
	if visited["intensity"] {
		v := strings.ToLower(strings.TrimSpace(*intensityFlag))
		if v == "" || v == "default" {
			entry.Intensity = ""
		} else if !store.ValidIntensity(v) {
			fmt.Fprintf(stderr, "invalid --intensity %q (must be light, medium, heavy, or default)\n", *intensityFlag)
			return 2
		} else {
			entry.Intensity = v
		}
	}
	if visited["plan"] {
		v := strings.ToLower(strings.TrimSpace(*planFlag))
		if v == "" || v == "default" {
			entry.Plan = ""
		} else if v != "survey" && v != "groups" {
			fmt.Fprintf(stderr, "invalid --plan %q (must be survey, groups, or default)\n", *planFlag)
			return 2
		} else {
			entry.Plan = v
		}
	}
	if visited["timeout"] {
		v := strings.TrimSpace(*timeoutFlag)
		if v == "" || strings.EqualFold(v, "default") {
			entry.Timeout = ""
		} else if d, err := time.ParseDuration(v); err != nil || d < 0 {
			fmt.Fprintf(stderr, "invalid --timeout %q (use a non-negative Go duration like 20m or 0s, or default)\n", *timeoutFlag)
			return 2
		} else {
			entry.Timeout = v
		}
	}
	if visited["idle-timeout"] {
		v := strings.TrimSpace(*idleTimeoutFlag)
		if v == "" || strings.EqualFold(v, "default") {
			entry.IdleTimeout = ""
		} else if d, err := time.ParseDuration(v); err != nil || d < 0 {
			fmt.Fprintf(stderr, "invalid --idle-timeout %q (use a non-negative Go duration like 3m, or default)\n", *idleTimeoutFlag)
			return 2
		} else {
			entry.IdleTimeout = v
		}
	}
	if visited["language"] {
		v := strings.ToLower(strings.TrimSpace(*languageFlag))
		if v == "" || v == "default" {
			entry.Language = ""
		} else if v != "zh" && v != "en" && v != "ja" {
			fmt.Fprintf(stderr, "invalid --language %q (must be zh, en, ja, or default)\n", *languageFlag)
			return 2
		} else {
			entry.Language = v
		}
	}
	if visited["tokens-per-day"] {
		limit, err := parseTokenLimitFlag(*tokensPerDayFlag)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		entry.TokensPerDay = limit
	}
	if visited["max-lines"] {
		v := strings.TrimSpace(*maxLinesFlag)
		if v == "" || strings.EqualFold(v, "unlimited") || strings.EqualFold(v, "default") {
			entry.MaxLines = 0
		} else if n, err := strconv.Atoi(v); err != nil || n < 0 {
			fmt.Fprintf(stderr, "invalid --max-lines %q (use a non-negative integer, or unlimited to clear the override and follow the global limit unless an owner limit applies)\n", *maxLinesFlag)
			return 2
		} else {
			entry.MaxLines = n
		}
	}
	if visited["inline-min-severity"] {
		v := strings.ToLower(strings.TrimSpace(*inlineMinSeverityFlag))
		if v == "" || v == "default" {
			entry.InlineMinSeverity = ""
		} else if !store.ValidInlineMinSeverity(v) {
			fmt.Fprintf(stderr, "invalid --inline-min-severity %q (must be critical, error, warning, info, none, or default)\n", *inlineMinSeverityFlag)
			return 2
		} else {
			entry.InlineMinSeverity = v
		}
	}
	if visited["auto-post"] {
		entry.AutoPost, err = parsePolicy("auto-post", *autoPostFlag)
	}
	if err == nil && visited["auto-review"] {
		entry.AutoReview, err = parsePolicy("auto-review", *autoReview)
	}
	if err == nil && visited["include-forks"] {
		owner.IncludeForks, err = parsePolicy("include-forks", *includeForks)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if owner != nil {
		setOwnerFields(owner, *entry)
		if !owner.HasReviewOverrides() && owner.IncludeForks == nil {
			if newOwner {
				fmt.Fprintf(stdout, "No settings to override for %s\n", label)
				return 0
			}
			for i := range cfg.Owners {
				if &cfg.Owners[i] == owner {
					cfg.Owners = slices.Delete(cfg.Owners, i, i+1)
					break
				}
			}
		}
	}
	if strings.TrimSpace(entry.Name) == "" && (entry.TokensPerDay > 0 || entry.AutoPost != nil || entry.AutoReview != nil) {
		fmt.Fprintln(stderr, "tokens_per_day, auto_review and auto_post require a GitHub owner/repo name")
		return 2
	}

	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, store.ErrInvalidConfig) {
			return 2
		}
		return 1
	}
	configPath, err := store.ConfigPath()
	if err != nil {
		configPath = "config.json"
	}
	kind := "repository"
	if owner != nil {
		kind = "owner"
	}
	fmt.Fprintf(stdout, "%s settings saved: %s (in %s)\n", kind, label, configPath)
	return 0
}

func runReposClear(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("repos clear", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(fs.Output(), "usage: margo repos clear <owner/repo|path>") }
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, nil)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return 2
	}
	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	idx, label, err := findConfiguredRepoIndex(ctx, cfg, strings.TrimSpace(fs.Arg(0)))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	entry := &cfg.Repos[idx]
	entry.Model = ""
	entry.Effort = ""
	entry.Intensity = ""
	entry.Plan = ""
	entry.Timeout = ""
	entry.IdleTimeout = ""
	entry.Language = ""
	entry.TokensPerDay = 0
	entry.MaxLines = 0
	entry.InlineMinSeverity = ""
	entry.AutoReview = nil
	entry.AutoPost = nil
	entry.GeneratedGlobs = nil

	if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
		fmt.Fprintln(stderr, err)
		if errors.Is(err, store.ErrInvalidConfig) {
			return 2
		}
		return 1
	}
	fmt.Fprintf(stdout, "repository overrides cleared: %s\n", label)
	return 0
}

// resolveReposSetTarget refuses a blank positional argument. resolveModelTarget
// treats that as the global default and returns index -1, which would panic
// when indexing cfg.Repos.
func resolveReposSetTarget(ctx context.Context, cfg *store.Config, repoValue string) (modelTarget, error) {
	repoValue = strings.TrimSpace(repoValue)
	if repoValue == "" {
		return modelTarget{}, fmt.Errorf("repository target is required")
	}
	if repoValue == "." || pathExists(repoValue) {
		return resolveReposSetPath(ctx, cfg, repoValue)
	}
	target, err := resolveModelTarget(ctx, cfg, repoValue, "")
	if err != nil {
		return modelTarget{}, err
	}
	if target.kind != targetRepo || target.index < 0 || target.index >= len(cfg.Repos) {
		return modelTarget{}, fmt.Errorf("repository target is required")
	}
	return target, nil
}

// A local clone is identified by its GitHub remote. Reviews use the
// self-managed clone, so the checkout path is not stored. A remote that
// already has an owner/repo row reuses that row.
func resolveReposSetPath(ctx context.Context, cfg *store.Config, repoValue string) (modelTarget, error) {
	top, err := runner.GitTopLevel(ctx, repoValue)
	if err != nil {
		return modelTarget{}, err
	}
	remotes, err := runner.GitRemoteEntries(ctx, top)
	if err != nil {
		return modelTarget{}, err
	}
	name := ""
	for _, remote := range remotes {
		owner, repo, ok := gh.ParseRemote(remote.URL)
		if !ok {
			continue
		}
		remoteName := owner + "/" + repo
		if name == "" {
			name = remoteName
		}
		matches := store.RepoIndices(*cfg, remoteName)
		if len(matches) > 1 {
			return modelTarget{}, fmt.Errorf("conflicting repository indices %v", matches)
		}
		if len(matches) == 1 {
			i := matches[0]
			label := cfg.Repos[i].Name
			if label == "" {
				label = remoteName
			}
			return modelTarget{kind: targetRepo, index: i, label: "repo " + label}, nil
		}
	}
	if name == "" {
		return modelTarget{}, fmt.Errorf("repository %q has no GitHub owner/repo remote", repoValue)
	}
	newEntry := store.RepoConfig{Name: name}
	if owner, _, ok := strings.Cut(strings.TrimSpace(name), "/"); ok && !cfg.Watch.HasOwner(owner) {
		newEntry.SetWatchMode(store.RepoWatchInclude)
	}
	cfg.Repos = append(cfg.Repos, newEntry)
	return modelTarget{kind: targetRepo, index: len(cfg.Repos) - 1, label: "repo " + name}, nil
}

func findConfiguredRepoIndex(ctx context.Context, cfg store.Config, repoValue string) (int, string, error) {
	if repoValue == "" {
		return -1, "", fmt.Errorf("repository target is required")
	}
	isPath := repoValue == "." || pathExists(repoValue)
	if strings.Contains(repoValue, "/") && !isPath {
		if _, _, ok := runner.SplitRepoName(repoValue); !ok {
			return -1, "", fmt.Errorf("repository %q is not owner/repo", repoValue)
		}
		if !store.ValidRepoName(repoValue) {
			return -1, "", fmt.Errorf("invalid repository %q", repoValue)
		}
		matches := store.RepoIndices(cfg, repoValue)
		if len(matches) > 1 {
			return -1, "", fmt.Errorf("conflicting repository indices %v", matches)
		}
		if len(matches) == 1 {
			i := matches[0]
			return i, "repo " + cfg.Repos[i].Name, nil
		}
		return -1, "", fmt.Errorf("repository %q is not configured", repoValue)
	}
	if !isPath {
		return -1, "", fmt.Errorf("repository %q is neither an existing path nor owner/repo", repoValue)
	}
	top, err := runner.GitTopLevel(ctx, repoValue)
	if err != nil {
		return -1, "", err
	}
	remotes, err := runner.GitRemoteEntries(ctx, top)
	if err == nil {
		for _, remote := range remotes {
			if owner, repo, ok := gh.ParseRemote(remote.URL); ok {
				name := owner + "/" + repo
				matches := store.RepoIndices(cfg, name)
				if len(matches) > 1 {
					return -1, "", fmt.Errorf("conflicting repository indices %v", matches)
				}
				if len(matches) == 1 {
					i := matches[0]
					return i, "repo " + cfg.Repos[i].Name, nil
				}
			}
		}
	}
	return -1, "", fmt.Errorf("repository %q is not configured", repoValue)
}

func validateModelForConfig(ctx context.Context, cfg store.Config, selection string) (int, error) {
	providers, err := llm.ProvidersForConfig(ctx, cfg)
	if err != nil {
		return 1, err
	}
	if store.IsPoolSyntax(selection) {
		members, _, _, err := store.ExpandModelCandidates(cfg, selection)
		if err != nil {
			return 2, err
		}
		for _, member := range members {
			if _, _, err := llm.ResolveModel(member, providers); err != nil {
				return 2, err
			}
		}
		return 0, nil
	}
	if _, _, err := llm.ResolveModel(selection, providers); err != nil {
		return 2, err
	}
	return 0, nil
}

func parseTokenLimitFlag(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.EqualFold(s, "unlimited") || strings.EqualFold(s, "default") {
		return 0, nil
	}
	return store.ParseTokenCount(s)
}
