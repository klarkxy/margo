package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func runConfig(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, "usage: margo config <path|validate|explain|limits>\n")
		return 2
	}
	switch args[0] {
	case "path":
		if len(args) != 1 {
			fmt.Fprintf(os.Stderr, "unexpected argument %q\n", args[1])
			return 2
		}
		path, err := store.ConfigPath()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(path)
		return 0
	case "validate":
		return runConfigValidate(args[1:])
	case "explain":
		return runConfigExplain(args[1:])
	case "limits":
		return runConfigLimitsIO(args[1:], os.Stdout, os.Stderr)
	default:
		fmt.Fprintf(os.Stderr, "unknown config subcommand %q\n", args[0])
		return 2
	}
}

func readRawConfig() ([]byte, error) {
	data, err := store.ReadConfigFile()
	if os.IsNotExist(err) {
		return []byte(`{}`), nil
	}
	return data, err
}

func runConfigValidate(args []string) int {
	fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "json output")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	type problem struct {
		Path       string `json:"path"`
		Message    string `json:"message"`
		Suggestion string `json:"suggestion,omitempty"`
	}
	var problems []problem
	data, err := readRawConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var dupKeyErr *store.DuplicateConfigKeyError
	unknown, unknownErr := store.UnknownConfigKeys(data)
	if unknownErr != nil {
		if errors.As(unknownErr, &dupKeyErr) {
			problems = append(problems, problem{Path: dupKeyErr.Path, Message: dupKeyErr.Error()})
		} else {
			problems = append(problems, problem{Path: "", Message: fmt.Sprintf("invalid JSON: %v", unknownErr)})
		}
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		var loadDupErr *store.DuplicateConfigKeyError
		if !(dupKeyErr != nil && errors.As(err, &loadDupErr) && loadDupErr.Path == dupKeyErr.Path) {
			problems = append(problems, problem{Path: "", Message: err.Error()})
		}
	} else if err := store.ValidateModelTransition(store.Config{}, cfg); err != nil {
		problems = append(problems, problem{Path: "", Message: err.Error()})
	}
	// Re-read raw config after LoadConfig so notices produced during first-time
	// migration (e.g. rules_migration_excluded_repos) are reported immediately.
	if fresh, readErr := readRawConfig(); readErr == nil {
		data = fresh
	}
	notices, noticeErr := store.LegacyConfigNotices(data)
	if noticeErr != nil {
		notices = []store.ConfigNotice{}
	}
	for _, issue := range store.ConfigIssues(cfg) {
		problems = append(problems, problem{Path: issue.Field, Message: issue.Message})
	}
	for _, key := range unknown {
		message := "unknown key"
		if key.Suggestion != "" {
			message = fmt.Sprintf("unknown key (did you mean %s?)", key.Suggestion)
		}
		problems = append(problems, problem{Path: key.Path, Message: message, Suggestion: key.Suggestion})
	}
	if *jsonOut {
		out, _ := json.Marshal(map[string]any{"valid": len(problems) == 0, "problems": problems, "notices": notices})
		fmt.Println(string(out))
	} else {
		for _, p := range problems {
			if p.Path != "" {
				fmt.Printf("%s: %s\n", p.Path, p.Message)
			} else {
				fmt.Println(p.Message)
			}
		}
		for _, notice := range notices {
			switch notice.Code {
			case store.NoticeLegacyPathOnlyRepo:
				fmt.Printf("note: %s: repository entry identified only by local path %q is ignored; Margo manages clones by owner/repo, so its model/effort settings no longer apply\n", notice.Field, notice.Value)
			case store.NoticeRoutePathPattern:
				fmt.Printf("note: %s: %q is a local path; it matches only local margo review, not PR reviews\n", notice.Field, notice.Value)
			case store.NoticeInvalidRepoPattern:
				fmt.Printf("note: %s: %q is not a valid repository pattern; use owner/repo or owner/*\n", notice.Field, notice.Value)
			case store.NoticeLegacyInheritExcluded:
				fmt.Printf("note: %s: %q was migrated from legacy inherit mode to exclude because its owner is not in watch.owners\n", notice.Field, notice.Value)
			}
		}
		if len(problems) == 0 {
			fmt.Println("config is valid")
		}
	}
	if len(problems) != 0 {
		return 1
	}
	return 0
}

