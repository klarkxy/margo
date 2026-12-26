package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/structured"
)

func TestConservativeFilterSchemaOrdersAnalysisBeforeCommentIDs(t *testing.T) {
	schema := string(conservativeFilterSchema())

	// Verify order in "required".
	reqIdx := strings.Index(schema, `"required"`)
	if reqIdx < 0 {
		t.Fatal("schema missing required array")
	}
	reqLine := schema[reqIdx:]
	if nl := strings.IndexByte(reqLine, '\n'); nl > 0 {
		reqLine = reqLine[:nl]
	}
	if strings.Index(reqLine, `"analysis"`) < 0 || strings.Index(reqLine, `"comment_ids"`) < 0 {
		t.Fatalf("required array missing analysis or comment_ids: %s", reqLine)
	}
	if strings.Index(reqLine, `"analysis"`) >= strings.Index(reqLine, `"comment_ids"`) {
		t.Fatalf("analysis must appear before comment_ids in required: %s", reqLine)
	}

	// Verify order in "properties".
	propsIdx := strings.Index(schema, `"properties"`)
	props := schema[propsIdx:]
	aIdx := strings.Index(props, `"analysis":`)
	cIdx := strings.Index(props, `"comment_ids":`)
	dIdx := strings.Index(props, `"downgrade_to_investigate":`)
	if aIdx < 0 || cIdx < 0 || dIdx < 0 || aIdx >= cIdx || aIdx >= dIdx {
		t.Fatalf("analysis must appear before comment_ids and downgrade_to_investigate in properties (aIdx=%d, cIdx=%d, dIdx=%d)", aIdx, cIdx, dIdx)
	}

	// Verify order in task prompt format example.
	task := BuildConservativeFilterTask([]finding.Finding{{
		ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError,
		Path: "a.go", StartLine: 1, EndLine: 1, Title: "t", Scenario: "s",
	}}, nil, "en")
	jsonStart := strings.Index(task, "```json")
	if jsonStart < 0 {
		t.Fatal("filter task missing json block")
	}
	block := task[jsonStart:]
	if strings.Index(block, `"analysis"`) >= strings.Index(block, `"comment_ids"`) ||
		strings.Index(block, `"analysis"`) >= strings.Index(block, `"downgrade_to_investigate"`) {
		t.Fatalf("filter task JSON example must place analysis before comment_ids and downgrade_to_investigate:\n%s", block)
	}

	// Verify schema accepts valid payloads (with or without downgrade_to_investigate) and rejects missing fields.
	valid := `{"analysis":[{"id":"f1","protected_category":"none","ground":"ground_a_absent_from_diff","reasoning":"absent"}],"comment_ids":["f1"]}`
	if err := structured.Validate(json.RawMessage(valid), conservativeFilterSchema()); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	validDowngrade := `{"analysis":[{"id":"f1","protected_category":"none","ground":"downgrade_unverified_dependency_or_asset","reasoning":"did not inspect asset"},{"id":"f2","protected_category":"memory_safety","ground":"downgrade_pre_existing_untouched","reasoning":"pre-existing in untouched function"}],"comment_ids":[],"downgrade_to_investigate":["f1","f2"]}`
	if err := structured.Validate(json.RawMessage(validDowngrade), conservativeFilterSchema()); err != nil {
		t.Fatalf("valid downgrade payload rejected: %v", err)
	}
	missingAnalysis := `{"comment_ids":["f1"]}`
	if err := structured.Validate(json.RawMessage(missingAnalysis), conservativeFilterSchema()); err == nil {
		t.Fatal("payload missing analysis should be rejected")
	}
}

