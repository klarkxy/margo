package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type CasePR struct {
	Title  string
	Body   string
	Author string
	Issues []source.LinkedIssue
}

type Case struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Repo        string     `json:"repo"`
	Base        string     `json:"base"`
	Head        string     `json:"head"`
	Expected    []Expected `json:"expected"`
	KnownFalse  []Expected `json:"known_false"`
	Setup       []string   `json:"setup"`
	PR          *CasePR    `json:"pr"`
}

type Expected struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Summary   string `json:"summary"`
	Source    string `json:"source"`
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// An explicitly empty path or sample must never silently opt into fetching,
// case setup, or evaluating the whole corpus.
func nonBlankFlag(fs *flag.FlagSet, name, usage string) *string {
	var value string
	fs.Func(name, usage, func(s string) error {
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("--%s cannot be empty", name)
		}
		value = s
		return nil
	})
	return &value
}

func run(args []string) int {
	if len(args) >= 1 {
		switch args[0] {
		case "aacr":
			return runAACRCommand(args[1:])
		case "compare":
			return runCompareCommand(args[1:])
		}
	}
	if len(args) < 2 || args[0] != "run" {
		fmt.Fprint(os.Stderr, "usage: margo-eval <run <case.json> | aacr <dataset.json|jsonl> | compare <baseline> <treatment>> [flags]\n")
		return 2
	}
	casePath := args[1]
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	planFlag := fs.String("plan", "", "planning mode")
	timeoutFlag := fs.String("timeout", "", "active review time limit (time waiting for a worker slot does not count)")
	outFlag := fs.String("out", "", "output directory")
	localRepo := nonBlankFlag(fs, "local-repo", "use only local Git objects and skip clone, fetch, checkout and setup")
	expFlags := bindExperimentFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 || expFlags.SearchCheckpointRounds < 0 {
		fs.Usage()
		return 2
	}
	evalCase, err := loadCase(casePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	settings, err := store.ResolveRun(cfg, nil, nil, store.RunFlags{Model: *modelFlag, Effort: *effortFlag, Timeout: *timeoutFlag})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	logSettings, err := store.ResolveLogs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	model := settings.Model
	effort := settings.Effort
	plan := cfg.Plan
	if *planFlag != "" {
		plan = *planFlag
	}
	if plan == "" {
		plan = "survey"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var repoDir string
	if *localRepo == "" {
		repoDir, err = prepareRepo(ctx, evalCase)
	} else {
		var cleanup func()
		repoDir, cleanup, err = localSnapshot(ctx, *localRepo, "", &evalCase)
		if err == nil {
			defer cleanup()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resolved, err := llm.ClientForModel(ctx, cfg, model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for _, warning := range resolved.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", warning)
	}
	outDir, logDir, err := runCase(ctx, evalCase, repoDir, model, *outFlag, review.Options{
		Client:        resolved.Client,
		Model:         resolved.Model,
		EndpointModel: model,
		Effort:        effort,
		Language:      cfg.Language,
		Plan:          plan,
		SurveyTurns:   cfg.SurveyTurns,
		ReviewerTurns: cfg.ReviewerTurns,
		Pool:          evalWorkerPool(cfg),
		ContextWindow: resolved.ContextWindow,
		IdleTimeout:   settings.IdleTimeout,
		Timeout:       settings.Timeout,
		Experiments:   *expFlags,
	}, logSettings)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		if outDir != "" {
			fmt.Fprintf(os.Stderr, "log artifacts: %s\n", logDir)
			fmt.Fprintf(os.Stderr, "report: %s\n", outDir)
		}
		return 1
	}
	fmt.Printf("report: %s\nlog artifacts: %s\n", outDir, logDir)
	return 0
}

func evalWorkerPool(cfg store.Config) *review.WorkerPool {
	limit := store.EffectiveWorkerConcurrency(cfg)
	pool := review.NewWorkerPool(limit)
	pool.SetPolicy(
		limit,
		func(endpoint string) string { return store.CanonicalModelEndpoint(cfg, endpoint) },
		func(endpoint string) int { return store.ModelConcurrency(cfg, endpoint) },
	)
	return pool
}

func runCase(ctx context.Context, evalCase Case, repoDir, model, outDir string, opts review.Options, logSettings store.LogSettings) (string, string, error) {
	return runCaseWithNormalization(ctx, evalCase, repoDir, model, outDir, opts, logSettings, false)
}

func runCaseWithNormalization(ctx context.Context, evalCase Case, repoDir, model, outDir string, opts review.Options, logSettings store.LogSettings, normalizeAACRPrefixes bool) (string, string, error) {
	input, cleanup, err := source.Prepare(ctx, source.Options{RepoDir: repoDir, Base: evalCase.Base, Head: evalCase.Head})
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	defer func() { store.CleanupLogs(time.Now(), logSettings) }()
	if evalCase.PR != nil {
		input.PR = &source.PRRef{Title: evalCase.PR.Title, Body: evalCase.PR.Body, Author: evalCase.PR.Author, Issues: evalCase.PR.Issues}
	}
	if normalizeAACRPrefixes {
		evalCase = normalizeCasePathsAgainstDiff(evalCase, input.Diff)
	}
	opts.Input = input
	opts.DebugLogs = logSettings.Debug
	report, reviewErr := measureReview(ctx, evalCase, model, opts, "")
	if outDir == "" {
		cache, cacheErr := store.CacheDir()
		if cacheErr != nil {
			return "", "", cacheErr
		}
		outDir = filepath.Join(cache, "eval", "runs", fmt.Sprintf("%s-%s-%s", time.Now().Format("20060102-150405"), sanitize(evalCase.Name), sanitize(model)))
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", "", err
	}
	if err := writeReports(outDir, report); err != nil {
		return "", "", err
	}
	return outDir, report.LogDir, reviewErr
}

func loadCase(path string) (Case, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Case{}, err
	}
	var evalCase Case
	if err := json.Unmarshal(data, &evalCase); err != nil {
		return Case{}, fmt.Errorf("%s: %w", path, err)
	}
	return evalCase, nil
}

func git(ctx context.Context, dir string, args ...string) error {
	cmd, err := gitx.Command(ctx, dir, args...)
	if err != nil {
		return err
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return nil
}

func prepareRepo(ctx context.Context, evalCase Case) (string, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(cache, "eval", "repos", evalCase.Name)
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return "", err
		}
		cmd, err := gitx.Command(ctx, filepath.Dir(dir), "clone", evalCase.Repo, dir)
		if err != nil {
			return "", err
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git clone: %s", strings.TrimSpace(string(out)))
		}
	}
	missing := false
	for _, sha := range []string{evalCase.Base, evalCase.Head} {
		cmd, err := gitx.Command(ctx, dir, "cat-file", "-e", sha+"^{commit}")
		if err != nil {
			return "", err
		}
		if cmd.Run() != nil {
			missing = true
			break
		}
	}
	if missing {
		if err := git(ctx, dir, "fetch", "origin", evalCase.Base, evalCase.Head); err != nil {
			return "", err
		}
	}
	if err := git(ctx, dir, "checkout", "--detach", "--force", evalCase.Head); err != nil {
		return "", err
	}
	if len(evalCase.Setup) > 0 {
		sum := sha256.Sum256([]byte(evalCase.Head + "\n" + strings.Join(evalCase.Setup, "\n")))
		marker := hex.EncodeToString(sum[:])
		markerPath := filepath.Join(dir, ".git", "margo-eval-setup")
		if data, err := os.ReadFile(markerPath); err != nil || string(data) != marker {
			for _, command := range evalCase.Setup {
				cmd := exec.CommandContext(ctx, "bash", "-c", command)
				cmd.Dir = dir
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					return "", err
				}
				cmd.Stderr = cmd.Stdout
				if err := cmd.Start(); err != nil {
					return "", err
				}
				var output bytes.Buffer
				_, copyErr := io.Copy(io.MultiWriter(os.Stderr, &output), stdout)
				waitErr := cmd.Wait()
				if copyErr != nil {
					return "", copyErr
				}
				if waitErr != nil {
					return "", fmt.Errorf("setup command %q failed: %v\n%s", command, waitErr, output.String())
				}
			}
			if err := os.WriteFile(markerPath, []byte(marker), 0o600); err != nil {
				return "", err
			}
		}
	}
	return dir, nil
}

