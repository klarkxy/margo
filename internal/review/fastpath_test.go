package review

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestEligibleForSinglePassFastPath(t *testing.T) {
	smallInput := makeDiffInput(t, 2, 20)
	smallReviewed := smallInput.Diff.Reviewed()
	smallCommon := BuildCommonWithBudget(smallInput, "en", 128_000)

	baseOpts := Options{
		Input:           smallInput,
		Language:        "en",
		SmallPRFastPath: true,
	}

	if !eligibleForSinglePassFastPath(baseOpts, smallCommon, smallReviewed, nil) {
		t.Fatal("expected eligible small PR to qualify for single-pass fast path")
	}

	t.Run("disabled by option", func(t *testing.T) {
		opts := baseOpts
		opts.SmallPRFastPath = false
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected SmallPRFastPath=false to opt out")
		}
	})

	t.Run("too many files", func(t *testing.T) {
		in := makeDiffInput(t, 4, 10)
		opts := baseOpts
		opts.Input = in
		if eligibleForSinglePassFastPath(opts, BuildCommonWithBudget(in, "en", 128_000), in.Diff.Reviewed(), nil) {
			t.Fatal("expected 4-file diff to opt out")
		}
	})

	t.Run("too many lines", func(t *testing.T) {
		in := makeDiffInput(t, 2, 60) // 120 lines > 100
		opts := baseOpts
		opts.Input = in
		if eligibleForSinglePassFastPath(opts, BuildCommonWithBudget(in, "en", 128_000), in.Diff.Reviewed(), nil) {
			t.Fatal("expected >100-line diff to opt out")
		}
	})

	t.Run("folded or non-full diff", func(t *testing.T) {
		nonFull := smallCommon
		nonFull.FullDiff = false
		if eligibleForSinglePassFastPath(baseOpts, nonFull, smallReviewed, nil) {
			t.Fatal("expected non-full diff to opt out")
		}
		folded := smallCommon
		folded.FoldedFiles = map[string]bool{"f1.go": true}
		if eligibleForSinglePassFastPath(baseOpts, folded, smallReviewed, nil) {
			t.Fatal("expected folded diff to opt out")
		}
	})

	t.Run("prior findings or refresh prior", func(t *testing.T) {
		inWithPrior := *smallInput
		inWithPrior.Prior = []source.PriorFinding{{Finding: finding.Finding{ID: "f1"}}}
		opts := baseOpts
		opts.Input = &inWithPrior
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected prior findings to opt out")
		}
		opts = baseOpts
		opts.RefreshPrior = func(context.Context) ([]source.PriorFinding, error) { return nil, nil }
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected RefreshPrior to opt out")
		}
	})

	t.Run("target only", func(t *testing.T) {
		opts := baseOpts
		opts.TargetOnly = true
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected TargetOnly to opt out")
		}
	})

	t.Run("heavy intensity", func(t *testing.T) {
		opts := baseOpts
		opts.Intensity = store.IntensityHeavy
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected heavy intensity to opt out")
		}
	})

	t.Run("explicit survey turns", func(t *testing.T) {
		opts := baseOpts
		opts.SurveyTurns = store.TurnLimits{Max: 10}
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected explicit SurveyTurns to opt out")
		}
	})

	t.Run("truncated requirement discussion", func(t *testing.T) {
		inWithIssue := *smallInput
		inWithIssue.PR = &source.PRRef{
			Owner: "acme", Repo: "app", Number: 1,
			Issues: []source.LinkedIssue{{
				Number:       12,
				Relation:     "requirement",
				CommentCount: 10,
				Comments:     []source.IssueComment{{Author: "a", Body: "only 1 shown"}},
			}},
		}
		opts := baseOpts
		opts.Input = &inWithIssue
		if eligibleForSinglePassFastPath(opts, smallCommon, smallReviewed, nil) {
			t.Fatal("expected truncated requirement discussion to opt out")
		}
	})

	t.Run("rendered requirement comment truncated in prompt", func(t *testing.T) {
		inWithLongComment := *smallInput
		inWithLongComment.PR = &source.PRRef{
			Owner: "acme", Repo: "app", Number: 1,
			Issues: []source.LinkedIssue{{
				Number:       15,
				Relation:     "closing",
				CommentCount: 1,
				Comments:     []source.IssueComment{{Author: "a", Body: strings.Repeat("requirement detail ", 80)}},
			}},
		}
		opts := baseOpts
		opts.Input = &inWithLongComment
		rendered := BuildCommonWithBudget(&inWithLongComment, "en", 128_000)
		if !strings.Contains(rendered.Change, "[comment truncated]") {
			t.Fatalf("test fixture did not trigger rendered comment truncation")
		}
		if eligibleForSinglePassFastPath(opts, rendered, smallReviewed, nil) {
			t.Fatal("expected rendered truncated requirement comment to opt out")
		}
	})

	t.Run("existing multi-stage checkpoint", func(t *testing.T) {
		cp := &checkpointCoordinator{cp: Checkpoint{SurveyDone: true}}
		if eligibleForSinglePassFastPath(baseOpts, smallCommon, smallReviewed, cp) {
			t.Fatal("expected existing SurveyDone checkpoint to opt out")
		}
		cpDirs := &checkpointCoordinator{cp: Checkpoint{Directions: []Direction{{Name: "d1"}}}}
		if eligibleForSinglePassFastPath(baseOpts, smallCommon, smallReviewed, cpDirs) {
			t.Fatal("expected existing Directions checkpoint to opt out")
		}
	})
}