func TestApplyConservativeFilterDecisionProtectedVetoAndGrounds(t *testing.T) {
	findings := []finding.Finding{
		{ID: "p-mem", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.c", StartLine: 1, EndLine: 1, Title: "Possible use-after-free on buffer", Scenario: "freed before reuse"},
		{ID: "p-conc", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 2, EndLine: 2, Title: "Data race on shared map", Scenario: "concurrent map write without lock"},
		{ID: "p-link", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "a.h", StartLine: 3, EndLine: 3, Title: "ABI mismatch in exported header", Scenario: "declaration mismatch"},
		{ID: "p-compat", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "api.go", StartLine: 4, EndLine: 4, Title: "Backward compatibility break in wire format", Scenario: "clients fail to decode"},
		{ID: "p-param", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "b.go", StartLine: 5, EndLine: 5, Title: "Unused parameter ctx in handler", Scenario: "ignored parameter"},
		{ID: "p-model", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "c.go", StartLine: 6, EndLine: 6, Title: "Generic title", Scenario: "model marks protected"},
		{ID: "inv-1", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Path: "d.go", StartLine: 7, EndLine: 7, Title: "Check caller intent", Scenario: "investigate item"},
		{ID: "rm-a", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "e.go", StartLine: 8, EndLine: 8, Title: "Wrong constant value", Scenario: "cites code absent from diff"},
		{ID: "rm-b", Kind: finding.KindSecurity, Severity: finding.SeverityError, Path: "f.go", StartLine: 9, EndLine: 9, Title: "Missing auth check", Scenario: "claims auth not checked"},
		{ID: "keep-weak", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "g.go", StartLine: 10, EndLine: 10, Title: "Edge case rounding", Scenario: "borderline bug"},
	}

	decision := ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			// Model tries to remove ALL protected items — veto must block every one!
			{ID: "p-mem", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims safe"},
			{ID: "p-conc", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "claims absent"},
			{ID: "p-link", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "claims absent"},
			{ID: "p-compat", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims compat ok"},
			{ID: "p-param", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims used"},
			{ID: "p-model", ProtectedCategory: ProtectedConcurrency, Ground: GroundLiteralContradiction, Reasoning: "model flagged concurrency yet put in comment_ids"},
			// Model tries to remove investigate item — must stay untouched.
			{ID: "inv-1", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "should not apply to investigate"},
			// Valid Ground A & Ground B removals.
			{ID: "rm-a", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "Cited symbol does not appear anywhere in the subject diff."},
			{ID: "rm-b", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "Line 8 of the diff literally calls requireAuth(ctx) right before line 9."},
			// Model put keep-weak in comment_ids but ground is "keep" — fail-safe keeps it.
			{ID: "keep-weak", ProtectedCategory: ProtectedNone, Ground: GroundKeep, Reasoning: "probably low impact"},
		},
		CommentIDs: []string{"p-mem", "p-conc", "p-link", "p-compat", "p-param", "p-model", "inv-1", "rm-a", "rm-b", "keep-weak"},
	}

	kept, rep := ApplyConservativeFilterDecision(findings, decision)
	if !rep.Enabled {
		t.Fatal("expected report.Enabled=true")
	}
	if len(rep.SkippedInvestigate) != 1 || rep.SkippedInvestigate[0] != "inv-1" {
		t.Fatalf("expected inv-1 skipped, got %+v", rep.SkippedInvestigate)
	}
	if len(rep.Vetoed) != 6 {
		t.Fatalf("expected all 6 protected items vetoed, got %d: %+v", len(rep.Vetoed), rep.Vetoed)
	}
	if len(rep.Removed) != 2 {
		t.Fatalf("expected exactly 2 removed (rm-a, rm-b), got %d: %+v", len(rep.Removed), rep.Removed)
	}
	if rep.Removed[0].ID != "rm-a" || rep.Removed[0].Ground != GroundAbsentFromDiff {
		t.Fatalf("unexpected first removal: %+v", rep.Removed[0])
	}
	if rep.Removed[1].ID != "rm-b" || rep.Removed[1].Ground != GroundLiteralContradiction {
		t.Fatalf("unexpected second removal: %+v", rep.Removed[1])
	}
	if len(kept) != 8 || rep.KeptCount != 8 {
		t.Fatalf("expected 8 kept findings, got %d (report=%d)", len(kept), rep.KeptCount)
	}
	keptIDs := map[string]bool{}
	for _, f := range kept {
		keptIDs[f.ID] = true
	}
	for _, mustKeep := range []string{"p-mem", "p-conc", "p-link", "p-compat", "p-param", "p-model", "inv-1", "keep-weak"} {
		if !keptIDs[mustKeep] {
			t.Errorf("expected finding %q to be kept", mustKeep)
		}
	}
	for _, mustDrop := range []string{"rm-a", "rm-b"} {
		if keptIDs[mustDrop] {
			t.Errorf("expected finding %q to be removed", mustDrop)
		}
	}
}

func TestConservativeFilterDefaultOffAndOptInRun(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plannerJSON := `{
		"assessment": {"verdict": "changes-requested", "summary": "issues", "direction": ""},
		"directions": [{"name": "check", "focus": "x.go", "questions": ["any defects?"]}]
	}`
	reviewerJSON := `{
		"findings": [
			{"kind": "bug", "severity": "warning", "path": "x.go", "start_line": 1, "end_line": 1, "title": "Spurious claim", "scenario": "absent from diff", "evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "line 1"}]},
			{"kind": "investigate", "severity": "info", "path": "x.go", "start_line": 1, "end_line": 1, "title": "Check logging", "scenario": "confirm intent", "evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "line 1"}]}
		]
	}`
	reviewStepEvents := func(req llm.Request) ([]llm.Event, bool) {
		if req.ToolChoice == llm.ToolChoiceNone {
			return nil, true
		}
		last := req.Messages[len(req.Messages)-1]
		text := ""
		for _, p := range last.Parts {
			text += p.Text
		}
		switch {
		case strings.Contains(text, "plan the review"):
			return terminalEvents("", plannerJSON), false
		case strings.Contains(text, "review direction"):
			return terminalEvents("", reviewerJSON), false
		default:
			return terminalEvents("", "survey summary"), false
		}
	}

	t.Run("default OFF skips filter call", func(t *testing.T) {
		calls := 0
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			calls++
			ev, isFilter := reviewStepEvents(req)
			if isFilter {
				t.Fatal("unexpected conservative filter call when disabled")
			}
			return ev
		}}
		res, err := Run(t.Context(), Options{Input: input, Plan: "groups", Client: stream, Model: "fake"})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("default OFF must not invoke filter LLM beyond survey+planner+direction, got %d calls", calls)
		}
		if res.FilterReport != nil {
			t.Fatalf("expected nil FilterReport when disabled, got %+v", res.FilterReport)
		}
		if len(res.Findings) != 2 {
			t.Fatalf("expected 2 findings untouched, got %d", len(res.Findings))
		}
	})

	t.Run("opt-in ON filters Ground A, keeps investigate, preserves L0-L2 prefix", func(t *testing.T) {
		var mu sync.Mutex
		var reqs []llm.Request
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			mu.Lock()
			reqs = append(reqs, req)
			mu.Unlock()
			if ev, isFilter := reviewStepEvents(req); !isFilter {
				return ev
			}
			// Extract the finding ID from the filter task prompt.
			taskText := req.Messages[0].Parts[2].Text
			if strings.Contains(taskText, "Check logging") {
				t.Errorf("investigate finding leaked into conservative filter prompt:\n%s", taskText)
			}
			bugID := finding.Fingerprint(finding.KindBug, "x.go", "Spurious claim")
			return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","ground":"ground_a_absent_from_diff","reasoning":"Not present in diff."}],"comment_ids":["`+bugID+`"]}`)
		}}

		res, err := Run(t.Context(), Options{
			Input:       input,
			Plan:        "groups",
			Client:      stream,
			Model:       "fake",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if len(reqs) != 4 {
			t.Fatalf("expected 4 LLM calls (survey + planner + direction + filter), got %d", len(reqs))
		}
		reviewerReq, filterReq := reqs[2], reqs[3]
		// Verify L0 (tools + system), L1, and L2 are 100% byte-identical between reviewer and filter!
		if reviewerReq.System != filterReq.System {
			t.Fatal("L0 system prompt differed between reviewer and conservative filter")
		}
		if len(reviewerReq.Tools) != len(filterReq.Tools) || len(filterReq.Tools) == 0 {
			t.Fatalf("L0 tools differed between reviewer (%d) and conservative filter (%d)", len(reviewerReq.Tools), len(filterReq.Tools))
		}
		for i := range reviewerReq.Tools {
			if reviewerReq.Tools[i].Name != filterReq.Tools[i].Name || string(reviewerReq.Tools[i].Schema) != string(filterReq.Tools[i].Schema) {
				t.Fatalf("L0 tool[%d] differed between reviewer and conservative filter", i)
			}
		}
		if filterReq.ToolChoice != llm.ToolChoiceNone {
			t.Fatalf("expected conservative filter ToolChoice=none, got %q", filterReq.ToolChoice)
		}
		if reviewerReq.Messages[0].Parts[0].Text != filterReq.Messages[0].Parts[0].Text {
			t.Fatal("L1 repo prompt differed between reviewer and conservative filter")
		}
		if reviewerReq.Messages[0].Parts[1].Text != filterReq.Messages[0].Parts[1].Text {
			t.Fatal("L2 change prompt differed between reviewer and conservative filter")
		}
		if res.FilterReport == nil || len(res.FilterReport.Removed) != 1 || len(res.FilterReport.SkippedInvestigate) != 1 {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
		if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindInvestigate {
			t.Fatalf("expected only investigate finding kept, got %+v", res.Findings)
		}
	})

	t.Run("fail-open keeps all findings when filter errors", func(t *testing.T) {
		failStream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			ev, isFilter := reviewStepEvents(req)
			if isFilter {
				return nil, errors.New("filter backend error")
			}
			return ev, nil
		}}
		res, err := Run(t.Context(), Options{
			Input:       input,
			Plan:        "groups",
			Client:      failStream,
			Model:       "fake",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("filter failure must fail-open, got Run error: %v", err)
		}
		if len(res.Findings) != 2 {
			t.Fatalf("expected both findings preserved on filter error, got %d", len(res.Findings))
		}
		if res.FilterReport == nil || res.FilterReport.Error == "" {
			t.Fatalf("expected FilterReport.Error recorded, got %+v", res.FilterReport)
		}
	})
}