func sanitize(s string) string {
	re := regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	return strings.Trim(re.ReplaceAllString(s, "-"), "-")
}

type MatchedActual struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
}

type KnownFalseHit struct {
	KnownID   string `json:"known_id"`
	ActualID  string `json:"actual_id"`
	Title     string `json:"title"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`

	knownPath      string
	knownStartLine int
	knownEndLine   int
}

type ExpectedReport struct {
	Expected
	Matched *MatchedActual `json:"matched"`
	Status  string         `json:"status"`
}

type UnmatchedActual struct {
	finding.Finding
	Label       string `json:"label"`
	DuplicateOf string `json:"duplicate_of,omitempty"`
}

type Report struct {
	InputKind            string                             `json:"input_kind,omitempty"`
	SnapshotWarning      string                             `json:"snapshot_warning,omitempty"`
	MergeBase            string                             `json:"merge_base,omitempty"`
	PatchSHA256          string                             `json:"patch_sha256,omitempty"`
	ReviewedFiles        int                                `json:"reviewed_files"`
	Coverage             store.CoverageStatus               `json:"coverage,omitempty"`
	Case                 string                             `json:"case"`
	Base                 string                             `json:"base,omitempty"`
	Head                 string                             `json:"head,omitempty"`
	Verdict              string                             `json:"verdict,omitempty"`
	TimedOut             bool                               `json:"timed_out,omitempty"`
	IncompleteDirections []string                           `json:"incomplete_directions,omitempty"`
	Model                string                             `json:"model"`
	Effort               string                             `json:"effort"`
	Plan                 string                             `json:"plan"`
	Experiments          review.Experiments                 `json:"experiments,omitempty"`
	Error                string                             `json:"error,omitempty"`
	Duration             string                             `json:"duration"`
	DurationMs           int64                              `json:"duration_ms"`
	LogDir               string                             `json:"log_dir"`
	Expected             []ExpectedReport                   `json:"expected"`
	ExpectedSHA256       string                             `json:"expected_sha256,omitempty"`
	KnownFalseHits       []KnownFalseHit                    `json:"known_false_hits"`
	UnmatchedActual      []UnmatchedActual                  `json:"unmatched_actual"`
	Usage                llmUsage                           `json:"usage"`
	TotalTokens          int                                `json:"total_tokens"`
	ZeroUsageTurns       int                                `json:"zero_usage_turns"`
	Agents               []review.AgentReport               `json:"agents"`
	Failures             []review.Failure                   `json:"failures"`
	EvidenceCheck        *review.EvidenceVerificationReport `json:"evidence_check,omitempty"`
	FilterReport         *review.ConservativeFilterReport   `json:"filter_report,omitempty"`
	CacheHitRate         float64                            `json:"cache_hit_rate"`
	Precision            float64                            `json:"precision"`
	Recall               float64                            `json:"recall"`
	F1                   float64                            `json:"f1"`
	AutoRecall           float64                            `json:"auto_recall"`
	MatchedExpected      int                                `json:"matched_expected"`
	TotalExpected        int                                `json:"total_expected"`
	TotalActual          int                                `json:"total_actual"`
	KnownFalseTotal      int                                `json:"known_false_total"`

	missingSettings bool
	missingLabels   bool
	missingCost     bool
	missingCounts   bool
	hasTokenTotal   bool
}

