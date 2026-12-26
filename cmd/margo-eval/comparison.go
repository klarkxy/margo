package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

// EvalMetrics holds the unified precision, recall, F1, latency, and token cost
// schema shared between eval/cases and AACR-Bench runs.
type EvalMetrics struct {
	MatchedExpected   int     `json:"matched_expected"`
	TotalExpected     int     `json:"total_expected"`
	TotalActual       int     `json:"total_actual"`
	KnownFalseHits    int     `json:"known_false_hits"`
	KnownFalseTotal   int     `json:"known_false_total"`
	Precision         float64 `json:"precision"`
	Recall            float64 `json:"recall"`
	F1                float64 `json:"f1"`
	DurationMs        int64   `json:"duration_ms"`
	TotalTokens       int     `json:"total_tokens"`
	TotalTurns        int     `json:"total_turns"`
	SearchCheckpoints int     `json:"search_checkpoints"`
	UncachedInput     int     `json:"uncached_input"`
	CacheRead         int     `json:"cache_read"`
	CacheWrite        int     `json:"cache_write"`
	OutputTokens      int     `json:"output_tokens"`
	ReasoningTokens   int     `json:"reasoning_tokens"`
	CacheHitRate      float64 `json:"cache_hit_rate"`
}

func computeEvalMetrics(matched, totalExpected, totalActual, knownFalseHits, knownFalseTotal int, durationMs int64, usage llmUsage) EvalMetrics {
	m := EvalMetrics{
		MatchedExpected: matched,
		TotalExpected:   totalExpected,
		TotalActual:     totalActual,
		KnownFalseHits:  knownFalseHits,
		KnownFalseTotal: knownFalseTotal,
		DurationMs:      durationMs,
		UncachedInput:   usage.UncachedInput,
		CacheRead:       usage.CacheRead,
		CacheWrite:      usage.CacheWrite,
		OutputTokens:    usage.Output,
		ReasoningTokens: usage.Reasoning,
		TotalTokens:     usage.UncachedInput + usage.CacheRead + usage.CacheWrite + usage.Output,
	}
	if totalActual > 0 {
		m.Precision = float64(matched) / float64(totalActual)
	}
	if totalExpected > 0 {
		m.Recall = float64(matched) / float64(totalExpected)
	}
	if m.Precision+m.Recall > 0 {
		m.F1 = 2 * m.Precision * m.Recall / (m.Precision + m.Recall)
	}
	if totalInput := usage.UncachedInput + usage.CacheRead + usage.CacheWrite; totalInput > 0 {
		m.CacheHitRate = float64(usage.CacheRead) / float64(totalInput)
	}
	return m
}

// SuiteReport aggregates metrics across multiple eval/cases or AACR-Bench samples.
type SuiteReport struct {
	Dataset         string             `json:"dataset"`
	Source          string             `json:"source,omitempty"`
	Model           string             `json:"model"`
	Effort          string             `json:"effort"`
	Plan            string             `json:"plan"`
	Experiments     review.Experiments `json:"experiments"`
	ErrorCases      int                `json:"error_cases,omitempty"`
	Metrics         EvalMetrics        `json:"metrics"`
	Cases           []Report           `json:"cases"`
	missingSettings bool
}

func AggregateSuite(dataset, src, model, effort, plan string, exp review.Experiments, reports []Report) SuiteReport {
	var (
		matched, totalExp, totalAct, knownHits, knownTot, errorCases, turns, checkpoints int
		durationMs                                                                       int64
		usage                                                                            llmUsage
	)
	for _, r := range reports {
		if r.incomplete() {
			errorCases++
		}
		matched += r.MatchedExpected
		totalExp += r.TotalExpected
		totalAct += r.TotalActual
		knownHits += distinctKnownFalseHits(r.KnownFalseHits)
		knownTot += r.KnownFalseTotal
		metrics := metricsFromReport(r)
		durationMs += metrics.DurationMs
		turns += metrics.TotalTurns
		checkpoints += metrics.SearchCheckpoints
		usage.UncachedInput += r.Usage.UncachedInput
		usage.CacheRead += r.Usage.CacheRead
		usage.CacheWrite += r.Usage.CacheWrite
		usage.Output += r.Usage.Output
		usage.Reasoning += r.Usage.Reasoning
	}
	metrics := computeEvalMetrics(matched, totalExp, totalAct, knownHits, knownTot, durationMs, usage)
	metrics.TotalTurns, metrics.SearchCheckpoints = turns, checkpoints
	return SuiteReport{
		Dataset:     dataset,
		Source:      src,
		Model:       model,
		Effort:      effort,
		Plan:        plan,
		Experiments: exp,
		ErrorCases:  errorCases,
		Metrics:     metrics,
		Cases:       reports,
	}
}