func TestDetectProtectedCategoryMultilingual(t *testing.T) {
	cases := []struct {
		name string
		f    finding.Finding
		want ProtectedCategory
	}{
		{name: "en resource leak", f: finding.Finding{Title: "File descriptor resource leak on error path"}, want: ProtectedMemorySafety},
		{name: "en atomicity", f: finding.Finding{Title: "Counter update breaks atomicity across workers"}, want: ProtectedConcurrency},
		{name: "zh memory", f: finding.Finding{Title: "释放后使用导致崩溃", Scenario: "空指针访问"}, want: ProtectedMemorySafety},
		{name: "zh concurrency", f: finding.Finding{Title: "共享 map 存在数据竞争", Scenario: "并发读写未加锁"}, want: ProtectedConcurrency},
		{name: "zh linkage", f: finding.Finding{Title: "导出函数签名不匹配", Scenario: "接口不匹配"}, want: ProtectedDeclarationsLinkage},
		{name: "zh compat", f: finding.Finding{Title: "破坏向后兼容性", Scenario: "协议兼容问题"}, want: ProtectedBehavioralCompat},
		{name: "zh unused param", f: finding.Finding{Title: "函数存在未使用参数 timeout"}, want: ProtectedUnusedParams},
		{name: "ja concurrency", f: finding.Finding{Title: "データ競合の可能性", Scenario: "デッドロックの危険"}, want: ProtectedConcurrency},
		{name: "ja compat", f: finding.Finding{Title: "後方互換性を壊す変更"}, want: ProtectedBehavioralCompat},
		{name: "ja unused param", f: finding.Finding{Title: "未使用パラメータが残っている"}, want: ProtectedUnusedParams},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectProtectedCategory(tc.f); got != tc.want {
				t.Fatalf("DetectProtectedCategory(%q) = %q, want %q", tc.f.Title, got, tc.want)
			}
		})
	}
}

