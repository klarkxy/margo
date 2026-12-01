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
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

type Case struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Repo        string     `json:"repo"`
	Base        string     `json:"base"`
	Head        string     `json:"head"`
	Expected    []Expected `json:"expected"`
	Setup       []string   `json:"setup"`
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

func run(args []string) int {
	if len(args) < 2 || args[0] != "run" {
		fmt.Fprint(os.Stderr, "usage: margo-eval run <case.json> [--model M] [--effort E] [--verify independent|fork] [--out DIR]\n")
		return 2
	}
	casePath := args[1]
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	modelFlag := fs.String("model", "", "model id")
	effortFlag := fs.String("effort", "", "reasoning effort")
	verifyFlag := fs.String("verify", "", "verification mode")
	outFlag := fs.String("out", "", "output directory")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	data, err := os.ReadFile(casePath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var evalCase Case
	if err := json.Unmarshal(data, &evalCase); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	model := *modelFlag
	if model == "" {
		model = cfg.Model
	}
	if model == "" {
		fmt.Fprintln(os.Stderr, "no model configured; pass --model")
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
	repoDir, err := prepareRepo(ctx, evalCase)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resolved, err := llm.ClientForModel(ctx, cfg, model)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	input, cleanup, err := source.Prepare(ctx, source.Options{RepoDir: repoDir, Base: evalCase.Base, Head: evalCase.Head})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer cleanup()
	started := time.Now()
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
	duration := time.Since(started)
	outDir := *outFlag
	if outDir == "" {
		cache, err := store.CacheDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		outDir = filepath.Join(cache, "eval", "runs", fmt.Sprintf("%s-%s-%s", time.Now().Format("20060102-150405"), sanitize(evalCase.Name), sanitize(model)))
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	report := buildReport(evalCase, model, effort, verify, duration, result)
	if err := writeReports(outDir, report); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("report: %s\nlog artifacts: %s\n", outDir, result.LogDir)
	return 0
}

func git(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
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
		cmd := exec.CommandContext(ctx, "git", "clone", evalCase.Repo, dir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git clone: %s", strings.TrimSpace(string(out)))
		}
	}
	missing := false
	for _, sha := range []string{evalCase.Base, evalCase.Head} {
		cmd := exec.CommandContext(ctx, "git", "cat-file", "-e", sha+"^{commit}")
		cmd.Dir = dir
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

type RejectedCandidate struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Reason string `json:"reason"`
}

type Report struct {
	Case            string               `json:"case"`
	Model           string               `json:"model"`
	Effort          string               `json:"effort"`
	Verify          string               `json:"verify"`
	Duration        string               `json:"duration"`
	LogDir          string               `json:"log_dir"`
	Expected        []ExpectedReport     `json:"expected"`
	UnmatchedActual []UnmatchedActual    `json:"unmatched_actual"`
	Rejected        []RejectedCandidate  `json:"rejected_candidates"`
	Usage           llmUsage             `json:"usage"`
	Agents          []review.AgentReport `json:"agents"`
	Failures        []review.Failure     `json:"failures"`
	Unverified      []finding.Candidate  `json:"unverified_candidates"`
	CacheHitRate    float64              `json:"cache_hit_rate"`
	AutoRecall      float64              `json:"auto_recall"`
	MatchedExpected int                  `json:"matched_expected"`
	TotalExpected   int                  `json:"total_expected"`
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

func buildReport(evalCase Case, model, effort, verify string, duration time.Duration, result review.Result) Report {
	report := Report{Case: evalCase.Name, Model: model, Effort: effort, Verify: verify, Duration: duration.String(), LogDir: result.LogDir, TotalExpected: len(evalCase.Expected)}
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
		u := UnmatchedActual{Finding: actual, Label: "", DuplicateOf: duplicate[i]}
		report.UnmatchedActual = append(report.UnmatchedActual, u)
	}
	candidates := map[string]finding.Candidate{}
	for _, c := range result.Candidates {
		candidates[c.ID] = c
	}
	for _, v := range result.Verdicts {
		if v.Verdict != "rejected" {
			continue
		}
		title := v.ID
		if c, ok := candidates[v.ID]; ok {
			title = c.Title
		}
		report.Rejected = append(report.Rejected, RejectedCandidate{ID: v.ID, Title: title, Reason: v.Reason})
	}
	report.Usage = llmUsage(result.Usage)
	report.Agents = result.Agents
	report.Failures = result.Failures
	report.Unverified = result.Unverified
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
	fmt.Fprintf(&b, "- model: `%s`\n- effort: `%s`\n- verify: `%s`\n- duration: %s\n- log artifacts: `%s`\n- auto recall: %d/%d (%.1f%%)\n- cache hit rate: %.1f%%\n\n", report.Model, report.Effort, report.Verify, report.Duration, report.LogDir, report.MatchedExpected, report.TotalExpected, report.AutoRecall*100, report.CacheHitRate*100)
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
	b.WriteString("\n## Unmatched actual findings\n\n")
	b.WriteString("| id | title | scenario | path:lines | example | label |\n|---|---|---|---|---|---|\n")
	for _, f := range report.UnmatchedActual {
		fmt.Fprintf(&b, "| %s | %s | %s | %s:%d-%d | %s | |\n", f.ID, escapeCell(f.Title), escapeCell(f.Scenario), f.Path, f.StartLine, f.EndLine, escapeCell(f.Example))
	}
	b.WriteString("\n## Agents\n\n")
	b.WriteString("| agent | kind | group | turns | tool calls | findings | verdicts | reminders | failed | error |\n|---|---|---|---|---|---|---|---|---|\n")
	for _, a := range report.Agents {
		calls, _ := json.Marshal(a.Stats.ToolCalls)
		reminders := ""
		if a.Stats.LimitReminderFired {
			reminders += "limit "
		}
		if a.Stats.TextReminderFired {
			reminders += "text"
		}
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %s | %d | %d | %s | %v | %s |\n", a.Name, a.Kind, a.Group, a.Stats.Turns, escapeCell(string(calls)), a.Findings, a.Verdicts, reminders, a.Failed, escapeCell(a.Error))
	}
	b.WriteString("\n## Failures\n\n")
	b.WriteString("| agent | group | files | error |\n|---|---|---|---|\n")
	for _, f := range report.Failures {
		fmt.Fprintf(&b, "| %s | %d | %s | %s |\n", f.Agent, f.Group, escapeCell(strings.Join(f.Files, ", ")), escapeCell(f.Error))
	}
	b.WriteString("\n## Unverified candidates\n\n")
	b.WriteString("| id | title | path:lines |\n|---|---|---|\n")
	for _, c := range report.Unverified {
		fmt.Fprintf(&b, "| %s | %s | %s:%d-%d |\n", c.ID, escapeCell(c.Title), c.Path, c.StartLine, c.EndLine)
	}
	b.WriteString("\n## Rejected candidates\n\n")
	b.WriteString("| id | title | verifier reason |\n|---|---|---|\n")
	for _, r := range report.Rejected {
		fmt.Fprintf(&b, "| %s | %s | %s |\n", r.ID, escapeCell(r.Title), escapeCell(r.Reason))
	}
	fmt.Fprintf(&b, "\n## Usage\n\n- uncached input: %d\n- cache read: %d\n- cache write: %d\n- output: %d\n- reasoning: %d\n- cache hit rate: %.1f%%\n", report.Usage.UncachedInput, report.Usage.CacheRead, report.Usage.CacheWrite, report.Usage.Output, report.Usage.Reasoning, report.CacheHitRate*100)
	return os.WriteFile(filepath.Join(dir, "report.md"), []byte(b.String()), 0o600)
}

func escapeCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.ReplaceAll(s, "\n", " ")
}