func WriteSuiteReports(dir string, suite SuiteReport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(suite, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, "suite.json"), data, 0o600); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Eval suite report: %s\n\n", suite.Dataset)
	fmt.Fprintf(&b, "- model: `%s`\n- effort: `%s`\n- plan: `%s`\n- cases: %d\n", suite.Model, suite.Effort, suite.Plan, len(suite.Cases))
	fmt.Fprintf(&b, "- incomplete cases: %d\n", suite.ErrorCases)
	fmt.Fprintf(&b, "- experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n",
		suite.Experiments.ConservativeFilter, suite.Experiments.ReasoningFirst, suite.Experiments.SearchCheckpointRounds)
	fmt.Fprintf(&b, "- precision: %.1f%% (%d/%d)\n- recall: %.1f%% (%d/%d)\n- F1: %.1f%%\n- known false positives hit: %d/%d\n- total latency: %d ms\n- total tokens: %d (cache hit rate: %.1f%%)\n\n",
		suite.Metrics.Precision*100, suite.Metrics.MatchedExpected, suite.Metrics.TotalActual,
		suite.Metrics.Recall*100, suite.Metrics.MatchedExpected, suite.Metrics.TotalExpected,
		suite.Metrics.F1*100,
		suite.Metrics.KnownFalseHits, suite.Metrics.KnownFalseTotal,
		suite.Metrics.DurationMs,
		suite.Metrics.TotalTokens, suite.Metrics.CacheHitRate*100)
	b.WriteString("## Per-case summary\n\n")
	b.WriteString("| case | precision | recall | F1 | actual | known FP | latency (ms) | tokens | snapshot warning | error |\n|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range suite.Cases {
		fmt.Fprintf(&b, "| %s | %.1f%% | %.1f%% | %.1f%% | %d | %d/%d | %d | %d | %s | %s |\n",
			escapeCell(r.Case), r.Precision*100, r.Recall*100, r.F1*100, r.TotalActual,
			distinctKnownFalseHits(r.KnownFalseHits), r.KnownFalseTotal, r.DurationMs, r.TotalTokens, escapeCell(r.SnapshotWarning), escapeCell(r.incompleteReason()))
	}
	return os.WriteFile(filepath.Join(dir, "suite.md"), []byte(b.String()), 0o600)
}

// MetricsDelta captures treatment minus baseline differences for paired A/B evaluation.
type MetricsDelta struct {
	Precision         float64 `json:"delta_precision"`
	Recall            float64 `json:"delta_recall"`
	F1                float64 `json:"delta_f1"`
	KnownFalseHits    int     `json:"delta_known_false_hits"`
	DurationMs        int64   `json:"delta_duration_ms"`
	TotalTokens       int     `json:"delta_total_tokens"`
	TotalTurns        int     `json:"delta_total_turns"`
	SearchCheckpoints int     `json:"delta_search_checkpoints"`
	CacheHitRate      float64 `json:"delta_cache_hit_rate"`
}

// CaseComparison pairs a single case's baseline and treatment metrics.
type CaseComparison struct {
	Case      string       `json:"case"`
	VerdictA  string       `json:"verdict_a,omitempty"`
	VerdictB  string       `json:"verdict_b,omitempty"`
	Baseline  EvalMetrics  `json:"baseline"`
	Treatment EvalMetrics  `json:"treatment"`
	Delta     MetricsDelta `json:"delta"`
}