type llmUsage = struct {
	UncachedInput int `json:"uncached_input"`
	CacheRead     int `json:"cache_read"`
	CacheWrite    int `json:"cache_write"`
	Output        int `json:"output"`
	Reasoning     int `json:"reasoning"`
}

func rangesOverlap(aStart, aEnd, bStart, bEnd int) bool {
	return aStart <= bEnd && bStart <= aEnd
}

func matches(actual finding.Finding, expected Expected) bool {
	return actual.Path == expected.Path && rangesOverlap(actual.StartLine, actual.EndLine, expected.StartLine-10, expected.EndLine+10)
}

func matchesAny(actual finding.Finding, items []Expected) bool {
	for _, item := range items {
		if matches(actual, item) {
			return true
		}
	}
	return false
}

func knownFalseHit(actual finding.Finding, known Expected) KnownFalseHit {
	return KnownFalseHit{
		KnownID:        known.ID,
		ActualID:       actual.ID,
		Title:          actual.Title,
		StartLine:      actual.StartLine,
		EndLine:        actual.EndLine,
		knownPath:      known.Path,
		knownStartLine: known.StartLine,
		knownEndLine:   known.EndLine,
	}
}

func distinctKnownFalseHits(hits []KnownFalseHit) int {
	seen := map[string]bool{}
	for _, hit := range hits {
		seen[hit.KnownID] = true
	}
	return len(seen)
}