func TestSinglePassFastPathRunsOneAgentPreservesPrefixAndOutputs(t *testing.T) {
	input := makeDiffInput(t, 2, 15)
	expectedCommon := BuildCommonWithBudget(input, "en", effectiveContextWindow("fake", 0))

	var calls atomic.Int32
	var capturedReq llm.Request
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		calls.Add(1)
		capturedReq = req
		return []llm.Event{
			{Kind: llm.EventTextDelta, Text: `{
				"findings": [{
					"kind": "bug",
					"severity": "error",
					"path": "f1.go",
					"start_line": 1,
					"end_line": 1,
					"title": "nil dereference on startup",
					"scenario": "f1.go line 1 dereferences nil pointer",
					"evidence": [{"path": "f1.go", "start_line": 1, "end_line": 1, "note": "added line"}]
				}],
				"assessment": {
					"verdict": "approved",
					"summary": "- Updates f1.go and f2.go.\n- No missing tests observed.",
					"direction": ""
				}
			}`},
			{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, CacheRead: 400, Output: 50}},
			{Kind: llm.EventDone, StopReason: "stop"},
		}
	}}

	artifacts, err := NewArtifactsWithOptions(ArtifactsOptions{Debug: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(t.Context(), Options{
		Input:           input,
		Client:          st,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Artifacts:       artifacts,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 LLM call for single-pass fast path, got %d", calls.Load())
	}

	// Verify byte-identical L0 + L1 + L2 prompt-cache prefix.
	if capturedReq.System != expectedCommon.System {
		t.Fatal("L0 system prompt mismatch")
	}
	if len(capturedReq.Messages) == 0 || len(capturedReq.Messages[0].Parts) < 3 {
		t.Fatalf("unexpected initial message shape: %+v", capturedReq.Messages)
	}
	if capturedReq.Messages[0].Parts[0].Text != expectedCommon.Repository || !capturedReq.Messages[0].Parts[0].Cache {
		t.Fatal("L1 repository prompt prefix or cache mark mismatch")
	}
	if capturedReq.Messages[0].Parts[1].Text != expectedCommon.Change || !capturedReq.Messages[0].Parts[1].Cache {
		t.Fatal("L2 change prompt prefix or cache mark mismatch")
	}
	if !strings.Contains(capturedReq.Messages[0].Parts[2].Text, "# Your task: review the change") {
		t.Fatalf("unexpected task template: %q", capturedReq.Messages[0].Parts[2].Text)
	}

	// Verify Result, Assessment, Findings, Agents, Manifest, Coverage, and Metrics.
	if len(res.Findings) != 1 || res.Findings[0].Title != "nil dereference on startup" {
		t.Fatalf("unexpected findings: %+v", res.Findings)
	}
	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("unexpected assessment: %+v", res.Assessment)
	}
	if len(res.Agents) != 1 || res.Agents[0].Name != "reviewer-d1" || res.Agents[0].Kind != "reviewer" {
		t.Fatalf("unexpected agents: %+v", res.Agents)
	}
	if res.Manifest == nil || res.Manifest.Status != store.CoverageComplete || res.Manifest.Mode != "survey" {
		t.Fatalf("unexpected manifest: %+v", res.Manifest)
	}
	if res.Coverage == nil || res.Coverage.CompletedFiles != 2 || res.Coverage.SelectedFiles != 2 || res.Coverage.CompletedDirections != 1 {
		t.Fatalf("unexpected coverage: %+v", res.Coverage)
	}
	rawMetrics, err := os.ReadFile(filepath.Join(res.LogDir, "metrics.json"))
	if err != nil {
		t.Fatalf("read metrics.json: %v", err)
	}
	var m RunMetrics
	if err := json.Unmarshal(rawMetrics, &m); err != nil {
		t.Fatalf("unmarshal metrics.json: %v", err)
	}
	if len(m.Agents) != 1 || m.Agents[0].Name != "reviewer-d1" || len(m.Directions) != 1 || m.Directions[0].CandidatesCount != 1 {
		t.Fatalf("unexpected metrics: %+v", m)
	}
}

func TestSinglePassFastPathNeedsDecisionRequiresDecisionBasis(t *testing.T) {
	input := makeDiffInput(t, 1, 5)
	var calls atomic.Int32
	var retryPrompt string
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		n := calls.Add(1)
		if n == 1 {
			// Missing decision_basis should trigger a retry prompt.
			return terminalEvents("", `{"findings":[],"assessment":{"verdict":"needs-decision","summary":"- Changes behavior.","direction":"Should we keep legacy fallback?"}}`)
		}
		last := req.Messages[len(req.Messages)-1]
		for _, p := range last.Parts {
			retryPrompt += p.Text
		}
		return terminalEvents("", `{"findings":[],"decision_basis":{"path":"f1.go","head_start":1},"assessment":{"verdict":"needs-decision","summary":"- Changes behavior.","direction":"Should we keep legacy fallback?"}}`)
	}}

	res, err := Run(t.Context(), Options{
		Input:           input,
		Client:          st,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Artifacts:       &Artifacts{Dir: t.TempDir()},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected retry for missing decision_basis (2 turns), got %d", calls.Load())
	}
	if strings.Contains(strings.ToLower(retryPrompt), "survey") {
		t.Fatalf("single-pass decision_basis retry must not reference skipped survey: %q", retryPrompt)
	}
	if res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentNeedsDecision {
		t.Fatalf("unexpected assessment: %+v", res.Assessment)
	}
}