// ComparisonReport is the machine-readable paired A/B comparison output.
type ComparisonReport struct {
	Diagnostic         string             `json:"diagnostic,omitempty"`
	LabelA             string             `json:"label_a"`
	LabelB             string             `json:"label_b"`
	ExperimentsA       review.Experiments `json:"experiments_a"`
	ExperimentsB       review.Experiments `json:"experiments_b"`
	PairedCases        int                `json:"paired_cases"`
	ComparableVerdicts int                `json:"comparable_verdicts"`
	MatchingVerdicts   int                `json:"matching_verdicts"`
	ErrorCasesA        int                `json:"error_cases_a,omitempty"`
	ErrorCasesB        int                `json:"error_cases_b,omitempty"`
	Baseline           EvalMetrics        `json:"baseline"`
	Treatment          EvalMetrics        `json:"treatment"`
	Delta              MetricsDelta       `json:"delta"`
	Cases              []CaseComparison   `json:"cases"`
	UnmatchedInAOnly   []string           `json:"unmatched_in_a_only,omitempty"`
	UnmatchedInBOnly   []string           `json:"unmatched_in_b_only,omitempty"`
	DuplicateInA       []string           `json:"duplicate_in_a,omitempty"`
	DuplicateInB       []string           `json:"duplicate_in_b,omitempty"`
}

func metricsFromReport(r Report) EvalMetrics {
	durMs := r.DurationMs
	if durMs == 0 && r.Duration != "" {
		if d, err := time.ParseDuration(r.Duration); err == nil {
			durMs = d.Milliseconds()
		}
	}
	m := computeEvalMetrics(
		r.MatchedExpected,
		r.TotalExpected,
		r.TotalActual,
		distinctKnownFalseHits(r.KnownFalseHits),
		r.KnownFalseTotal,
		durMs,
		r.Usage,
	)
	for _, a := range r.Agents {
		m.TotalTurns += a.Stats.Turns
		if a.Stats.SearchCheckpointFired {
			m.SearchCheckpoints++
		}
	}
	return m
}

func diffMetrics(base, treat EvalMetrics) MetricsDelta {
	return MetricsDelta{
		Precision:         treat.Precision - base.Precision,
		Recall:            treat.Recall - base.Recall,
		F1:                treat.F1 - base.F1,
		KnownFalseHits:    treat.KnownFalseHits - base.KnownFalseHits,
		DurationMs:        treat.DurationMs - base.DurationMs,
		TotalTokens:       treat.TotalTokens - base.TotalTokens,
		TotalTurns:        treat.TotalTurns - base.TotalTurns,
		SearchCheckpoints: treat.SearchCheckpoints - base.SearchCheckpoints,
		CacheHitRate:      treat.CacheHitRate - base.CacheHitRate,
	}
}

func (r Report) incomplete() bool { return r.incompleteReason() != "" }

func (r Report) incompleteReason() string {
	switch {
	case r.Error != "":
		return r.Error
	case r.FilterReport != nil && r.FilterReport.Error != "":
		return "filter: " + r.FilterReport.Error
	case r.TimedOut:
		return "timed out"
	case len(r.IncompleteDirections) > 0:
		return "incomplete directions"
	case len(r.Failures) > 0:
		return "review failure"
	case r.Coverage != "" && r.Coverage != store.CoverageComplete:
		return "coverage: " + string(r.Coverage)
	case r.ZeroUsageTurns != 0:
		return fmt.Sprintf("missing input usage (turns: %d)", r.ZeroUsageTurns)
	}
	for _, a := range r.Agents {
		if a.Failed || a.Stats.Failed || a.Error != "" {
			return "agent failure"
		}
	}
	return ""
}