func buildReport(evalCase Case, model, effort, plan string, duration time.Duration, result review.Result) Report {
	report := Report{Case: evalCase.Name, Model: model, Effort: effort, Plan: plan, Duration: duration.String(), LogDir: result.LogDir, TotalExpected: len(evalCase.Expected), TotalActual: len(result.Findings), KnownFalseTotal: len(evalCase.KnownFalse)}
	report.Base, report.Head = evalCase.Base, evalCase.Head
	report.TimedOut = result.TimedOut
	report.IncompleteDirections = result.IncompleteDirections
	if result.Coverage != nil {
		report.Coverage = result.Coverage.Status
	}
	report.Agents = result.Agents
	if result.Assessment != nil && report.hasPlanner() {
		report.Verdict = result.Coverage.ReportAssessment(result.Assessment).Verdict
	}
	assigned := make([]bool, len(result.Findings))
	for _, expected := range evalCase.Expected {
		entry := ExpectedReport{Expected: expected, Status: "MISSED"}
		for i, actual := range result.Findings {
			if assigned[i] || !matches(actual, expected) {
				continue
			}
			assigned[i] = true
			entry.Matched = &MatchedActual{ID: actual.ID, Title: actual.Title, StartLine: actual.StartLine, EndLine: actual.EndLine}
			entry.Status = "auto-matched"
			report.MatchedExpected++
			break
		}
		report.Expected = append(report.Expected, entry)
	}
	duplicate := map[int]string{}
	for _, expected := range evalCase.Expected {
		matchedExpected := false
		for _, entry := range report.Expected {
			if entry.ID == expected.ID && entry.Matched != nil {
				matchedExpected = true
			}
		}
		if !matchedExpected {
			continue
		}
		for i, actual := range result.Findings {
			if assigned[i] {
				continue
			}
			if _, exists := duplicate[i]; exists {
				continue
			}
			if matches(actual, expected) {
				duplicate[i] = expected.ID
			}
		}
	}
	for i, actual := range result.Findings {
		if assigned[i] {
			continue
		}
		if !matchesAny(actual, evalCase.Expected) {
			knownHit := false
			for _, known := range evalCase.KnownFalse {
				if matches(actual, known) {
					report.KnownFalseHits = append(report.KnownFalseHits, knownFalseHit(actual, known))
					knownHit = true
					break
				}
			}
			if knownHit {
				continue
			}
		}
		u := UnmatchedActual{Finding: actual, Label: "", DuplicateOf: duplicate[i]}
		report.UnmatchedActual = append(report.UnmatchedActual, u)
	}
	report.Usage = llmUsage(result.Usage)
	report.ZeroUsageTurns = result.ZeroUsageTurns
	report.Failures = result.Failures
	report.EvidenceCheck = result.EvidenceCheck
	report.FilterReport = result.FilterReport
	report.DurationMs = duration.Milliseconds()
	metrics := computeEvalMetrics(
		report.MatchedExpected,
		report.TotalExpected,
		report.TotalActual,
		distinctKnownFalseHits(report.KnownFalseHits),
		report.KnownFalseTotal,
		report.DurationMs,
		report.Usage,
	)
	report.Precision = metrics.Precision
	report.Recall = metrics.Recall
	report.F1 = metrics.F1
	report.TotalTokens = metrics.TotalTokens
	report.CacheHitRate = result.Usage.CacheHitRate()
	if len(evalCase.Expected) > 0 {
		report.AutoRecall = float64(report.MatchedExpected) / float64(len(evalCase.Expected))
	}
	return report
}