func TestConservativeFilterEmbedsSubjectDiffWhenNotFullInL2(t *testing.T) {
	input := &source.ReviewInput{
		Mode: source.ModeRange,
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "pkg/a.go", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{HeadStart: 10, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 10, Text: "if x == nil { return }"}}}},
			},
			{
				Path: "pkg/unrelated.go", Status: diff.StatusModified, Added: 1,
				Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "unrelatedLine()"}}}},
			},
		}},
	}
	candidates := []finding.Finding{{
		ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityWarning,
		Path: "pkg/a.go", StartLine: 10, EndLine: 10, Title: "Missing nil check",
	}}

	withExcerpt := BuildConservativeFilterTaskWithDiff(candidates, nil, input, false, "en")
	if !strings.Contains(withExcerpt, "## Subject diff for candidate findings") || !strings.Contains(withExcerpt, "if x == nil { return }") {
		t.Fatalf("expected candidate diff hunks when fullInL2=false:\n%s", withExcerpt)
	}
	if strings.Contains(withExcerpt, "unrelatedLine()") {
		t.Fatalf("unrelated file diff should not bloat filter prompt:\n%s", withExcerpt)
	}

	withoutExcerpt := BuildConservativeFilterTaskWithDiff(candidates, nil, input, true, "en")
	if strings.Contains(withoutExcerpt, "## Subject diff for candidate findings") {
		t.Fatalf("fullInL2=true should not duplicate diff in filter task:\n%s", withoutExcerpt)
	}

	// Verify budget enforcement trims oversized first file and still fits smaller subsequent files,
	// and deterministically blocks Ground A removal on truncated/omitted files!
	huge := &diff.File{
		Path: "pkg/huge.go", Status: diff.StatusModified, Added: 2,
		Hunks: []*diff.Hunk{
			{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: strings.Repeat("A", 800)}}},
			{HeadStart: 50, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 50, Text: "targetLine()"}}},
		},
	}
	small := &diff.File{
		Path: "pkg/small.go", Status: diff.StatusModified, Added: 1,
		Hunks: []*diff.Hunk{{HeadStart: 2, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 2, Text: "smallLine()"}}}},
	}
	budgetInput := &source.ReviewInput{Mode: source.ModeRange, Diff: &diff.Set{Files: []*diff.File{huge, small}}}
	budgetFindings := []finding.Finding{
		{ID: "f-huge", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "pkg/huge.go", StartLine: 50, EndLine: 50, Title: "Bug in huge"},
		{ID: "f-small", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "pkg/small.go", StartLine: 2, EndLine: 2, Title: "Bug in small"},
	}
	excerpt, cov := renderCandidateSubjectDiff(budgetFindings, budgetInput, nil, 450)
	if !strings.Contains(excerpt, "targetLine()") || !strings.Contains(excerpt, "smallLine()") {
		t.Fatalf("expected trimmed huge hunk AND subsequent small file to both fit budget:\n%s", excerpt)
	}
	if !cov.truncated["pkg/huge.go"] || !cov.fullCovered["pkg/small.go"] {
		t.Fatalf("unexpected coverage tracking: %+v", cov)
	}
	kept, rep := applyConservativeFilterDecisionWithContext(budgetFindings, ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			{ID: "f-huge", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "claimed absent on truncated file"},
			{ID: "f-small", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "absent from complete small diff"},
		},
		CommentIDs: []string{"f-huge", "f-small"},
	}, budgetInput, false, cov)
	if len(kept) != 1 || kept[0].ID != "f-huge" || len(rep.Removed) != 1 || rep.Removed[0].ID != "f-small" {
		t.Fatalf("expected truncated file Ground A drop blocked while full-covered file allowed: kept=%+v removed=%+v", kept, rep.Removed)
	}
}

