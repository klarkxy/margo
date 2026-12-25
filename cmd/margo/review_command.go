package main

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func printExcluded(l sink.ReportLanguage, excluded []sink.ExcludedFile) {
	if len(excluded) == 0 {
		return
	}
	fmt.Printf("%s:\n", l.NotReviewed())
	for _, f := range excluded {
		if f.Reason == diff.ExclusionAgentFailed {
			fmt.Printf("%s: %s\n", l.AgentFailedExclusion(), f.Path)
		} else {
			fmt.Printf("- %s: %s\n", f.Path, f.Reason)
		}
	}
}

func excludedOutsideCoverage(excluded []sink.ExcludedFile, cov *store.CoverageSummary) []sink.ExcludedFile {
	if cov == nil || len(excluded) == 0 {
		return excluded
	}
	covered := make(map[string]bool, len(cov.Failures)+len(cov.SkipReasons))
	for p, r := range cov.SkipReasons {
		if p != "" && r != "" {
			covered[p] = true
		}
	}
	for _, f := range cov.Failures {
		if f.Path != "" && f.Classification != "" {
			covered[f.Path] = true
		}
	}
	if len(covered) == 0 {
		return excluded
	}
	out := make([]sink.ExcludedFile, 0, len(excluded))
	for _, item := range excluded {
		if covered[item.Path] {
			continue
		}
		out = append(out, item)
	}
	return out
}

func directionsOutsideCoverage(directions []string, cov *store.CoverageSummary) []string {
	if cov == nil || len(cov.IncompleteDirections) == 0 || len(directions) == 0 {
		return directions
	}
	covered := make(map[string]bool, len(cov.IncompleteDirections))
	for _, d := range cov.IncompleteDirections {
		covered[strings.TrimSpace(d)] = true
	}
	var out []string
	for _, d := range directions {
		if covered[strings.TrimSpace(d)] {
			continue
		}
		out = append(out, d)
	}
	return out
}

func printIncompleteDirections(l sink.ReportLanguage, directions []string) {
	if len(directions) == 0 {
		return
	}
	fmt.Printf("%s:\n", l.IncompleteDirections())
	for _, d := range directions {
		fmt.Printf("- %s\n", d)
	}
}

func printWarnings(l sink.ReportLanguage, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	fmt.Printf("%s:\n", l.Warnings())
	for _, w := range warnings {
		fmt.Printf("- %s\n", w)
	}
}

func printFailures(l sink.ReportLanguage, result review.Result) {
	line := l.Text("%s failed for group %d: %s\n", "%s 在第 %d 组运行失败: %s\n", "%s はグループ %d で失敗しました: %s\n")
	for _, failure := range result.Failures {
		fmt.Fprintf(os.Stderr, line, failure.Agent, failure.Group, failure.Error)
	}
}

func printReviewSummary(w io.Writer, result review.Result, verbose bool, l sink.ReportLanguage) {
	if verbose {
		fmt.Fprintf(w, "%s: %s\n", l.Text("log artifacts", "审查日志", "レビューログ"), result.LogDir)
	}
	usage := result.Usage
	fmt.Fprintf(w, "%s: total=%d tokens (uncached_input=%d cache_read=%d cache_write=%d output=%d reasoning=%d)",
		l.Text("usage", "用量", "使用量"),
		usage.Total(), usage.UncachedInput, usage.CacheRead, usage.CacheWrite, usage.Output, usage.Reasoning)
	if verbose {
		fmt.Fprintf(w, " cache_hit_rate=%.1f%% duration=%s", usage.CacheHitRate()*100, result.Duration.Round(time.Millisecond))
	}
	fmt.Fprintln(w)
}

func reviewProgress(w io.Writer, structured bool) func(string) {
	return func(stage string) {
		if !structured {
			fmt.Fprintf(w, "Review progress [%s]: %s\n", time.Now().Local().Format(time.RFC3339), stage)
		}
	}
}

var (
	prepareLocalSource = source.Prepare
	executeLocalReview = runner.ExecuteReview
)

func resolveReviewFSBackend(flagBackend, configBackend, base, head string) string {
	defaultBackend := "local"
	if strings.TrimSpace(base) != "" && strings.TrimSpace(head) != "" {
		defaultBackend = "git-tree"
	}
	return cmp.Or(flagBackend, configBackend, defaultBackend)
}