func runConfigExplain(args []string) int {
	fs := flag.NewFlagSet("config explain", flag.ContinueOnError)
	repoName := fs.String("repo", "", "owner/repo")
	pathDir := fs.String("path", "", "local repository directory")
	author := fs.String("author", "", "PR author login")
	role := fs.String("role", "", "GitHub author association (e.g. OWNER, MEMBER, CONTRIBUTOR)")
	meFlag := fs.String("me", "", "GitHub reviewer login for evaluating who conditions (defaults to github.user)")
	requested := fs.Bool("requested", false, "assume review was requested from --me / github.user")
	model := fs.String("model", "", "model override")
	effort := fs.String("effort", "", "effort override")
	timeout := fs.String("timeout", "", "timeout override")
	intensity := fs.String("intensity", "", "intensity override")
	plan := fs.String("plan", "", "plan override")
	jsonOut := fs.Bool("json", false, "json output")
	if err := parseCLIFlags(fs, args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *repoName != "" && *pathDir != "" {
		fmt.Fprintln(os.Stderr, "--repo and --path are mutually exclusive")
		return 2
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	scope := store.ExplainScope{RepoIndex: -1, PersonIndex: -1}
	scope.Flags = store.RunFlags{Model: *model, Effort: *effort, Timeout: *timeout, Plan: *plan, Intensity: *intensity}
	if *repoName != "" {
		owner, repo, ok := runner.SplitRepoName(*repoName)
		if !ok || !store.ValidRepoName(*repoName) {
			fmt.Fprintf(os.Stderr, "--repo value %q is not owner/repo\n", *repoName)
			return 2
		}
		scope.RepoName = owner + "/" + repo
		if matches := store.RepoIndices(cfg, scope.RepoName); len(matches) == 1 {
			scope.RepoIndex = matches[0]
			scope.Repo = &cfg.Repos[matches[0]]
		}
	}
	if *pathDir != "" {
		matched, resolvedName, topDir, err := runner.ResolveLocalRepoIdentity(context.Background(), cfg, *pathDir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		scope.RepoName = resolvedName
		scope.RepoPath = topDir
		if matched != nil {
			for i := range cfg.Repos {
				if &cfg.Repos[i] == matched {
					scope.Repo = matched
					scope.RepoIndex = i
				}
			}
		}
	}
	if *author != "" {
		cleanAuthor := strings.TrimPrefix(strings.TrimSpace(*author), "@")
		scope.Author = cleanAuthor
		for i := range cfg.People {
			if strings.EqualFold(cfg.People[i].Login, cleanAuthor) {
				scope.Person = &cfg.People[i]
				scope.PersonIndex = i
			}
		}
	}
	if *role != "" {
		scope.AuthorAssociation = strings.ToUpper(strings.TrimSpace(*role))
	}
	me := strings.TrimPrefix(strings.TrimSpace(*meFlag), "@")
	if me == "" {
		me = strings.TrimSpace(cfg.GitHub.User)
	}
	scope.Me = me
	requestedPassed := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "requested" {
			requestedPassed = true
		}
	})
	if requestedPassed {
		scope.ReviewersKnown = true
		if *requested && me != "" {
			scope.RequestedReviewers = []string{me}
		}
	}
	settings, err := store.ExplainConfig(cfg, scope)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *jsonOut {
		out, _ := json.Marshal(map[string]any{"settings": settings})
		fmt.Println(string(out))
		return 0
	}
	width, valueWidth := len("key"), len("value")
	for _, s := range settings {
		width = max(width, len(s.Key))
		valueWidth = max(valueWidth, len(s.Value))
	}
	for _, s := range settings {
		fmt.Printf("%-*s  %-*s  %s\n", width, s.Key, valueWidth, s.Value, s.Source)
	}
	fmt.Println()
	fmt.Println("time limits: timeout = active review time (slot waiting excluded); watch.job_timeout = wall clock per queued job; idle_timeout = max silence on a model stream")
	return 0
}

func runConfigLimitsIO(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("config limits", flag.ContinueOnError)
	fs.SetOutput(stderr)
	perHour := fs.Int("per-hour", 0, "max automatic watch reviews per hour (0 restores default)")
	perDay := fs.Int("per-day", 0, "max automatic watch reviews per day (0 restores default)")
	tokensPerDay := fs.String("tokens-per-day", "", "global daily token budget (e.g. 500k, 2M, 0, unlimited)")
	jsonOut := fs.Bool("json", false, "json output")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: margo config limits [--per-hour N] [--per-day N] [--tokens-per-day N|0|unlimited] [--json]")
	}
	valueFlags := map[string]bool{"per-hour": true, "per-day": true, "tokens-per-day": true}
	if err := parseCLIFlags(fs, interspersedFlagArgs(args, valueFlags)); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	mutating := visited["per-hour"] || visited["per-day"] || visited["tokens-per-day"]

	cfg, revision, err := store.LoadConfigRevision()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if mutating {
		if visited["per-hour"] {
			if *perHour < 0 {
				fmt.Fprintln(stderr, "--per-hour must not be negative")
				return 2
			}
			cfg.Watch.Limits.PerHour = *perHour
		}
		if visited["per-day"] {
			if *perDay < 0 {
				fmt.Fprintln(stderr, "--per-day must not be negative")
				return 2
			}
			cfg.Watch.Limits.PerDay = *perDay
		}
		if visited["tokens-per-day"] {
			limit, err := parseTokenLimitFlag(*tokensPerDay)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
			cfg.Watch.Limits.TokensPerDay = limit
		}
		if _, err := store.SaveConfigAtRevision(cfg, revision); err != nil {
			fmt.Fprintln(stderr, err)
			if errors.Is(err, store.ErrInvalidConfig) {
				return 2
			}
			return 1
		}
	}
	watch, err := store.ResolveWatch(cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *jsonOut {
		payload := struct {
			PerHour      int   `json:"per_hour"`
			PerDay       int   `json:"per_day"`
			TokensPerDay int64 `json:"tokens_per_day"`
		}{
			PerHour:      watch.PerHour,
			PerDay:       watch.PerDay,
			TokensPerDay: watch.TokensPerDay,
		}
		data, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	}
	tokensText := "unlimited"
	if watch.TokensPerDay > 0 {
		if watch.TokensPerDay >= 1000 {
			tokensText = fmt.Sprintf("%s (%d)", store.FormatTokenCount(watch.TokensPerDay), watch.TokensPerDay)
		} else {
			tokensText = store.FormatTokenCount(watch.TokensPerDay)
		}
	}
	fmt.Fprintf(stdout, "per_hour:       %d\n", watch.PerHour)
	fmt.Fprintf(stdout, "per_day:        %d\n", watch.PerDay)
	fmt.Fprintf(stdout, "tokens_per_day: %s\n", tokensText)
	return 0
}