func TestSinglePassFastPathWithConservativeFilterInheritsWarmHistory(t *testing.T) {
	input := makeDiffInput(t, 1, 5)
	bugTitle := "Unverified third-party library behavior"
	bugID := finding.Fingerprint(finding.KindBug, "f1.go", bugTitle)
	var filterSawHistory bool
	var calls atomic.Int32

	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		calls.Add(1)
		last := req.Messages[len(req.Messages)-1]
		var task strings.Builder
		for _, p := range last.Parts {
			task.WriteString(p.Text)
		}
		if strings.Contains(task.String(), "conservative secondary verification filter") {
			filterSawHistory = len(req.Messages) > 1
			return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","repo_grounded_contradiction":false,"ground":"downgrade_unverified_dependency_or_asset","reasoning":"Dependency internals were not read."}],"comment_ids":[],"downgrade_to_investigate":["`+bugID+`"]}`)
		}
		return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"f1.go","start_line":1,"end_line":1,"title":"`+bugTitle+`","scenario":"speculates about third-party internals","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}]}],"assessment":{"verdict":"approved","summary":"- Small change.","direction":""}}`)
	}}

	res, err := Run(t.Context(), Options{
		Input:           input,
		Client:          st,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Artifacts:       &Artifacts{Dir: t.TempDir()},
		Experiments:     Experiments{ConservativeFilter: true},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (single-pass + conservative filter), got %d", calls.Load())
	}
	if !filterSawHistory {
		t.Fatal("expected conservative filter to inherit warm single-pass history")
	}
	if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindInvestigate {
		t.Fatalf("expected downgraded finding, got %+v", res.Findings)
	}
}