func hasPartialErrorWarning(warnings []string, errText string) bool {
	needle := strings.ToLower(strings.Join(strings.Fields(errText), " "))
	for _, w := range warnings {
		lower := strings.ToLower(strings.Join(strings.Fields(w), " "))
		if needle != "" && strings.Contains(lower, needle) {
			return true
		}
		if strings.Contains(lower, "partial") ||
			strings.Contains(lower, "review coverage may be incomplete") ||
			strings.Contains(lower, "timed out") ||
			strings.Contains(lower, "timeout") ||
			strings.Contains(lower, "deadline") ||
			strings.Contains(lower, "cancel") ||
			strings.Contains(lower, "interrupted") {
			return true
		}
	}
	return false
}

func ensurePartialErrorWarning(warnings []string, errText string) []string {
	out := append([]string(nil), warnings...)
	if hasPartialErrorWarning(out, errText) {
		return out
	}
	msg := strings.Join(strings.Fields(errText), " ")
	if msg == "" {
		return append(out, "Partial review results: review ended with an error.")
	}
	return append(out, fmt.Sprintf("Partial review results: %s", msg))
}

func finishLocalReview(result review.Result, err error, actualModel string, liveInput, asJSON, asMarkdown, verbose bool, l sink.ReportLanguage) int {
	if err == nil {
		return printLocalResult(result, actualModel, liveInput, asJSON, asMarkdown, verbose, l)
	}
	errText := llm.SanitizeErrorText(err.Error())
	fmt.Fprintln(os.Stderr, errText)
	if len(result.Findings) > 0 {
		result.Warnings = ensurePartialErrorWarning(result.Warnings, errText)
		_ = printLocalResult(result, actualModel, liveInput, asJSON, asMarkdown, verbose, l)
		if result.LogDir != "" && !(verbose && (asJSON || asMarkdown)) {
			fmt.Fprintf(os.Stderr, "log artifacts: %s\n", result.LogDir)
		}
		return exitCode(err)
	}
	if result.LogDir != "" {
		fmt.Fprintf(os.Stderr, "log artifacts: %s\n", result.LogDir)
	}
	return exitCode(err)
}