// Strict comparisons are for controlled experiments. The default still
// supports legacy reports, partial intersections and cross-model comparisons.
func validatePair(a, b SuiteReport) error {
	if len(a.Cases) == 0 || len(a.Cases) != len(b.Cases) {
		return fmt.Errorf("expected equal, nonempty case sets")
	}
	if a.missingSettings || b.missingSettings || strings.TrimSpace(a.Model) == "" || strings.TrimSpace(a.Plan) == "" {
		return fmt.Errorf("missing run settings")
	}
	if a.Model != b.Model || a.Effort != b.Effort || a.Plan != b.Plan {
		return fmt.Errorf("model, effort or plan mismatch")
	}
	byName := map[string]Report{}
	for _, suite := range []SuiteReport{a, b} {
		for _, r := range suite.Cases {
			if r.Case == "" {
				return fmt.Errorf("missing case name")
			}
			if reason := r.incompleteReason(); reason != "" {
				return fmt.Errorf("incomplete run for %q: %s", r.Case, reason)
			}
			if r.missingSettings || r.Model != suite.Model || r.Effort != suite.Effort || r.Plan != suite.Plan || r.Experiments != suite.Experiments {
				return fmt.Errorf("inconsistent run settings for %q", r.Case)
			}
			if err := r.validateInput(); err != nil {
				return err
			}
			if err := r.validateMeasurements(); err != nil {
				return err
			}
			if _, err := r.findingIDs(); err != nil {
				return err
			}
		}
	}
	for _, r := range a.Cases {
		byName[r.Case] = r
	}
	for _, rb := range b.Cases {
		ra, ok := byName[rb.Case]
		if !ok {
			return fmt.Errorf("duplicate or unpaired case %q", rb.Case)
		}
		delete(byName, rb.Case)
		if ra.InputKind != rb.InputKind || !strings.EqualFold(ra.PatchSHA256, rb.PatchSHA256) || !strings.EqualFold(ra.MergeBase, rb.MergeBase) || ra.ReviewedFiles != rb.ReviewedFiles {
			return fmt.Errorf("different reviewed inputs for %q", rb.Case)
		}
		if !strings.EqualFold(ra.Base, rb.Base) || !strings.EqualFold(ra.Head, rb.Head) || ra.TotalExpected != rb.TotalExpected || ra.KnownFalseTotal != rb.KnownFalseTotal {
			return fmt.Errorf("different revisions or label counts for %q", rb.Case)
		}
		if !strings.EqualFold(ra.ExpectedSHA256, rb.ExpectedSHA256) {
			return fmt.Errorf("different expected label identities for %q", rb.Case)
		}
		for i := range ra.Expected {
			if ra.Expected[i].Expected != rb.Expected[i].Expected {
				return fmt.Errorf("different expected labels for %q", rb.Case)
			}
		}
	}
	return nil
}

// CompareSuites pairs cases present in both baseline and treatment suites and
// computes aggregate and per-case deltas.
func CompareSuites(labelA, labelB string, a, b SuiteReport) ComparisonReport {
	if labelA == "" {
		labelA = "baseline"
	}
	if labelB == "" {
		labelB = "treatment"
	}
	byA := make(map[string]Report, len(a.Cases))
	var dupA []string
	for _, r := range a.Cases {
		if _, exists := byA[r.Case]; exists {
			dupA = append(dupA, r.Case)
			continue
		}
		byA[r.Case] = r
	}
	byB := make(map[string]Report, len(b.Cases))
	var dupB []string
	for _, r := range b.Cases {
		if _, exists := byB[r.Case]; exists {
			dupB = append(dupB, r.Case)
			continue
		}
		byB[r.Case] = r
	}
	sort.Strings(dupA)
	sort.Strings(dupB)
	var pairedNames []string
	var onlyA, onlyB []string
	for name := range byA {
		if _, ok := byB[name]; ok {
			pairedNames = append(pairedNames, name)
		} else {
			onlyA = append(onlyA, name)
		}
	}
	for name := range byB {
		if _, ok := byA[name]; !ok {
			onlyB = append(onlyB, name)
		}
	}
	sort.Strings(pairedNames)
	sort.Strings(onlyA)
	sort.Strings(onlyB)

	var pairedA, pairedB []Report
	cases := make([]CaseComparison, 0, len(pairedNames))
	errA, errB := 0, 0
	comparable, same := 0, 0
	for _, name := range pairedNames {
		ra, rb := byA[name], byB[name]
		incompleteA, incompleteB := ra.incomplete(), rb.incomplete()
		if incompleteA {
			errA++
		}
		if incompleteB {
			errB++
		}
		if ra.hasPlannerVerdict() && rb.hasPlannerVerdict() {
			comparable++
			if ra.Verdict == rb.Verdict {
				same++
			}
		}
		pairedA = append(pairedA, ra)
		pairedB = append(pairedB, rb)
		ma, mb := metricsFromReport(ra), metricsFromReport(rb)
		cases = append(cases, CaseComparison{
			Case:      name,
			VerdictA:  ra.Verdict,
			VerdictB:  rb.Verdict,
			Baseline:  ma,
			Treatment: mb,
			Delta:     diffMetrics(ma, mb),
		})
	}
	aggA := AggregateSuite(a.Dataset, a.Source, a.Model, a.Effort, a.Plan, a.Experiments, pairedA).Metrics
	aggB := AggregateSuite(b.Dataset, b.Source, b.Model, b.Effort, b.Plan, b.Experiments, pairedB).Metrics
	return ComparisonReport{
		LabelA:             labelA,
		LabelB:             labelB,
		ExperimentsA:       a.Experiments,
		ExperimentsB:       b.Experiments,
		PairedCases:        len(pairedNames),
		ComparableVerdicts: comparable,
		MatchingVerdicts:   same,
		ErrorCasesA:        errA,
		ErrorCasesB:        errB,
		Baseline:           aggA,
		Treatment:          aggB,
		Delta:              diffMetrics(aggA, aggB),
		Cases:              cases,
		UnmatchedInAOnly:   onlyA,
		UnmatchedInBOnly:   onlyB,
		DuplicateInA:       dupA,
		DuplicateInB:       dupB,
	}
}