func TestSinglePassFastPathCheckpointReuseRestoresCandidatesAndAssessment(t *testing.T) {
	input := makeDiffInput(t, 1, 5)
	cpStore := NewCheckpointStore(t.TempDir())
	common := BuildCommonWithBudget(input, "en", effectiveContextWindow("fake", 0))
	opts := Options{
		Input:           input,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Checkpoints:     cpStore,
	}
	key := ComputeInputFingerprint(common, opts)
	savedCP := &Checkpoint{
		Version: checkpointFormatVersion,
		Key:     key,
		CompletedReviewers: map[string]CompletedReviewer{
			"d:1": {
				Candidates: []finding.Candidate{{
					Kind:      finding.KindBug,
					Severity:  finding.SeverityError,
					Path:      "f1.go",
					StartLine: 1,
					EndLine:   1,
					Title:     "reused finding",
					Scenario:  "saved in checkpoint",
					Evidence:  []finding.Ref{{Path: "f1.go", StartLine: 1, EndLine: 1, Note: "line 1"}},
				}},
				Assessment: &finding.Assessment{
					Verdict: finding.AssessmentApproved,
					Summary: "- Restored from checkpoint.",
				},
				Report: AgentReport{Name: "reviewer-d1", Kind: "reviewer", Group: 1, Direction: "1. " + singlePassDirectionName},
			},
		},
	}
	if err := cpStore.Save(savedCP); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		calls.Add(1)
		return terminalEvents("", `{"findings":[]}`)
	}}
	opts.Client = st
	opts.Artifacts = &Artifacts{Dir: t.TempDir()}

	res, err := Run(t.Context(), opts)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 model calls on checkpoint reuse, got %d", calls.Load())
	}
	if len(res.Findings) != 1 || res.Findings[0].Title != "reused finding" {
		t.Fatalf("expected restored finding, got %+v", res.Findings)
	}
	if res.Assessment == nil || res.Assessment.Summary != "- Restored from checkpoint." {
		t.Fatalf("expected restored assessment, got %+v", res.Assessment)
	}
	if res.Coverage == nil || res.Coverage.ReusedFiles != 1 || res.Coverage.ReusedDirections != 1 {
		t.Fatalf("expected reused coverage counts, got %+v", res.Coverage)
	}
}