func runReview(args []string) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	backend := fsFlag(fs)
	var opts source.Options
	fs.Func("layerfs-project", "external LayerFS <store>/<project>", func(value string) error {
		storeName, project, ok := strings.Cut(value, "/")
		if !ok || strings.TrimSpace(storeName) == "" || strings.TrimSpace(project) == "" || strings.Contains(project, "/") {
			return fmt.Errorf("expected <store>/<project>")
		}
		opts.LayerFSProject = value
		return nil
	})
	fs.StringVar(&opts.LayerFSBranch, "layerfs-branch", "", "external LayerFS branch")
	fs.StringVar(&opts.LayerFSRoot, "layerfs-root", "", "external LayerFS home directory")
	base := fs.String("base", "", "base revision; without --head the working tree is compared against merge-base(REV, HEAD)")
	head := fs.String("head", "", "head revision; requires --base and reviews committed changes only")
	asJSON := fs.Bool("json", false, "write JSON")
	asMarkdown := fs.Bool("md", false, "write Markdown")
	verbose := fs.Bool("v", false, "verbose output")
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode: survey or groups")
	timeoutFlag := fs.String("timeout", "", "active review time limit (time waiting for a worker slot does not count)")
	intensityFlag := fs.String("intensity", "", "review intensity: light, medium, or heavy")
	freshFlag := fs.Bool("fresh", false, "ignore any saved review checkpoint and start from scratch")
	if err := fs.Parse(args); err != nil {
		return flagExitCode(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if opts.LayerFSProject == "" && (opts.LayerFSBranch != "" || opts.LayerFSRoot != "") {
		fmt.Fprintln(os.Stderr, "--layerfs-branch and --layerfs-root require --layerfs-project")
		return 2
	}
	if opts.LayerFSProject != "" && (*backend == "local" || *backend == "git-tree") {
		fmt.Fprintf(os.Stderr, "--layerfs-project cannot use --fs=%s\n", *backend)
		return 2
	}
	if opts.LayerFSProject != "" {
		if *head == "" && opts.LayerFSBranch == "" || *head != "" && (*base == "" || opts.LayerFSBranch != "") {
			fmt.Fprintln(os.Stderr, "--layerfs-project requires either --layerfs-branch or --base with --head")
			return 2
		}
	}
	if !store.ValidIntensity(*intensityFlag) {
		fmt.Fprintf(os.Stderr, "unknown intensity %q (must be light, medium, or heavy)\n", *intensityFlag)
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
	gitx.SetGitHubUser(cfg.GitHub.User)
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	scope := store.RunScope{Flags: store.RunFlags{Model: *modelFlag, Effort: *effortFlag, Timeout: *timeoutFlag, Plan: *planFlag, Intensity: *intensityFlag}}
	if opts.LayerFSProject == "" {
		cwd, err := os.Getwd()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		scope.Repo, scope.RepoName, scope.RepoPath, err = runner.ResolveLocalRepoIdentity(ctx, cfg, cwd)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	settings, err := store.ResolveRunFor(cfg, scope)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := llm.ValidateModelSelection(cfg, settings.Model); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	reviewOpts := runner.ReviewOptions{
		Model:        settings.Model,
		Effort:       settings.Effort,
		EffortSource: settings.EffortSource,
		Language:     settings.Language,
		Plan:         settings.Plan,
		Intensity:    settings.Intensity,
		ModelSource:  settings.ModelSource,
		IdleTimeout:  settings.IdleTimeout,
		IdleSource:   settings.IdleSource,
		Timeout:      settings.Timeout,
		Fresh:        *freshFlag,
		Stderr:       os.Stderr,
	}
	reviewOpts.Progress = reviewProgress(os.Stderr, *asJSON || *asMarkdown)
	reviewOpts.Progress("prepare")
	opts.Base, opts.Head = *base, *head
	opts.FSBackend = resolveReviewFSBackend(*backend, cfg.FS.Backend, opts.Base, opts.Head)
	opts.LayerFS = cfg.FS.LayerFS
	opts.GeneratedGlobs = store.GeneratedGlobsFor(cfg, scope.Repo)
	input, cleanup, err := prepareLocalSource(ctx, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cleanup()
	defer func() { store.CleanupLogs(time.Now(), logSettings) }()
	result, err := executeLocalReview(ctx, cfg, reviewOpts, input)
	return finishLocalReview(result, err, reviewOpts.Model, input.Mode == source.ModeWorktree && !input.IsFrozen(), *asJSON, *asMarkdown, *verbose, sink.ReportLanguage(reviewOpts.Language))
}

func printLocalResult(result review.Result, actualModel string, liveInput, asJSON, asMarkdown, verbose bool, l sink.ReportLanguage) int {
	if result.Model != "" {
		actualModel = result.Model
	}
	meta := sink.Metadata{Model: actualModel, Effort: result.Effort, Usage: result.Usage, Assessment: finding.CloneAssessment(result.Assessment), Excluded: result.Excluded, IncompleteDirections: result.IncompleteDirections, Coverage: store.CloneCoverageSummary(result.Coverage), Warnings: result.Warnings, LogDir: result.LogDir, LiveInput: liveInput}
	return printLocalReview(result, meta, asJSON, asMarkdown, verbose, l)
}

func printLocalReview(result review.Result, meta sink.Metadata, asJSON, asMarkdown, verbose bool, l sink.ReportLanguage) int {
	switch {
	case asJSON:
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
	case asMarkdown:
		fmt.Print(l.Markdown(result.Findings, meta))
	default:
		if meta.LiveInput {
			fmt.Println(l.LiveInputNotice())
		}
		if assessed := l.AssessmentTerminal(result.Assessment); assessed != "" {
			fmt.Print(assessed)
		}
		fmt.Print(l.Terminal(result.Findings, verbose, directionsOutsideCoverage(result.IncompleteDirections, meta.Coverage)...))
		if cov := l.CoverageTerminal(meta.Coverage); cov != "" {
			fmt.Print(cov)
		}
		printWarnings(l, result.Warnings)
		printExcluded(l, excludedOutsideCoverage(result.Excluded, meta.Coverage))
	}
	printFailures(l, result)
	if !asJSON && !asMarkdown {
		printReviewSummary(os.Stdout, result, verbose, l)
	} else if verbose {
		printReviewSummary(os.Stderr, result, true, l)
	}
	return 0
}