func RenderComparisonMarkdown(c ComparisonReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Paired A/B Eval Comparison: %s vs %s\n\n", c.LabelA, c.LabelB)
	if c.Diagnostic != "" {
		fmt.Fprintf(&b, "> Diagnostic only. These scores do not establish accuracy or cost changes. Strict validation failed (%s).\n\n", escapeCell(c.Diagnostic))
	}
	fmt.Fprintf(&b, "- paired cases: %d\n", c.PairedCases)
	if c.ComparableVerdicts > 0 {
		fmt.Fprintf(&b, "- matching planner verdicts: %d/%d\n", c.MatchingVerdicts, c.ComparableVerdicts)
	}
	if c.ErrorCasesA > 0 || c.ErrorCasesB > 0 {
		fmt.Fprintf(&b, "- error cases: %s=%d, %s=%d\n", c.LabelA, c.ErrorCasesA, c.LabelB, c.ErrorCasesB)
	}
	if len(c.DuplicateInA) > 0 || len(c.DuplicateInB) > 0 {
		fmt.Fprintf(&b, "- duplicate case names ignored: %s=%d, %s=%d\n", c.LabelA, len(c.DuplicateInA), c.LabelB, len(c.DuplicateInB))
	}
	fmt.Fprintf(&b, "- %s experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n",
		c.LabelA, c.ExperimentsA.ConservativeFilter, c.ExperimentsA.ReasoningFirst, c.ExperimentsA.SearchCheckpointRounds)
	fmt.Fprintf(&b, "- %s experiments: conservative_filter=%v, reasoning_first=%v, search_checkpoint=%d\n\n",
		c.LabelB, c.ExperimentsB.ConservativeFilter, c.ExperimentsB.ReasoningFirst, c.ExperimentsB.SearchCheckpointRounds)

	b.WriteString("## Aggregate metrics\n\n")
	fmt.Fprintf(&b, "| metric | %s | %s | delta (%s - %s) |\n|---|---|---|---|\n", c.LabelA, c.LabelB, c.LabelB, c.LabelA)
	fmt.Fprintf(&b, "| Precision | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.Precision*100, c.Treatment.Precision*100, c.Delta.Precision*100)
	fmt.Fprintf(&b, "| Recall | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.Recall*100, c.Treatment.Recall*100, c.Delta.Recall*100)
	fmt.Fprintf(&b, "| F1 | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.F1*100, c.Treatment.F1*100, c.Delta.F1*100)
	fmt.Fprintf(&b, "| Known FP hits | %d/%d | %d/%d | %+d |\n", c.Baseline.KnownFalseHits, c.Baseline.KnownFalseTotal, c.Treatment.KnownFalseHits, c.Treatment.KnownFalseTotal, c.Delta.KnownFalseHits)
	fmt.Fprintf(&b, "| Latency (ms) | %d | %d | %+d |\n", c.Baseline.DurationMs, c.Treatment.DurationMs, c.Delta.DurationMs)
	fmt.Fprintf(&b, "| Total tokens | %d | %d | %+d |\n", c.Baseline.TotalTokens, c.Treatment.TotalTokens, c.Delta.TotalTokens)
	fmt.Fprintf(&b, "| Agent turns | %d | %d | %+d |\n", c.Baseline.TotalTurns, c.Treatment.TotalTurns, c.Delta.TotalTurns)
	fmt.Fprintf(&b, "| Agents firing a search checkpoint | %d | %d | %+d |\n", c.Baseline.SearchCheckpoints, c.Treatment.SearchCheckpoints, c.Delta.SearchCheckpoints)
	fmt.Fprintf(&b, "| Cache hit rate | %.1f%% | %.1f%% | %+.1f%% |\n", c.Baseline.CacheHitRate*100, c.Treatment.CacheHitRate*100, c.Delta.CacheHitRate*100)

	b.WriteString("\n## Per-case paired breakdown\n\n")
	fmt.Fprintf(&b, "| case | %s F1 | %s F1 | delta F1 | delta P | delta R | delta tokens | delta latency (ms) |\n|---|---|---|---|---|---|---|---|\n", c.LabelA, c.LabelB)
	for _, row := range c.Cases {
		fmt.Fprintf(&b, "| %s | %.1f%% | %.1f%% | %+.1f%% | %+.1f%% | %+.1f%% | %+d | %+d |\n",
			escapeCell(row.Case), row.Baseline.F1*100, row.Treatment.F1*100,
			row.Delta.F1*100, row.Delta.Precision*100, row.Delta.Recall*100,
			row.Delta.TotalTokens, row.Delta.DurationMs)
	}
	return b.String()
}

func WriteComparisonReports(dir string, c ComparisonReport) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(filepath.Join(dir, "comparison.json"), data, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "comparison.md"), []byte(RenderComparisonMarkdown(c)), 0o600)
}

func loadSuiteOrReport(target string) (SuiteReport, error) {
	info, err := os.Stat(target)
	if err != nil {
		return SuiteReport{}, err
	}
	if info.IsDir() {
		suiteFile := filepath.Join(target, "suite.json")
		if _, err := os.Stat(suiteFile); err == nil {
			target = suiteFile
		} else {
			target = filepath.Join(target, "report.json")
		}
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return SuiteReport{}, err
	}
	var probe struct {
		settingFields
		Dataset string            `json:"dataset"`
		Cases   []json.RawMessage `json:"cases"`
	}
	if err := json.Unmarshal(data, &probe); err == nil && (probe.Cases != nil || probe.Dataset != "") {
		var suite SuiteReport
		if err := json.Unmarshal(data, &suite); err != nil {
			return SuiteReport{}, err
		}
		suite.missingSettings = probe.missing()
		return suite, nil
	}
	var single Report
	if err := json.Unmarshal(data, &single); err != nil {
		return SuiteReport{}, err
	}
	if single.Case == "" {
		return SuiteReport{}, fmt.Errorf("%s: unrecognized eval report JSON", target)
	}
	return AggregateSuite("single", target, single.Model, single.Effort, single.Plan, single.Experiments, []Report{single}), nil
}

func runCompareCommand(args []string) int {
	if len(args) < 2 {
		fmt.Fprint(os.Stderr, "usage: margo-eval compare <baseline-report-or-dir> <treatment-report-or-dir> [--label-a baseline] [--label-b treatment] [--strict] [--out DIR]\n")
		return 2
	}
	pathA, pathB := args[0], args[1]
	fs := flag.NewFlagSet("compare", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	labelA := fs.String("label-a", "baseline", "label for baseline run")
	labelB := fs.String("label-b", "treatment", "label for treatment run")
	strict := fs.Bool("strict", false, "require matching measured inputs, complete costs and agents, aligned labels and model settings")
	outFlag := fs.String("out", "", "optional output directory for comparison.json and comparison.md")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	suiteA, err := loadSuiteOrReport(pathA)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	suiteB, err := loadSuiteOrReport(pathB)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	validationErr := validatePair(suiteA, suiteB)
	if *strict && validationErr != nil {
		fmt.Fprintln(os.Stderr, validationErr)
		return 1
	}
	comparison := CompareSuites(*labelA, *labelB, suiteA, suiteB)
	if validationErr != nil {
		comparison.Diagnostic = validationErr.Error()
	}
	if *outFlag != "" {
		if err := WriteComparisonReports(*outFlag, comparison); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("comparison report: %s\n", *outFlag)
		return 0
	}
	fmt.Print(RenderComparisonMarkdown(comparison))
	return 0
}