func writeReports(dir string, report Report) error {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, "report.json"), data, 0o600); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Eval report: %s\n\n", report.Case)
	fmt.Fprintf(&b, "- model: `%s`\n- effort: `%s`\n- plan: `%s`\n- duration: %s\n- log artifacts: `%s`\n- precision: %.1f%% (%d/%d)\n- auto recall: %d/%d (%.1f%%)\n- F1: %.1f%%\n- actual findings: %d\n- known false positives hit: %d/%d\n- total tokens: %d\n- cache hit rate: %.1f%%\n", report.Model, report.Effort, report.Plan, report.Duration, report.LogDir, report.Precision*100, report.MatchedExpected, report.TotalActual, report.MatchedExpected, report.TotalExpected, report.AutoRecall*100, report.F1*100, report.TotalActual, distinctKnownFalseHits(report.KnownFalseHits), report.KnownFalseTotal, report.TotalTokens, report.CacheHitRate*100)
	switch report.InputKind {
	case gitInput:
		fmt.Fprintf(&b, "- Git base tip: `%s`\n- merge base: `%s`\n- head: `%s`\n", report.Base, report.MergeBase, report.Head)
	case patchInput:
		fmt.Fprintf(&b, "- inline patch SHA-256: `%s`\n", report.PatchSHA256)
	}
	if report.SnapshotWarning != "" {
		fmt.Fprintf(&b, "- snapshot warning: %s\n", escapeCell(report.SnapshotWarning))
	}
	if report.Coverage != "" {
		fmt.Fprintf(&b, "- coverage: %s (%d reviewed files)\n", report.Coverage, report.ReviewedFiles)
	}
	if report.hasPlannerVerdict() {
		fmt.Fprintf(&b, "- planner verdict: %s\n", report.Verdict)
	}
	if report.incomplete() {
		b.WriteString("- incomplete run (excluded by strict comparison)\n")
	}
	if report.Experiments.Any() {
		fmt.Fprintf(&b, "- experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n",
			report.Experiments.ConservativeFilter, report.Experiments.ReasoningFirst, report.Experiments.SearchCheckpointRounds)
	}
	if reason := report.incompleteReason(); reason != "" {
		fmt.Fprintf(&b, "- error: %s\n", escapeCell(reason))
	}
	b.WriteString("\n")
	b.WriteString("## Expected findings\n\n")
	b.WriteString("| expected | expected lines | matched actual | actual lines | status |\n|---|---|---|---|---|\n")
	for _, e := range report.Expected {
		actual := ""
		lines := ""
		if e.Matched != nil {
			actual = fmt.Sprintf("%s %s", e.Matched.ID, e.Matched.Title)
			lines = fmt.Sprintf("%d-%d", e.Matched.StartLine, e.Matched.EndLine)
		}
		fmt.Fprintf(&b, "| %s | %s:%d-%d | %s | %s | %s |\n", e.ID, e.Path, e.StartLine, e.EndLine, actual, lines, e.Status)
	}
	b.WriteString("\n## Known false positives reported\n\n")
	b.WriteString("| known id | known lines | actual id | title | actual lines |\n|---|---|---|---|---|\n")
	for _, hit := range report.KnownFalseHits {
		fmt.Fprintf(&b, "| %s | %s:%d-%d | %s | %s | %d-%d |\n", hit.KnownID, hit.knownPath, hit.knownStartLine, hit.knownEndLine, hit.ActualID, escapeCell(hit.Title), hit.StartLine, hit.EndLine)
	}
	b.WriteString("\n## Unmatched actual findings\n\n")
	b.WriteString("| id | title | scenario | path:lines | example | label |\n|---|---|---|---|---|---|\n")
	for _, f := range report.UnmatchedActual {
		fmt.Fprintf(&b, "| %s | %s | %s | %s:%d-%d | %s | |\n", f.ID, escapeCell(f.Title), escapeCell(f.Scenario), f.Path, f.StartLine, f.EndLine, escapeCell(f.Example))
	}
	b.WriteString("\n## Agents\n\n")
	b.WriteString("| agent | kind | group | turns | tool calls | findings | reminders | failed | error |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range report.Agents {
		calls, _ := json.Marshal(a.Stats.ToolCalls)
		reminders := ""
		if a.Stats.SearchCheckpointFired {
			reminders += "search checkpoint "
		}
		if a.Stats.LimitReminderFired || a.Stats.StopReason != "" {
			if a.Stats.StopReason != "" {
				reminders += "limit(" + string(a.Stats.StopReason) + ") "
			} else {
				reminders += "limit "
			}
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %s | %d | %s | %v | %s |\n", a.Name, a.Kind, a.Group, a.Stats.Turns, escapeCell(string(calls)), a.Findings, reminders, a.Failed, escapeCell(a.Error))
	}
	b.WriteString("\n## Failures\n\n")
	b.WriteString("| agent | group | files | error |\n|---|---|---|---|\n")
	for _, f := range report.Failures {
		fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", f.Agent, f.Group, escapeCell(strings.Join(f.Files, ", ")), escapeCell(f.Error))
	}
	fmt.Fprintf(&b, "\n## Usage\n\n- uncached input: %d\n- cache read: %d\n- cache write: %d\n- output: %d\n- reasoning: %d\n- cache hit rate: %.1f%%\n", report.Usage.UncachedInput, report.Usage.CacheRead, report.Usage.CacheWrite, report.Usage.Output, report.Usage.Reasoning, report.CacheHitRate*100)
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(b.String()), 0o600)
}

func escapeCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.ReplaceAll(s, "\n", " ")
}