func TestSinglePassFastPathReasoningFirstSchema(t *testing.T) {
	input := makeDiffInput(t, 1, 5)
	var sawPrompt string
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		sawPrompt = req.Messages[0].Parts[2].Text
		return terminalEvents("", `{"findings":[{"path":"f1.go","start_line":1,"end_line":1,"title":"bug","scenario":"bad","evidence":[{"path":"f1.go","start_line":1,"end_line":1,"note":"line 1"}],"kind":"bug","severity":"error"}],"assessment":{"summary":"- Summary first.","direction":"","verdict":"approved"}}`)
	}}
	res, err := Run(t.Context(), Options{
		Input:           input,
		Client:          st,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Artifacts:       &Artifacts{Dir: t.TempDir()},
		Experiments:     Experiments{ReasoningFirst: true},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if strings.Index(sawPrompt, `"summary"`) > strings.Index(sawPrompt, `"verdict"`) {
		t.Fatal("expected reasoning-first assessment field ordering in single-pass prompt")
	}
	if len(res.Findings) != 1 || res.Assessment == nil || res.Assessment.Verdict != finding.AssessmentApproved {
		t.Fatalf("unexpected result: findings=%+v assessment=%+v", res.Findings, res.Assessment)
	}
}

func TestSinglePassFastPathFallsBackToMultiStageWhenNotEligible(t *testing.T) {
	// 4 files exceeds the <=3 files small-PR threshold.
	input := makeDiffInput(t, 4, 10)
	var sawSurvey, sawPlan, sawDir atomic.Bool
	st := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		var task strings.Builder
		for _, p := range last.Parts {
			task.WriteString(p.Text)
		}
		text := task.String()
		switch {
		case strings.Contains(text, "# Your task: survey the change"):
			sawSurvey.Store(true)
			return terminalEvents("", "1. Purpose: multi-file.\n2. Facts: f1..f4.\n3. Open questions: none.")
		case strings.Contains(text, "# Next task: plan the review"):
			sawPlan.Store(true)
			return terminalEvents("", `{"assessment":{"verdict":"approved","summary":"- Multi-file change.","direction":""},"directions":[{"name":"flow","focus":"check f1..f4","questions":["ok?"]}]}`)
		case strings.Contains(text, "# Next task: review direction"):
			sawDir.Store(true)
			return terminalEvents("", `{"findings":[]}`)
		default:
			t.Errorf("unexpected prompt in multi-stage fallback: %q", text)
			return terminalEvents("", `{"findings":[]}`)
		}
	}}

	res, err := Run(t.Context(), Options{
		Input:           input,
		Client:          st,
		Model:           "fake",
		Language:        "en",
		SmallPRFastPath: true,
		Artifacts:       &Artifacts{Dir: t.TempDir()},
		Timeout:         10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !sawSurvey.Load() || !sawPlan.Load() || !sawDir.Load() {
		t.Fatalf("expected multi-stage pipeline for 4-file diff: survey=%v plan=%v dir=%v", sawSurvey.Load(), sawPlan.Load(), sawDir.Load())
	}
	if res.Coverage == nil || res.Coverage.CompletedFiles != 4 {
		t.Fatalf("unexpected coverage: %+v", res.Coverage)
	}
}

func TestSinglePassFastPathEmptyDiffNotTriggered(t *testing.T) {
	input := &source.ReviewInput{Mode: source.ModeWorktree, Diff: &diff.Set{}}
	if eligibleForSinglePassFastPath(Options{Input: input, SmallPRFastPath: true}, CommonPrompts{FullDiff: true}, nil, nil) {
		t.Fatal("expected empty diff to not trigger fast path")
	}
}

func TestSinglePassFastPathFingerprintScopedToEligiblePRs(t *testing.T) {
	small := makeDiffInput(t, 2, 10)
	smallCommon := BuildCommonWithBudget(small, "en", 128_000)
	smallOff := ComputeInputFingerprint(smallCommon, Options{Input: small, Language: "en", SmallPRFastPath: false})
	smallOn := ComputeInputFingerprint(smallCommon, Options{Input: small, Language: "en", SmallPRFastPath: true})
	if smallOff == smallOn {
		t.Fatal("expected eligible small PR fingerprint to distinguish single-pass fast path")
	}

	large := makeDiffInput(t, 4, 10)
	largeCommon := BuildCommonWithBudget(large, "en", 128_000)
	largeOff := ComputeInputFingerprint(largeCommon, Options{Input: large, Language: "en", SmallPRFastPath: false})
	largeOn := ComputeInputFingerprint(largeCommon, Options{Input: large, Language: "en", SmallPRFastPath: true})
	if largeOff != largeOn {
		t.Fatal("expected ineligible multi-stage PR fingerprint to be unaffected by SmallPRFastPath")
	}

	// Cross-context-window failover (full vs folded diff) must keep the
	// small-PR input fingerprint invariant for --fresh lease stability.
	foldedCommon := smallCommon
	foldedCommon.FullDiff = false
	foldedCommon.FoldedFiles = map[string]bool{"f1.go": true}
	smallFolded := ComputeInputFingerprint(foldedCommon, Options{Input: small, Language: "en", SmallPRFastPath: true})
	if smallOn != smallFolded {
		t.Fatal("expected small-PR fingerprint to remain stable across full vs folded diff budgets")
	}
}