func TestConservativeFilterPropagatesCancellation(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	reviewerJSON := `{
		"findings": [{"kind": "bug", "severity": "warning", "path": "x.go", "start_line": 1, "end_line": 1, "title": "Bug", "scenario": "s", "evidence": [{"path": "x.go", "start_line": 1, "end_line": 1, "note": "n"}]}]
	}`
	var filterCalled atomic.Bool
	stream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case req.ToolChoice == llm.ToolChoiceNone:
			filterCalled.Store(true)
			cancel()
			return nil, context.Canceled
		case strings.Contains(task, "# Your task: survey the change"):
			return terminalEvents("", "1. Purpose\nPrint.\n2. Facts\nx.go prints 1.\n3. Open questions\nNone."), nil
		case strings.Contains(task, "# Next task: plan the review"):
			return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"print","focus":"check x.go","questions":["any bug?"]}]}`), nil
		default:
			return terminalEvents("", reviewerJSON), nil
		}
	}}
	_, err := Run(ctx, Options{
		Input:       input,
		Plan:        "groups",
		Client:      stream,
		Model:       "fake",
		Experiments: Experiments{ConservativeFilter: true},
	})
	if !filterCalled.Load() {
		t.Fatal("expected conservative filter stage to be invoked before cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected parent context.Canceled to propagate instead of fail-open success, got %v", err)
	}
}

func TestApplyConservativeFilterDecisionDowngradeToInvestigate(t *testing.T) {
	input := &source.ReviewInput{
		Mode: source.ModeRange,
		Diff: &diff.Set{Files: []*diff.File{
			{
				Path: "pkg/changed.go", Status: diff.StatusModified, Added: 2, Deleted: 1,
				Hunks: []*diff.Hunk{
					{
						HeadStart: 10, HeadCount: 4,
						Lines: []diff.Line{
							{Kind: diff.LineContext, HeadLine: 10, Text: "func run() {"},
							{Kind: diff.LineAdded, HeadLine: 11, Text: "    useWerkzeug()"},
							{Kind: diff.LineAdded, HeadLine: 12, Text: "    loadAsset()"},
							{Kind: diff.LineContext, HeadLine: 13, Text: "}"},
						},
					},
					{
						BaseStart: 20, BaseCount: 3, HeadStart: 20, HeadCount: 2,
						Lines: []diff.Line{
							{Kind: diff.LineContext, BaseLine: 20, HeadLine: 20, Text: "func deref(p *int) int {"},
							{Kind: diff.LineRemoved, BaseLine: 21, Text: "    if p == nil { return 0 }"},
							{Kind: diff.LineContext, BaseLine: 22, HeadLine: 21, Text: "    return *p"},
						},
					},
				},
			},
		}},
	}
	findings := []finding.Finding{
		{ID: "dep-fp", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "pkg/changed.go", StartLine: 11, EndLine: 11, Title: "Werkzeug 0.7 rejects header option", Scenario: "assumes dependency internals"},
		{ID: "asset-fp", Kind: finding.KindSecurity, Severity: finding.SeverityWarning, Path: "pkg/changed.go", StartLine: 12, EndLine: 12, Title: "syntaxes.bin missing rule", Scenario: "assumes binary asset contents"},
		{ID: "pre-untouched", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "pkg/untouched.go", StartLine: 50, EndLine: 52, Title: "Pre-existing nil pointer dereference in legacy helper", Scenario: "untouched file"},
		{ID: "pre-same-file-outside-hunk", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "pkg/changed.go", StartLine: 100, EndLine: 105, Title: "Pre-existing bug in untouched function", Scenario: "outside all diff hunks"},
		{ID: "pre-actually-added", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "pkg/changed.go", StartLine: 11, EndLine: 11, Title: "Added line bug mislabeled pre-existing", Scenario: "directly added in diff"},
		{ID: "del-context-regression", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "pkg/changed.go", StartLine: 21, EndLine: 21, Title: "Removed nil guard exposes dereference", Scenario: "context line inside deletion hunk"},
		{ID: "caller-evidence-in-hunk", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "pkg/caller.go", StartLine: 5, EndLine: 5, Title: "Caller passes nil to deref", Scenario: "deletion hunk removed nil guard", Evidence: []finding.Ref{{Path: "pkg/changed.go", StartLine: 21, EndLine: 21, Note: "guard removed above return *p"}}},
		{ID: "bad-ground", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "pkg/changed.go", StartLine: 12, EndLine: 12, Title: "Keep ground cannot downgrade", Scenario: "borderline"},
		{ID: "protected-remove-and-downgrade", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "pkg/changed.go", StartLine: 11, EndLine: 11, Title: "Data race on shared map", Scenario: "concurrent write"},
	}
	decision := ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			{ID: "dep-fp", ProtectedCategory: ProtectedNone, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "Claim speculates about Werkzeug internals without reading source."},
			{ID: "asset-fp", ProtectedCategory: ProtectedNone, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "Binary asset syntaxes.bin was never inspected."},
			{ID: "pre-untouched", ProtectedCategory: ProtectedMemorySafety, Ground: GroundPreExistingUntouched, Reasoning: "pkg/untouched.go was not modified or exposed by this diff."},
			{ID: "pre-same-file-outside-hunk", ProtectedCategory: ProtectedNone, Ground: GroundPreExistingUntouched, Reasoning: "Function at lines 100-105 is untouched and outside all diff hunks."},
			{ID: "pre-actually-added", ProtectedCategory: ProtectedNone, Ground: GroundPreExistingUntouched, Reasoning: "Model wrongly called added line pre-existing."},
			{ID: "del-context-regression", ProtectedCategory: ProtectedMemorySafety, Ground: GroundPreExistingUntouched, Reasoning: "Model wrongly called context line in deletion hunk pre-existing."},
			{ID: "caller-evidence-in-hunk", ProtectedCategory: ProtectedMemorySafety, Ground: GroundPreExistingUntouched, Reasoning: "Model missed evidence overlapping deletion hunk."},
			{ID: "bad-ground", ProtectedCategory: ProtectedNone, Ground: GroundKeep, Reasoning: "Not a downgrade ground."},
			{ID: "protected-remove-and-downgrade", ProtectedCategory: ProtectedConcurrency, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "Contradictory remove + downgrade on protected category."},
		},
		CommentIDs:             []string{"protected-remove-and-downgrade"},
		DowngradeToInvestigate: []string{"dep-fp", "asset-fp", "pre-untouched", "pre-same-file-outside-hunk", "pre-actually-added", "del-context-regression", "caller-evidence-in-hunk", "bad-ground", "protected-remove-and-downgrade"},
	}

	kept, rep := applyConservativeFilterDecisionWithContext(findings, decision, input, true, nil)
	if len(kept) != len(findings) {
		t.Fatalf("downgrade must never delete findings: got %d kept, want %d", len(kept), len(findings))
	}
	if len(rep.Removed) != 0 {
		t.Fatalf("expected 0 removed, got %+v", rep.Removed)
	}
	if len(rep.Vetoed) != 1 || rep.Vetoed[0].ID != "protected-remove-and-downgrade" {
		t.Fatalf("expected protected removal vetoed, got %+v", rep.Vetoed)
	}
	if len(rep.Downgraded) != 4 {
		t.Fatalf("expected 4 downgraded findings, got %d: %+v", len(rep.Downgraded), rep.Downgraded)
	}
	byID := map[string]finding.Finding{}
	for _, f := range kept {
		byID[f.ID] = f
	}
	for _, id := range []string{"dep-fp", "asset-fp", "pre-untouched", "pre-same-file-outside-hunk"} {
		if byID[id].Kind != finding.KindInvestigate {
			t.Errorf("expected %q downgraded to investigate, got %q", id, byID[id].Kind)
		}
	}
	for _, id := range []string{"pre-actually-added", "del-context-regression", "caller-evidence-in-hunk", "bad-ground", "protected-remove-and-downgrade"} {
		if byID[id].Kind == finding.KindInvestigate {
			t.Errorf("expected %q NOT downgraded, got investigate", id)
		}
	}
}

func TestEffectiveFilterEffortCapsHighToLow(t *testing.T) {
	cases := []struct {
		slotEffort string
		want       string
	}{
		{"", ""},
		{"high", "low"},
		{"xhigh", "low"},
		{"medium", "low"},
		{"low", "low"},
		{"minimal", "minimal"},
		{"none", "none"},
	}
	for _, tc := range cases {
		if got := effectiveFilterEffort(tc.slotEffort); got != tc.want {
			t.Errorf("effectiveFilterEffort(%q) = %q, want %q", tc.slotEffort, got, tc.want)
		}
	}
}

func TestConservativeFilterZeroLLMNoopWhenEligibleCountZeroAndLowEffortWhenActive(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	plannerJSON := `{"assessment":{"verdict":"approved","summary":"ok","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`

	t.Run("zero-LLM no-op when only investigate findings exist", func(t *testing.T) {
		reviewerJSON := `{"findings":[{"kind":"investigate","severity":"info","path":"x.go","start_line":1,"end_line":1,"title":"Confirm intent","scenario":"unknown","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
		calls := 0
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			calls++
			if req.ToolChoice == llm.ToolChoiceNone {
				t.Fatal("filter must be zero-LLM no-op when eligibleCount == 0")
			}
			task := req.Messages[len(req.Messages)-1].Parts[len(req.Messages[len(req.Messages)-1].Parts)-1].Text
			switch {
			case strings.Contains(task, "plan the review"):
				return terminalEvents("", plannerJSON)
			case strings.Contains(task, "review direction"):
				return terminalEvents("", reviewerJSON)
			default:
				return terminalEvents("", "survey summary")
			}
		}}
		res, err := Run(t.Context(), Options{
			Input:       input,
			Plan:        "survey",
			Client:      stream,
			Model:       "fake",
			Effort:      "high",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if calls != 3 {
			t.Fatalf("expected 3 LLM calls (no filter LLM call), got %d", calls)
		}
		if res.FilterReport == nil || !res.FilterReport.Enabled || res.FilterReport.EvaluatedCount != 0 || len(res.FilterReport.SkippedInvestigate) != 1 {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
	})

	t.Run("runs at low effort when review runs at high effort and downgrades", func(t *testing.T) {
		reviewerJSON := `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Unverified dependency claim","scenario":"speculates about third-party library","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
		bugID := finding.Fingerprint(finding.KindBug, "x.go", "Unverified dependency claim")
		var filterEffort string
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			if req.ToolChoice == llm.ToolChoiceNone {
				filterEffort = req.Effort
				return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","ground":"downgrade_unverified_dependency_or_asset","reasoning":"Dependency internals were not read."}],"comment_ids":[],"downgrade_to_investigate":["`+bugID+`"]}`)
			}
			task := req.Messages[len(req.Messages)-1].Parts[len(req.Messages[len(req.Messages)-1].Parts)-1].Text
			switch {
			case strings.Contains(task, "plan the review"):
				return terminalEvents("", plannerJSON)
			case strings.Contains(task, "review direction"):
				return terminalEvents("", reviewerJSON)
			default:
				return terminalEvents("", "survey summary")
			}
		}}
		res, err := Run(t.Context(), Options{
			Input:       input,
			Plan:        "survey",
			Client:      stream,
			Model:       "fake",
			Effort:      "high",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if filterEffort != "low" {
			t.Fatalf("expected filter effort capped to low, got %q", filterEffort)
		}
		if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindInvestigate {
			t.Fatalf("expected finding downgraded to investigate, got %+v", res.Findings)
		}
		if res.FilterReport == nil || len(res.FilterReport.Downgraded) != 1 || res.FilterReport.Downgraded[0].Ground != GroundUnverifiedDependencyOrAsset {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
	})
}
