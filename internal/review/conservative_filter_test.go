package review

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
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
	rgIdx := strings.Index(props, `"repo_grounded_contradiction":`)
	gIdx := strings.Index(props, `"ground":`)
	if rgIdx < 0 || gIdx < 0 || rgIdx >= gIdx {
		t.Fatalf("repo_grounded_contradiction must appear before ground in properties (rgIdx=%d, gIdx=%d)", rgIdx, gIdx)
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

	// Verify schema accepts valid payloads (with or without downgrade_to_investigate) and rejects missing required fields.
	valid := `{"analysis":[{"id":"f1","protected_category":"none","repo_grounded_contradiction":false,"ground":"ground_a_absent_from_diff","reasoning":"absent"}],"comment_ids":["f1"]}`
	if err := structured.Validate(json.RawMessage(valid), conservativeFilterSchema()); err != nil {
		t.Fatalf("valid payload rejected: %v", err)
	}
	validGroundC := `{"analysis":[{"id":"f1","protected_category":"none","repo_grounded_contradiction":false,"ground":"ground_c_unverified_external_speculation","reasoning":"pure external dependency guess"}],"comment_ids":["f1"]}`
	if err := structured.Validate(json.RawMessage(validGroundC), conservativeFilterSchema()); err != nil {
		t.Fatalf("valid ground_c payload rejected: %v", err)
	}
	validDowngrade := `{"analysis":[{"id":"f1","protected_category":"none","repo_grounded_contradiction":false,"ground":"downgrade_unverified_dependency_or_asset","reasoning":"did not inspect asset"},{"id":"f2","protected_category":"memory_safety","repo_grounded_contradiction":false,"ground":"downgrade_pre_existing_untouched","reasoning":"pre-existing in untouched function"}],"comment_ids":[],"downgrade_to_investigate":["f1","f2"]}`
	if err := structured.Validate(json.RawMessage(validDowngrade), conservativeFilterSchema()); err != nil {
		t.Fatalf("valid downgrade payload rejected: %v", err)
	}
	missingRepoGrounded := `{"analysis":[{"id":"f1","protected_category":"none","ground":"ground_c_unverified_external_speculation","reasoning":"omitted repo_grounded_contradiction"}],"comment_ids":["f1"]}`
	if err := structured.Validate(json.RawMessage(missingRepoGrounded), conservativeFilterSchema()); err == nil {
		t.Fatal("payload omitting repo_grounded_contradiction should be rejected")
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
		{ID: "p-spec-veto", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "c2.go", StartLine: 6, EndLine: 6, Title: "Data race on external callback", Scenario: "speculates about third-party dependency concurrency"},
		{ID: "inv-keep", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Path: "d.go", StartLine: 7, EndLine: 7, Title: "Confirm intentional behavior change", Scenario: "repo-grounded investigate item"},
		{ID: "inv-spec-rm", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "d2.js", StartLine: 11, EndLine: 20, Title: "External dependency getAll return shape unverified", Scenario: "speculates third-party package 0.2.3 might return wrapped entries"},
		{ID: "inv-lit-rm", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo, Path: "d3.js", StartLine: 143, EndLine: 143, Title: "Object branch unreachable in production", Scenario: "claims object branch is never called"},
		{ID: "rm-a", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "e.go", StartLine: 8, EndLine: 8, Title: "Wrong constant value", Scenario: "cites code absent from diff"},
		{ID: "rm-b", Kind: finding.KindSecurity, Severity: finding.SeverityError, Path: "f.go", StartLine: 9, EndLine: 9, Title: "Missing auth check", Scenario: "claims auth not checked"},
		{ID: "rm-c-bug", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "assets.rs", StartLine: 12, EndLine: 12, Title: "syntaxes.bin may omit diff first_line_match", Scenario: "binary asset cannot be inspected", Evidence: []finding.Ref{{Path: "assets/syntaxes.bin", StartLine: 1, EndLine: 1, Note: "binary asset"}}},
		{ID: "keep-weak", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "g.go", StartLine: 10, EndLine: 10, Title: "Edge case rounding", Scenario: "borderline bug"},
	}

	decision := ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			// Model tries to remove ALL protected items (including via Ground C) — veto must block every one!
			{ID: "p-mem", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims safe"},
			{ID: "p-conc", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "claims absent"},
			{ID: "p-link", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "claims absent"},
			{ID: "p-compat", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims compat ok"},
			{ID: "p-param", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "claims used"},
			{ID: "p-model", ProtectedCategory: ProtectedConcurrency, Ground: GroundLiteralContradiction, Reasoning: "model flagged concurrency yet put in comment_ids"},
			{ID: "p-spec-veto", ProtectedCategory: ProtectedNone, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "speculates about third-party dependency"},
			// Legitimate repo-grounded investigate item stays kept.
			{ID: "inv-keep", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: true, Ground: GroundKeep, Reasoning: "Repo-grounded open question survives."},
			// Pure external-dep speculation investigate item is REMOVED via Ground C.
			{ID: "inv-spec-rm", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Only basis is guessing unseen third-party dependency return type with zero repo contradiction."},
			// Literally contradicted investigate item is REMOVED via Ground B.
			{ID: "inv-lit-rm", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "Line 163 literally calls parseListAgentsResult(parsed) recursively."},
			// Valid Ground A, B, and C removals on bug/security.
			{ID: "rm-a", ProtectedCategory: ProtectedNone, Ground: GroundAbsentFromDiff, Reasoning: "Cited symbol does not appear anywhere in the subject diff."},
			{ID: "rm-b", ProtectedCategory: ProtectedNone, Ground: GroundLiteralContradiction, Reasoning: "Line 8 of the diff literally calls requireAuth(ctx) right before line 9."},
			{ID: "rm-c-bug", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Pure speculation about unreadable binary asset syntaxes.bin with zero repo contradiction."},
			// Model put keep-weak in comment_ids but ground is "keep" — fail-safe keeps it.
			{ID: "keep-weak", ProtectedCategory: ProtectedNone, Ground: GroundKeep, Reasoning: "probably low impact"},
		},
		CommentIDs: []string{"p-mem", "p-conc", "p-link", "p-compat", "p-param", "p-model", "p-spec-veto", "inv-spec-rm", "inv-lit-rm", "rm-a", "rm-b", "rm-c-bug", "keep-weak"},
	}

	kept, rep := ApplyConservativeFilterDecision(findings, decision)
	if !rep.Enabled {
		t.Fatal("expected report.Enabled=true")
	}
	if rep.EvaluatedCount != len(findings) {
		t.Fatalf("expected all %d findings (including investigate) evaluated, got %d", len(findings), rep.EvaluatedCount)
	}
	if len(rep.SkippedInvestigate) != 0 {
		t.Fatalf("expected no skipped investigate findings, got %+v", rep.SkippedInvestigate)
	}
	if len(rep.Vetoed) != 7 {
		t.Fatalf("expected all 7 protected items vetoed, got %d: %+v", len(rep.Vetoed), rep.Vetoed)
	}
	if len(rep.Removed) != 5 {
		t.Fatalf("expected exactly 5 removed (inv-spec-rm, inv-lit-rm, rm-a, rm-b, rm-c-bug), got %d: %+v", len(rep.Removed), rep.Removed)
	}
	wantRemoved := map[string]RemovalGround{
		"inv-spec-rm": GroundSpeculativeExternalDepOrAsset,
		"inv-lit-rm":  GroundLiteralContradiction,
		"rm-a":        GroundAbsentFromDiff,
		"rm-b":        GroundLiteralContradiction,
		"rm-c-bug":    GroundSpeculativeExternalDepOrAsset,
	}
	for _, r := range rep.Removed {
		if want, ok := wantRemoved[r.ID]; !ok || r.Ground != want {
			t.Fatalf("unexpected removal record: %+v", r)
		}
	}
	if len(kept) != 9 || rep.KeptCount != 9 {
		t.Fatalf("expected 9 kept findings, got %d (report=%d)", len(kept), rep.KeptCount)
	}
	keptIDs := map[string]bool{}
	for _, f := range kept {
		keptIDs[f.ID] = true
	}
	for _, mustKeep := range []string{"p-mem", "p-conc", "p-link", "p-compat", "p-param", "p-model", "p-spec-veto", "inv-keep", "keep-weak"} {
		if !keptIDs[mustKeep] {
			t.Errorf("expected finding %q to be kept", mustKeep)
		}
	}
	for mustDrop := range wantRemoved {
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

	t.Run("opt-in ON evaluates both bug and investigate, keeps repo-grounded investigate, preserves L0-L2 prefix", func(t *testing.T) {
		var mu sync.Mutex
		var reqs []llm.Request
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			mu.Lock()
			reqs = append(reqs, req)
			mu.Unlock()
			if ev, isFilter := reviewStepEvents(req); !isFilter {
				return ev
			}
			// Both bug and investigate findings must appear in the filter task prompt.
			lastMsg := req.Messages[len(req.Messages)-1]
			taskText := lastMsg.Parts[len(lastMsg.Parts)-1].Text
			if !strings.Contains(taskText, "Check logging") {
				t.Errorf("investigate finding missing from conservative filter prompt:\n%s", taskText)
			}
			bugID := finding.Fingerprint(finding.KindBug, "x.go", "Spurious claim")
			invID := finding.Fingerprint(finding.KindInvestigate, "x.go", "Check logging")
			return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","repo_grounded_contradiction":false,"ground":"ground_a_absent_from_diff","reasoning":"Not present in diff."},{"id":"`+invID+`","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"Legitimate repo-grounded investigate question."}],"comment_ids":["`+bugID+`"]}`)
		}}

		res, err := Run(t.Context(), Options{
			Input:         input,
			Plan:          "groups",
			Client:        stream,
			Model:         "test-model",
			EndpointModel: "provider/test-model",
			Experiments:   Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if len(reqs) != 4 {
			t.Fatalf("expected 4 LLM calls (survey + planner + direction + filter), got %d", len(reqs))
		}
		reviewerReq, filterReq := reqs[2], reqs[3]
		for i, req := range reqs {
			if req.SessionID == "" || req.SessionID != filterReq.SessionID {
				t.Fatalf("stage %d changed session cache key: %q", i, req.SessionID)
			}
		}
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
		if len(filterReq.Messages) != len(reviewerReq.Messages) || filterReq.Messages[1].Parts[0].Text != reviewerReq.Messages[1].Parts[0].Text {
			t.Fatalf("conservative filter did not inherit warm survey history: filter=%d reviewer=%d", len(filterReq.Messages), len(reviewerReq.Messages))
		}
		if res.FilterReport == nil || res.FilterReport.EvaluatedCount != 2 || len(res.FilterReport.Removed) != 1 || len(res.FilterReport.SkippedInvestigate) != 0 {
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
	}, budgetInput, nil, false, cov)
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

	kept, rep := applyConservativeFilterDecisionWithContext(findings, decision, input, nil, true, nil)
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

	t.Run("zero-LLM no-op when zero findings exist", func(t *testing.T) {
		reviewerJSON := `{"findings":[]}`
		calls := 0
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			calls++
			if req.ToolChoice == llm.ToolChoiceNone {
				t.Fatal("filter must be zero-LLM no-op when zero findings exist")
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
		if res.FilterReport == nil || !res.FilterReport.Enabled || res.FilterReport.EvaluatedCount != 0 || res.FilterReport.KeptCount != 0 {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
	})

	t.Run("evaluates investigate-only reviews and removes pure external-dep speculation while keeping repo-grounded investigate", func(t *testing.T) {
		twoLineInput := testInput()
		twoLineInput.RepoDir = t.TempDir()
		twoLineInput.MainDir = twoLineInput.RepoDir
		if err := os.WriteFile(filepath.Join(twoLineInput.RepoDir, "x.go"), []byte("fmt.Println(1)\nfmt.Println(2)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		twoLineInput.Diff = &diff.Set{Files: []*diff.File{{
			Path: "x.go", Status: diff.StatusModified, Added: 2,
			Hunks: []*diff.Hunk{{
				HeadStart: 1, HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 1, Text: "fmt.Println(1)"},
					{Kind: diff.LineAdded, HeadLine: 2, Text: "fmt.Println(2)"},
				},
			}},
		}}}
		reviewerJSON := `{"findings":[
			{"kind":"investigate","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Unseen third-party SDK return shape","scenario":"speculates about external package internals","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]},
			{"kind":"investigate","severity":"info","path":"x.go","start_line":2,"end_line":2,"title":"Confirm intentional repo behavior","scenario":"concrete repo question","evidence":[{"path":"x.go","start_line":2,"end_line":2,"note":"line 2"}]}
		]}`
		specID := finding.Fingerprint(finding.KindInvestigate, "x.go", "Unseen third-party SDK return shape")
		keepID := finding.Fingerprint(finding.KindInvestigate, "x.go", "Confirm intentional repo behavior")
		filterCalled := false
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			if req.ToolChoice == llm.ToolChoiceNone {
				filterCalled = true
				return terminalEvents("", `{"analysis":[{"id":"`+specID+`","protected_category":"none","repo_grounded_contradiction":false,"ground":"ground_c_unverified_external_speculation","reasoning":"Pure speculation about external dependency internals with zero repo contradiction."},{"id":"`+keepID+`","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"Repo-grounded open question."}],"comment_ids":["`+specID+`"]}`)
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
		live := NewLiveTracker()
		res, err := Run(t.Context(), Options{
			Input:       twoLineInput,
			Live:        live,
			AttemptID:   "filter-test",
			Plan:        "survey",
			Client:      stream,
			Model:       "fake",
			Effort:      "high",
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if !filterCalled {
			t.Fatal("expected conservative filter to evaluate investigate-only findings")
		}
		for _, name := range []string{"survey", "planner", "reviewer-d1", "conservative-filter"} {
			worker, replay, _, unsubscribe, found := live.Subscribe("filter-test:" + name)
			if !found || worker.State != WorkerDone || len(replay) < 4 {
				t.Fatalf("missing %s output: %+v, %d events", name, worker, len(replay))
			}
			unsubscribe()
		}
		if len(res.Findings) != 1 || res.Findings[0].ID != keepID {
			t.Fatalf("expected only repo-grounded investigate kept, got %+v", res.Findings)
		}
		if res.FilterReport == nil || res.FilterReport.EvaluatedCount != 2 || len(res.FilterReport.Removed) != 1 || res.FilterReport.Removed[0].Ground != GroundSpeculativeExternalDepOrAsset {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
	})

	t.Run("aligns effort with inherited review history and downgrades", func(t *testing.T) {
		reviewerJSON := `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Unverified dependency claim","scenario":"speculates about third-party library","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
		bugID := finding.Fingerprint(finding.KindBug, "x.go", "Unverified dependency claim")
		var filterEffort string
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			if req.ToolChoice == llm.ToolChoiceNone {
				filterEffort = req.Effort
				return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","repo_grounded_contradiction":false,"ground":"downgrade_unverified_dependency_or_asset","reasoning":"Dependency internals were not read."}],"comment_ids":[],"downgrade_to_investigate":["`+bugID+`"]}`)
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
		if filterEffort != "high" {
			t.Fatalf("expected filter effort aligned with inherited history (high), got %q", filterEffort)
		}
		if len(res.Findings) != 1 || res.Findings[0].Kind != finding.KindInvestigate {
			t.Fatalf("expected finding downgraded to investigate, got %+v", res.Findings)
		}
		if res.FilterReport == nil || len(res.FilterReport.Downgraded) != 1 || res.FilterReport.Downgraded[0].Ground != GroundUnverifiedDependencyOrAsset {
			t.Fatalf("unexpected FilterReport: %+v", res.FilterReport)
		}
	})
}

func TestConservativeFilterHardGuardProtectsRepoGroundedBugs(t *testing.T) {
	findings := []finding.Finding{
		// Repo-internal regex bug with incidental external host mention.
		{
			ID: "pr03-d4", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "packages/editor-shell/src/client/settings-mcp-store.ts", StartLine: 256, EndLine: 258,
			Title:    "URL validation regex is unanchored and accepts spaces or hostless URLs",
			Scenario: "isValidHttpUrl uses /^https?:\\/\\/\\S+/i without end anchor, contradicting sibling isValidEndpointBaseURL; whether host mcp-manager rejects it is unknown.",
			Evidence: []finding.Ref{
				{Path: "packages/editor-shell/src/client/settings-mcp-store.ts", StartLine: 256, EndLine: 258, Note: "regex lacks $ anchor"},
				{Path: "packages/editor-shell/src/client/settings-models-store.ts", StartLine: 578, EndLine: 585, Note: "sibling uses new URL() + hostname"},
			},
		},
		// Repo-internal RequestURI vs CleanPath mismatch (like PR-10-N4) with external package mention.
		{
			ID: "pr10-n4", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96,
			Title:    "url_pattern matches raw uncleaned RequestURI unlike MatchPath and file_server",
			Scenario: "Passes r.URL.RequestURI() instead of CleanPath(r.URL.Path); exact external dependency normalization is unverified.",
			Evidence: []finding.Ref{
				{Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96, Note: "passes RequestURI"},
				{Path: "modules/caddyhttp/matchers.go", StartLine: 714, EndLine: 722, Note: "MatchPathRE uses cleanPath"},
			},
		},
		// Pure repo-internal WAL checkpoint bug (like PR-08-D1) with zero external dep mention.
		{
			ID: "pr08-d1", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "tsdb/head.go", StartLine: 2852, EndLine: 2859,
			Title:    "Evicting series with newer exemplar causes unknown series references on WAL replay",
			Scenario: "walExpiries records only maxt and ignores lastExemplarTs, dropping series declarations before exemplar WAL segments expire.",
			Evidence: []finding.Ref{
				{Path: "tsdb/head.go", StartLine: 2852, EndLine: 2859, Note: "sets walExpiries to max(maxt, old)"},
				{Path: "tsdb/head_wal.go", StartLine: 374, EndLine: 385, Note: "replays exemplar records with e.T >= minValidTime"},
			},
		},
		// Pure repo-internal CLI flag scan bug (like PR-17) with zero external dep mention.
		{
			ID: "pr17-cli", Kind: finding.KindBug, Severity: finding.SeverityWarning,
			Path: "src/bin/bat/app.rs", StartLine: 62, EndLine: 67,
			Title:    "Raw argv scan skips config for positional filenames after --",
			Scenario: "wild::args_os().any(...) matches --help even after the -- terminator.",
			Evidence: []finding.Ref{
				{Path: "src/bin/bat/app.rs", StartLine: 62, EndLine: 67, Note: "scans raw args without stopping at --"},
			},
		},
		// Pure external dependency speculation with zero repo contradiction.
		{
			ID: "pr01-spec", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning,
			Path: "app/src/host/tools-compat.js", StartLine: 11, EndLine: 21,
			Title:    "If external SDK 0.2.3 getAll returns wrapped objects, tool masking silently fails",
			Scenario: "Local repo pins 0.2.2-rc.5 and 0.2.3 dependency source is not installed to verify return shape.",
			Evidence: []finding.Ref{
				{Path: "app/src/host/tools-compat.js", StartLine: 11, EndLine: 21, Note: "reads tool.name directly"},
			},
		},
		// Pure unreadable binary asset speculation (like PR-18 syntaxes.bin).
		{
			ID: "pr18-bin", Kind: finding.KindInvestigate, Severity: finding.SeverityInfo,
			Path: "tests/integration_tests.rs", StartLine: 100, EndLine: 105,
			Title:    "Test relies on Diff syntax first_line_match in assets/syntaxes.bin",
			Scenario: "Binary asset cannot be inspected in repo snapshot.",
			Evidence: []finding.Ref{
				{Path: "assets/syntaxes.bin", StartLine: 1, EndLine: 1, Note: "binary asset"},
			},
		},
	}

	evReport := &EvidenceVerificationReport{
		Findings: []FindingEvidenceCheck{
			{FindingID: "pr18-bin", Refs: []EvidenceRefCheck{{Reason: EvidenceBinaryFile}}},
		},
	}

	decision := ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			// Model sets repo_grounded_contradiction=true yet still tries to downgrade pr03-d4!
			{ID: "pr03-d4", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: true, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External host schema not read despite repo regex mismatch."},
			// Model sets repo_grounded_contradiction=true yet tries to remove pr10-n4 via Ground C!
			{ID: "pr10-n4", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: true, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored despite RequestURI vs CleanPath mismatch."},
			// Model forgets repo_grounded_contradiction on pr08-d1 (zero external dep signal) and tries to downgrade!
			{ID: "pr08-d1", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "Checkpoint replay timing uncertain."},
			// Model forgets repo_grounded_contradiction on pr17-cli (zero external dep signal) and tries Ground C removal!
			{ID: "pr17-cli", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "CLI parser behavior not checked."},
			// Genuine pure external-dep speculation -> MUST BE REMOVED.
			{ID: "pr01-spec", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Only basis is guessing unseen third-party dependency 0.2.3 return type with zero repo contradiction."},
			// Genuine pure binary-asset speculation -> MUST BE REMOVED.
			{ID: "pr18-bin", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Pure speculation about uninspected binary asset with zero repo contradiction."},
		},
		CommentIDs:             []string{"pr10-n4", "pr17-cli", "pr01-spec", "pr18-bin"},
		DowngradeToInvestigate: []string{"pr03-d4", "pr08-d1"},
	}

	kept, rep := applyConservativeFilterDecisionWithContext(findings, decision, nil, evReport, true, nil)
	if len(rep.Downgraded) != 0 {
		t.Fatalf("hard guard must block downgrade on repo-grounded bugs, got downgraded=%+v", rep.Downgraded)
	}
	if len(rep.Removed) != 2 {
		t.Fatalf("expected only pure external/binary FPs removed (pr01-spec, pr18-bin), got %+v", rep.Removed)
	}
	if len(kept) != 4 {
		t.Fatalf("expected all 4 repo-grounded bugs kept, got %d: %+v", len(kept), kept)
	}
	byID := map[string]finding.Finding{}
	for _, f := range kept {
		byID[f.ID] = f
	}
	if byID["pr03-d4"].Kind != finding.KindBug {
		t.Errorf("pr03-d4 must remain bug, got %q", byID["pr03-d4"].Kind)
	}
	if byID["pr10-n4"].Kind != finding.KindSecurity {
		t.Errorf("pr10-n4 must remain security, got %q", byID["pr10-n4"].Kind)
	}
	if byID["pr08-d1"].Kind != finding.KindBug {
		t.Errorf("pr08-d1 must remain bug, got %q", byID["pr08-d1"].Kind)
	}
	if byID["pr17-cli"].Kind != finding.KindBug {
		t.Errorf("pr17-cli must remain bug, got %q", byID["pr17-cli"].Kind)
	}
	if _, exists := byID["pr01-spec"]; exists {
		t.Error("pr01-spec should have been removed via Ground C")
	}
	if _, exists := byID["pr18-bin"]; exists {
		t.Error("pr18-bin should have been removed via Ground C")
	}
}

func TestConservativeFilterHardGuardBlocksModelMislabeledRepoBugs(t *testing.T) {
	findings := []finding.Finding{
		// Repo-internal security bug whose scenario casually mentions "dependency",
		// when the model wrongly sets repo_grounded_contradiction=false and writes
		// "External dependency not vendored" in its own reasoning.
		{
			ID: "pr10-n4-rm", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96,
			Title:    "url_pattern matches raw uncleaned RequestURI unlike MatchPath and file_server",
			Scenario: "Passes r.URL.RequestURI() instead of CleanPath(r.URL.Path); exact external dependency normalization is unverified.",
			Evidence: []finding.Ref{
				{Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96, Note: "passes RequestURI"},
				{Path: "modules/caddyhttp/matchers.go", StartLine: 714, EndLine: 722, Note: "MatchPathRE uses cleanPath"},
			},
		},
		{
			ID: "pr10-n4-dg", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96,
			Title:    "url_pattern matches raw uncleaned RequestURI unlike MatchPath and file_server (downgrade)",
			Scenario: "Passes r.URL.RequestURI() instead of CleanPath(r.URL.Path); exact external dependency normalization is unverified.",
			Evidence: []finding.Ref{
				{Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96, Note: "passes RequestURI"},
				{Path: "modules/caddyhttp/matchers.go", StartLine: 714, EndLine: 722, Note: "MatchPathRE uses cleanPath"},
			},
		},
		// Repo-owned manifest bugs (package.json, go.mod) must NOT be treated as external deps.
		{
			ID: "pkg-json-bug", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "package.json", StartLine: 12, EndLine: 15,
			Title:    "build script points to deleted entry file src/legacy.ts",
			Scenario: "scripts.build references src/legacy.ts which was deleted in this PR.",
			Evidence: []finding.Ref{{Path: "package.json", StartLine: 12, EndLine: 15, Note: "scripts.build entry"}},
		},
		{
			ID: "go-mod-bug", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "go.mod", StartLine: 3, EndLine: 3,
			Title:    "go directive downgraded below stdlib features used in diff",
			Scenario: "go.mod sets go 1.21 while the PR uses slices.Values from Go 1.23.",
			Evidence: []finding.Ref{{Path: "go.mod", StartLine: 3, EndLine: 3, Note: "go directive"}},
		},
		// Repo-internal bugs mentioning broad generic words ("binary asset", "third-party", "第三方", "二进制")
		// must NOT bypass the guard when the model hallucinates external reasoning.
		{
			ID: "generic-kw-bug", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "internal/upload/handler.go", StartLine: 40, EndLine: 55,
			Title:    "Uploaded binary asset skips size limit and third-party webhook signature uses ==",
			Scenario: "处理第三方回调和二进制上传时跳过校验。",
			Evidence: []finding.Ref{{Path: "internal/upload/handler.go", StartLine: 40, EndLine: 55, Note: "missing size check"}},
		},
		// Cross-file repo-internal bug that even contains an explicit external phrase in passing
		// must be blocked from BOTH destructive Ground C deletion AND external-dep downgrade.
		{
			ID: "cross-file-bug-rm", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "internal/router/match.go", StartLine: 20, EndLine: 30,
			Title:    "Router normalizes path differently from auth middleware",
			Scenario: "match.go uses raw path while auth.go cleans it; helper dependency source is not installed.",
			Evidence: []finding.Ref{
				{Path: "internal/router/match.go", StartLine: 20, EndLine: 30, Note: "raw path"},
				{Path: "internal/router/auth.go", StartLine: 12, EndLine: 18, Note: "cleaned path"},
			},
		},
		{
			ID: "cross-file-bug-dg", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96,
			Title:    "url_pattern matches raw RequestURI unlike MatchPath (explicit external phrase downgrade)",
			Scenario: "Passes raw RequestURI instead of CleanPath; helper dependency source is not installed.",
			Evidence: []finding.Ref{
				{Path: "modules/caddyhttp/urlpatternmatcher.go", StartLine: 91, EndLine: 96, Note: "passes RequestURI"},
				{Path: "modules/caddyhttp/matchers.go", StartLine: 714, EndLine: 722, Note: "MatchPathRE uses cleanPath"},
			},
		},
		// Test-versus-code contradiction (source + *_test.go) must count as multi-file repo evidence
		// and be blocked from BOTH Ground C deletion and external-dep downgrade.
		{
			ID: "test-vs-code-dg", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "internal/router/match.go", StartLine: 12, EndLine: 18,
			Title:    "Implementation contradicts unit test expectation for path normalization",
			Scenario: "Test asserts clean path while implementation returns raw path; helper dependency source is not installed.",
			Evidence: []finding.Ref{
				{Path: "internal/router/match.go", StartLine: 12, EndLine: 18, Note: "returns raw path"},
				{Path: "internal/router/match_test.go", StartLine: 20, EndLine: 30, Note: "test asserts clean path"},
			},
		},
		// Single-file repo bug containing an explicit external phrase without deterministic
		// binary/vendored evidence must STILL be blocked from destructive Ground C deletion.
		{
			ID: "single-file-bug-rm", Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "internal/cli/flags.go", StartLine: 40, EndLine: 45,
			Title:    "Flag parser misreads separator after --",
			Scenario: "Loop skips terminator check; downstream behavior cannot be verified locally.",
			Evidence: []finding.Ref{{Path: "internal/cli/flags.go", StartLine: 40, EndLine: 45, Note: "misses --"}},
		},
		// Affirmative Chinese phrasing and middleware "not installed in" must NOT trigger external signal.
		{
			ID: "affirmative-zh-dg", Kind: finding.KindSecurity, Severity: finding.SeverityError,
			Path: "internal/auth/verify.go", StartLine: 10, EndLine: 15,
			Title:    "调用方忽略签名校验错误",
			Scenario: "仓库内该包源码可核对，但调用方忽略了返回的错误；middleware is not installed in the router chain.",
			Evidence: []finding.Ref{{Path: "internal/auth/verify.go", StartLine: 10, EndLine: 15, Note: "ignores err"}},
		},
		// Deterministic vendored path speculation -> still allowed to remove via Ground C.
		{
			ID: "vendored-spec", Kind: finding.KindBug, Severity: finding.SeverityWarning,
			Path: "vendor/example.com/lib/client.go", StartLine: 10, EndLine: 12,
			Title:    "Unverified behavior in vendored library",
			Scenario: "Assumes upstream server behavior.",
		},
		// Genuine investigate speculation with explicit uninspectable phrase -> still allowed to remove.
		{
			ID: "inv-spec", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning,
			Path: "app/src/host/tools-compat.js", StartLine: 11, EndLine: 21,
			Title:    "If SDK 0.2.3 getAll returns wrapped objects, masking fails",
			Scenario: "仓库未安装依赖，0.2.3 的返回形状无法在本地核对。",
		},
	}

	decision := ConservativeFilterDecision{
		Analysis: []FilterAnalysisEntry{
			{ID: "pr10-n4-rm", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "pr10-n4-dg", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "pkg-json-bug", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "go-mod-bug", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "generic-kw-bug", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "cross-file-bug-rm", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "cross-file-bug-dg", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "test-vs-code-dg", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "single-file-bug-rm", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "affirmative-zh-dg", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundUnverifiedDependencyOrAsset, Reasoning: "External dependency not vendored"},
			{ID: "vendored-spec", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Pure external vendored library speculation."},
			{ID: "inv-spec", ProtectedCategory: ProtectedNone, RepoGroundedContradiction: false, Ground: GroundSpeculativeExternalDepOrAsset, Reasoning: "Pure unseen external SDK 0.2.3 speculation."},
		},
		CommentIDs:             []string{"pr10-n4-rm", "pkg-json-bug", "generic-kw-bug", "cross-file-bug-rm", "single-file-bug-rm", "vendored-spec", "inv-spec"},
		DowngradeToInvestigate: []string{"pr10-n4-dg", "go-mod-bug", "cross-file-bug-dg", "test-vs-code-dg", "affirmative-zh-dg"},
	}

	kept, rep := applyConservativeFilterDecisionWithContext(findings, decision, nil, nil, true, nil)
	if len(rep.Downgraded) != 0 {
		t.Fatalf("expected 0 downgraded when model mislabels repo bugs, got %+v", rep.Downgraded)
	}
	if len(rep.Removed) != 2 {
		t.Fatalf("expected only vendored-spec and inv-spec removed, got %+v", rep.Removed)
	}
	byID := map[string]finding.Finding{}
	for _, f := range kept {
		byID[f.ID] = f
	}
	for _, wantKept := range []struct {
		id   string
		kind finding.Kind
	}{
		{"pr10-n4-rm", finding.KindSecurity},
		{"pr10-n4-dg", finding.KindSecurity},
		{"pkg-json-bug", finding.KindBug},
		{"go-mod-bug", finding.KindBug},
		{"generic-kw-bug", finding.KindSecurity},
		{"cross-file-bug-rm", finding.KindBug},
		{"cross-file-bug-dg", finding.KindSecurity},
		{"test-vs-code-dg", finding.KindBug},
		{"single-file-bug-rm", finding.KindBug},
		{"affirmative-zh-dg", finding.KindSecurity},
	} {
		got, ok := byID[wantKept.id]
		if !ok {
			t.Errorf("expected %q to be kept, but it was removed", wantKept.id)
		} else if got.Kind != wantKept.kind {
			t.Errorf("%q kind = %q, want %q", wantKept.id, got.Kind, wantKept.kind)
		}
	}
	for _, wantRemoved := range []string{"vendored-spec", "inv-spec"} {
		if _, ok := byID[wantRemoved]; ok {
			t.Errorf("expected %q to be removed via Ground C", wantRemoved)
		}
	}
}

func TestConservativeFilterRunsConcurrentlyWithRecheckAndSkipsHistoryCoveredDiff(t *testing.T) {
	t.Run("historyCoveredDiffFiles skips re-embedding folded diff read in survey", func(t *testing.T) {
		folded := diff.NewAddedFile("folded.go", []byte(strings.Repeat("foldedLine()\n", 300)))
		input := &source.ReviewInput{Mode: source.ModeRange, Diff: &diff.Set{Files: []*diff.File{folded}}}
		common := BuildCommonWithBudget(input, "en", 4096)
		if common.FullDiff || !common.FoldedFiles[folded.Path] {
			t.Fatal("fixture must fold folded.go")
		}
		history := []llm.Message{
			{Role: "user", Parts: surveyInitialParts(common, "survey")},
			{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d1", Name: "read_diff", Args: json.RawMessage(`{"paths":["folded.go"]}`)}}}},
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d1", Content: diff.NumberedFile(folded, nil)}}}},
			llm.TextMessage("assistant", "summary"),
		}
		covered := historyCoveredDiffFiles(history)
		if !covered["folded.go"] {
			t.Fatalf("expected folded.go covered by survey read_diff, got %v", covered)
		}
		findings := []finding.Finding{{ID: "f1", Kind: finding.KindBug, Path: "folded.go", StartLine: 1, EndLine: 1}}
		task, cov := buildConservativeFilterTaskWithHistory(findings, nil, input, common, "en", true, covered)
		if strings.Contains(task, "foldedLine()") || !cov.hasFullDiffFor(findings[0]) {
			t.Fatalf("expected history-covered folded diff omitted from filter task with full coverage, cov=%+v", cov)
		}
		if !strings.Contains(task, "and the survey context above") || !strings.Contains(task, "do not call any tools") {
			t.Fatalf("missing history/tool-free guidance in filter task:\n%s", task)
		}
	})

	t.Run("filter executes while recheck is still running", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		input.Prior = []source.PriorFinding{{Finding: findingForTest("prior-1")}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		filterDone := make(chan struct{})
		recheckStarted := make(chan struct{})
		var closeFilterDone, closeRecheckStarted sync.Once
		bugID := finding.Fingerprint(finding.KindBug, "x.go", "Bug")
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			switch {
			case req.ToolChoice == llm.ToolChoiceNone || strings.Contains(task, "conservative filter"):
				defer closeFilterDone.Do(func() { close(filterDone) })
				return terminalEvents("", `{"analysis":[{"id":"`+bugID+`","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`)
			case strings.Contains(task, "rechecker"):
				closeRecheckStarted.Do(func() { close(recheckStarted) })
				// Block recheck until conservative-filter has finished to prove concurrency.
				select {
				case <-filterDone:
				case <-ctx.Done():
				}
				return terminalEvents("", `{"rechecks":[{"id":"prior-1","status":"open","note":"still open"}]}`)
			case strings.Contains(task, "plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`)
			case strings.Contains(task, "review direction"):
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Bug","scenario":"s","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`)
			default:
				return terminalEvents("", "1. Purpose\nTest.\n2. Facts\nx.go:1.\n3. Open questions\nNone.")
			}
		}}
		res, err := Run(ctx, Options{
			Input:       input,
			Plan:        "survey",
			Language:    "en",
			Client:      stream,
			Model:       "fake",
			Concurrency: 4,
			Experiments: Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("Run failed (likely filter deadlocked waiting on recheck): %v", err)
		}
		select {
		case <-recheckStarted:
		default:
			t.Fatal("recheck did not run")
		}
		if len(res.Findings) != 1 || len(res.Rechecks) != 1 || res.FilterReport == nil || res.FilterReport.EvaluatedCount != 1 {
			t.Fatalf("unexpected concurrent result: findings=%d rechecks=%d filter=%+v", len(res.Findings), len(res.Rechecks), res.FilterReport)
		}
	})

	t.Run("historyCoveredDiffFiles ignores safety-fuse truncated, compacted, omitted, and excluded read_diff results", func(t *testing.T) {
		history := []llm.Message{
			{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "survey"}}},
			{Role: "assistant", Parts: []llm.Part{
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d-fuse", Name: "read_diff", Args: json.RawMessage(`{"paths":["a.go"]}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d-compact", Name: "read_diff", Args: json.RawMessage(`{"paths":["b.go"]}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d-excluded", Name: "read_diff", Args: json.RawMessage(`{"paths":["c.bin"]}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d-omitted", Name: "read_diff", Args: json.RawMessage(`{"paths":["d.go"]}`)}},
				{Kind: llm.PartToolUse, ToolUse: &llm.ToolUse{ID: "d-ok", Name: "read_diff", Args: json.RawMessage(`{"paths":["ok.go"]}`)}},
			}},
			{Role: "user", Parts: []llm.Part{
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d-fuse", Content: "=== a.go (modified, +10 -0) ===\n+1  x()\n...[truncated to fit context window for final summary]"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d-compact", Content: "=== b.go (modified, +10 -0) ===\n+1  y()\n[compacted]\n"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d-excluded", Content: "=== c.bin (excluded: binary) ===\nDiff omitted because this file is excluded (binary).\n"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d-omitted", Content: "[omitted]"}},
				{Kind: llm.PartToolResult, ToolResult: &llm.ToolResult{ToolUseID: "d-ok", Content: "=== ok.go (added, +1 -0) ===\n+1  ok()\n"}},
			}},
			llm.TextMessage("assistant", "summary"),
		}
		covered := historyCoveredDiffFiles(history)
		for _, bad := range []string{"a.go", "b.go", "c.bin", "d.go"} {
			if covered[bad] {
				t.Fatalf("expected %q NOT to be marked diff-covered, got %v", bad, covered)
			}
		}
		if !covered["ok.go"] {
			t.Fatalf("expected ok.go to be marked diff-covered, got %v", covered)
		}
	})

	t.Run("preFiltered preserves filtered findings when recheck later fails incomplete", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		input.Prior = []source.PriorFinding{{Finding: findingForTest("prior-1")}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		filterDone := make(chan struct{})
		var closeFilterDone sync.Once
		keepID := finding.Fingerprint(finding.KindBug, "x.go", "Real Bug")
		dropID := finding.Fingerprint(finding.KindInvestigate, "x.go", "Speculative external lib note")
		stream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			switch {
			case req.ToolChoice == llm.ToolChoiceNone || strings.Contains(task, "conservative filter"):
				defer closeFilterDone.Do(func() { close(filterDone) })
				return terminalEvents("", `{"analysis":[{"id":"`+keepID+`","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"},{"id":"`+dropID+`","protected_category":"none","repo_grounded_contradiction":false,"ground":"ground_c_unverified_external_speculation","reasoning":"pure external dep speculation"}],"comment_ids":["`+dropID+`"]}`), nil
			case strings.Contains(task, "rechecker"):
				select {
				case <-filterDone:
				case <-ctx.Done():
				}
				return nil, &llm.HTTPError{StatusCode: 429, RetryAfter: 5 * time.Minute, Body: "rate limited"}
			case strings.Contains(task, "plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`), nil
			case strings.Contains(task, "review direction"):
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Real Bug","scenario":"s","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]},{"kind":"investigate","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Speculative external lib note","scenario":"speculates about external lib","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`), nil
			default:
				return terminalEvents("", "1. Purpose\nTest.\n2. Facts\nx.go:1.\n3. Open questions\nNone."), nil
			}
		}}
		res, err := Run(ctx, Options{
			Input:           input,
			Plan:            "survey",
			Language:        "en",
			Client:          stream,
			Model:           "fake",
			Concurrency:     4,
			RetryIncomplete: true,
			Experiments:     Experiments{ConservativeFilter: true},
		})
		var inc *IncompleteRetryableError
		if !errors.As(err, &inc) {
			t.Fatalf("expected IncompleteRetryableError from failed recheck, got err=%v", err)
		}
		if res.FilterReport == nil || len(res.FilterReport.Removed) != 1 {
			t.Fatalf("expected FilterReport to record 1 removed finding, got %+v", res.FilterReport)
		}
		if len(res.Findings) != 1 || res.Findings[0].ID != keepID {
			t.Fatalf("preFiltered findings were overwritten after recheck failure: got %+v, want only %s", res.Findings, keepID)
		}
	})
}

type effortScopedFilterStreamer struct {
	*routeStreamer
	scoped bool
}

func (s effortScopedFilterStreamer) EffortScopedCache(string) bool { return s.scoped }

type effortScopedErrStreamer struct {
	*routeErrStreamer
	scoped bool
}

func (s effortScopedErrStreamer) EffortScopedCache(string) bool { return s.scoped }

func TestEffortScopedResumedSurveyConservativeFilterKeepsReviewerEffort(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cpStore := NewCheckpointStore(t.TempDir())

	plannerJSON := `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`
	reviewerJSON := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Real defect","scenario":"check x.go","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
	bugID := finding.Fingerprint(finding.KindBug, "x.go", "Real defect")
	filterJSON := `{"analysis":[{"id":"` + bugID + `","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`

	// Pass 1: Survey completes and checkpoints, then Planner fails fast so Pass 2 resumes with surv=0.
	pass1Stream := effortScopedErrStreamer{
		routeErrStreamer: &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			if strings.Contains(task, "plan the review") {
				return nil, &llm.RequestError{Err: errors.New("stop after survey")}
			}
			return terminalEvents("", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1.\n3. Open questions\nNone."), nil
		}},
		scoped: true,
	}
	_, _ = Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        pass1Stream,
		Model:         "gpt-5",
		EndpointModel: "openai/gpt-5",
		Intensity:     "heavy",
		Checkpoints:   cpStore,
		Experiments:   Experiments{ConservativeFilter: true},
	})

	// Pass 2 (surv=0): Survey is restored from checkpoint; Planner, Reviewer, and ConservativeFilter must all use "high".
	var mu sync.Mutex
	var stages []struct {
		name   string
		effort string
	}
	pass2Stream := effortScopedFilterStreamer{
		routeStreamer: &routeStreamer{handler: func(req llm.Request) []llm.Event {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			stage := "survey"
			var reply string
			switch {
			case req.ToolChoice == llm.ToolChoiceNone || strings.Contains(task, "conservative secondary verification filter"):
				stage = "filter"
				reply = filterJSON
			case strings.Contains(task, "plan the review"):
				stage = "planner"
				reply = plannerJSON
			case strings.Contains(task, "review direction"):
				stage = "reviewer"
				reply = reviewerJSON
			default:
				reply = "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1.\n3. Open questions\nNone."
			}
			mu.Lock()
			stages = append(stages, struct{ name, effort string }{stage, req.Effort})
			mu.Unlock()
			return terminalEvents("", reply)
		}},
		scoped: true,
	}
	res, err := Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        pass2Stream,
		Model:         "gpt-5",
		EndpointModel: "openai/gpt-5",
		Intensity:     "heavy",
		Checkpoints:   cpStore,
		Experiments:   Experiments{ConservativeFilter: true},
	})
	if err != nil {
		t.Fatalf("resumed Run failed: %v", err)
	}
	if res.FilterReport == nil || !res.FilterReport.Enabled {
		t.Fatalf("expected FilterReport enabled, got %+v", res.FilterReport)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stages) != 3 {
		t.Fatalf("expected 3 live stages on surv=0 resume (planner, reviewer, filter), got %+v", stages)
	}
	for _, st := range stages {
		if st.name == "survey" {
			t.Fatalf("expected survey restored from checkpoint (surv=0), got stages=%+v", stages)
		}
		if st.effort != "high" {
			t.Fatalf("stage %s used effort %q on effort-scoped resumed run, want high (stages=%+v)", st.name, st.effort, stages)
		}
	}
}

type anthropicFilterWireStreamer struct {
	*routeStreamer
}

func (anthropicFilterWireStreamer) EffortScopedCache(string) bool { return true }

func (anthropicFilterWireStreamer) EffectiveMaxTokens(model, effort string, limit int) int {
	client := llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolAnthropic}}
	return client.EffectiveMaxTokens(model, effort, limit)
}

func TestConservativeFilterStepsDownAnthropicHighEffortOnTightWindow(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plannerJSON := `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`
	reviewerJSON := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Real defect","scenario":"check x.go","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
	bugID := finding.Fingerprint(finding.KindBug, "x.go", "Real defect")
	filterJSON := `{"analysis":[{"id":"` + bugID + `","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`

	var filterEffort string
	stream := anthropicFilterWireStreamer{&routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case req.ToolChoice == llm.ToolChoiceNone || strings.Contains(task, "conservative secondary verification filter"):
			filterEffort = req.Effort
			return terminalEvents("", filterJSON)
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", plannerJSON)
		case strings.Contains(task, "review direction"):
			return terminalEvents("", reviewerJSON)
		default:
			return terminalEvents("", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1.\n3. Open questions\nNone.")
		}
	}}}

	// 32k context window with ~9k prompt: Anthropic high thinking requires 25,600
	// tokens (9k + 25.6k > 32,768), so filter steps down to "low" (16,384).
	input.Rules = append(input.Rules, source.RuleFile{Path: "AGENTS.md", Content: strings.Repeat("Repository rule text for filter budget test.\n", 250)})
	res, err := Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        stream,
		Model:         "claude-sonnet-4-5",
		EndpointModel: "anthropic/claude-sonnet-4-5",
		Effort:        "high",
		ContextWindow: 32_768,
		Experiments:   Experiments{ConservativeFilter: true},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.FilterReport == nil || !res.FilterReport.Enabled {
		t.Fatalf("expected enabled FilterReport, got %+v", res.FilterReport)
	}
	if filterEffort != "low" {
		t.Fatalf("tight-window Anthropic filter effort = %q, want low", filterEffort)
	}

	// On a 200k window, the same prompt + 25,600 thinking budget fits cleanly and keeps "high".
	filterEffort = ""
	res, err = Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        stream,
		Model:         "claude-sonnet-4-5",
		EndpointModel: "anthropic/claude-sonnet-4-5",
		Effort:        "high",
		ContextWindow: 200_000,
		Experiments:   Experiments{ConservativeFilter: true},
	})
	if err != nil {
		t.Fatalf("200k Run failed: %v", err)
	}
	if filterEffort != "high" {
		t.Fatalf("200k Anthropic filter effort = %q, want high", filterEffort)
	}
}

type chatAdaptiveFilterStreamer struct {
	*routeStreamer
}

func (chatAdaptiveFilterStreamer) AdaptiveToolChoiceCache(string) bool { return true }

func TestConservativeFilterChatAdaptiveToolChoiceAndHistoryEffortFallback(t *testing.T) {
	input := testInput()
	input.RepoDir = t.TempDir()
	input.MainDir = input.RepoDir
	if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plannerJSON := `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`
	reviewerJSON := `{"findings":[{"kind":"bug","severity":"warning","path":"x.go","start_line":1,"end_line":1,"title":"Real defect","scenario":"check x.go","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`
	bugID := finding.Fingerprint(finding.KindBug, "x.go", "Real defect")
	filterJSON := `{"analysis":[{"id":"` + bugID + `","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`

	// 1. Warm inherited history on OpenAI Chat with Heavy intensity (unset explicit effort):
	// Reviewer runs at "high", conservative-filter aligns to "high" and keeps Turn 1 wire ToolChoice="",
	// then escalates Turn 2 to ToolChoice="none" after refusing a prohibited tool call.
	var filterReqs []llm.Request
	stream := chatAdaptiveFilterStreamer{&routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		if strings.Contains(task, "conservative secondary verification filter") || len(filterReqs) > 0 {
			filterReqs = append(filterReqs, req)
			if len(filterReqs) == 1 {
				return toolCallEvents("bad-call", "read_file", `{"path":"x.go"}`)
			}
			return terminalEvents("", filterJSON)
		}
		switch {
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", plannerJSON)
		case strings.Contains(task, "review direction"):
			return terminalEvents("", reviewerJSON)
		default:
			return terminalEvents("", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1.\n3. Open questions\nNone.")
		}
	}}}

	res, err := Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        stream,
		Model:         "gateway/model",
		Intensity:     "heavy",
		ContextWindow: 128_000,
		Experiments:   Experiments{ConservativeFilter: true},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(filterReqs) != 2 || len(res.Findings) != 1 {
		t.Fatalf("filterReqs=%d findings=%d", len(filterReqs), len(res.Findings))
	}
	if filterReqs[0].Effort != "high" || filterReqs[0].ToolChoice != "" {
		t.Fatalf("turn 1 filter Effort=%q ToolChoice=%q, want high and empty", filterReqs[0].Effort, filterReqs[0].ToolChoice)
	}
	if filterReqs[1].Effort != "high" || filterReqs[1].ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("turn 2 filter Effort=%q ToolChoice=%q, want high and none", filterReqs[1].Effort, filterReqs[1].ToolChoice)
	}

	// 2. When inherited history is too large for ContextWindow, conservative-filter
	// drops history, steps back to base filter effort ("low" on non-effort-scoped Chat),
	// and preserves ToolChoice="none" since no warm history was inherited.
	var fallbackReq llm.Request
	hugeSurvey := "1. Purpose\nCheck.\n2. Facts\n" + strings.Repeat("fact line about x.go\n", 2000) + "3. Open questions\nNone."
	tightStream := chatAdaptiveFilterStreamer{&routeStreamer{handler: func(req llm.Request) []llm.Event {
		last := req.Messages[len(req.Messages)-1]
		task := last.Parts[len(last.Parts)-1].Text
		switch {
		case strings.Contains(task, "conservative secondary verification filter"):
			fallbackReq = req
			return terminalEvents("", filterJSON)
		case strings.Contains(task, "plan the review"):
			return terminalEvents("", plannerJSON)
		case strings.Contains(task, "review direction"):
			return terminalEvents("", reviewerJSON)
		default:
			return terminalEvents("", hugeSurvey)
		}
	}}}
	res, err = Run(t.Context(), Options{
		Input:         input,
		Plan:          "survey",
		Client:        tightStream,
		Model:         "gateway/model",
		Effort:        "high",
		ContextWindow: 16_000,
		Experiments:   Experiments{ConservativeFilter: true},
	})
	if err != nil || len(res.Findings) != 1 {
		t.Fatalf("tight-window Run failed: err=%v findings=%d", err, len(res.Findings))
	}
	if len(fallbackReq.Messages) != 1 {
		t.Fatalf("expected no-history fresh fallback (1 message), got %d messages", len(fallbackReq.Messages))
	}
	if fallbackReq.Effort != "low" || fallbackReq.ToolChoice != llm.ToolChoiceNone {
		t.Fatalf("no-history fallback Effort=%q ToolChoice=%q, want low and none", fallbackReq.Effort, fallbackReq.ToolChoice)
	}

	// 3. Verify history-originating stage effort alignment across Survey ("low"),
	// Planner ("medium"), Reviewer ("high"), and no-history ("low" + ToolChoice="none")
	// under Heavy intensity when no explicit effort override is set.
	common := BuildCommon(input, "en")
	warmHistory := syntheticSurveyHistory(common, "survey task", "1. Purpose\nCheck x.go.\n2. Facts\nx.go:1.\n3. Open questions\nNone.")
	candidates := []finding.Finding{{
		ID: bugID, Kind: finding.KindBug, Severity: finding.SeverityWarning,
		Path: "x.go", StartLine: 1, EndLine: 1, Title: "Real defect", Scenario: "check x.go",
		Evidence: []finding.Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "line 1"}},
	}}
	for _, tc := range []struct {
		name       string
		hasHistory bool
		stage      reviewStage
		wantEffort string
		wantChoice string
	}{
		{"survey-originated history", true, stageSurvey, "low", ""},
		{"planner-originated history", true, stagePlanner, "medium", ""},
		{"reviewer-originated history", true, stageReviewer, "high", ""},
		{"no inherited history", false, stageReviewer, "low", llm.ToolChoiceNone},
	} {
		var gotReq llm.Request
		st := chatAdaptiveFilterStreamer{&routeStreamer{handler: func(req llm.Request) []llm.Event {
			gotReq = req
			return terminalEvents("", filterJSON)
		}}}
		var histFn func(Endpoint) []llm.Message
		if tc.hasHistory {
			histFn = func(Endpoint) []llm.Message { return warmHistory }
		}
		opts := Options{
			Input:         input,
			Client:        st,
			Model:         "gateway/model",
			Intensity:     "heavy",
			ContextWindow: 128_000,
			Pool:          NewWorkerPool(1),
			Experiments:   Experiments{ConservativeFilter: true},
		}
		kept, rep, _, fErr := runConservativeFilter(
			t.Context(), opts, common, []agent.Tool{staticReadTool{out: "ok"}},
			candidates, nil, histFn, tc.stage, nil, func(string, llm.Usage) {},
		)
		if fErr != nil || len(kept) != 1 || !rep.Enabled {
			t.Fatalf("%s: err=%v kept=%d rep=%+v", tc.name, fErr, len(kept), rep)
		}
		if gotReq.Effort != tc.wantEffort || gotReq.ToolChoice != tc.wantChoice {
			t.Fatalf("%s: Effort=%q ToolChoice=%q, want Effort=%q ToolChoice=%q",
				tc.name, gotReq.Effort, gotReq.ToolChoice, tc.wantEffort, tc.wantChoice)
		}
	}
}

func TestConservativeFilterPassTrackerFailOpen(t *testing.T) {
	t.Run("skips LLM call and fails open when passTracker is already tripped", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			calls.Add(1)
			return terminalEvents("", `{"analysis":[],"comment_ids":[]}`), nil
		}}
		tracker := newPassEndpointTracker("gateway/model", nil)
		tracker.recordFailure("gateway/model", "reviewer-d1", &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "bad key"})
		if !tracker.isTripped("gateway/model") {
			t.Fatal("expected tracker to be tripped")
		}
		artifacts := &Artifacts{Dir: t.TempDir()}
		defer artifacts.Close()
		inFindings := []finding.Finding{findingForTest("f1")}
		opts := Options{
			Input:         input,
			Client:        client,
			Model:         "model",
			EndpointModel: "gateway/model",
			Language:      "en",
			Pool:          NewWorkerPool(2),
			Experiments:   Experiments{ConservativeFilter: true},
			passTracker:   tracker,
		}
		common := BuildCommonWithBudget(input, "en", 128_000)
		kept, rep, agentRep, runErr := runConservativeFilter(t.Context(), opts, common, nil, inFindings, nil, nil, stageReviewer, artifacts, func(string, llm.Usage) {})
		if runErr != nil {
			t.Fatalf("expected fail-open nil error, got %v", runErr)
		}
		if calls.Load() != 0 {
			t.Fatalf("filter made %d LLM calls despite tripped endpoint, want 0", calls.Load())
		}
		if len(kept) != 1 || kept[0].ID != "f1" || rep.KeptCount != 1 || rep.Error == "" || agentRep == nil || !agentRep.Failed {
			t.Fatalf("unexpected fail-open output: kept=%+v rep=%+v agentRep=%+v", kept, rep, agentRep)
		}
	})

	t.Run("hard failure in filter trips passTracker while preserving fail-open findings", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			return nil, &llm.HTTPError{StatusCode: http.StatusUnauthorized, Body: "revoked key"}
		}}
		tracker := newPassEndpointTracker("gateway/model", nil)
		artifacts := &Artifacts{Dir: t.TempDir()}
		defer artifacts.Close()
		inFindings := []finding.Finding{findingForTest("f1")}
		opts := Options{
			Input:         input,
			Client:        client,
			Model:         "model",
			EndpointModel: "gateway/model",
			Language:      "en",
			Pool:          NewWorkerPool(2),
			Experiments:   Experiments{ConservativeFilter: true},
			passTracker:   tracker,
		}
		common := BuildCommonWithBudget(input, "en", 128_000)
		kept, rep, agentRep, runErr := runConservativeFilter(t.Context(), opts, common, nil, inFindings, nil, nil, stageReviewer, artifacts, func(string, llm.Usage) {})
		if runErr != nil {
			t.Fatalf("expected fail-open nil error on 401, got %v", runErr)
		}
		if !tracker.isTripped("gateway/model") {
			t.Fatal("expected hard 401 in conservative-filter to trip passTracker")
		}
		if len(kept) != 1 || rep.KeptCount != 1 || agentRep == nil || agentRep.limit == nil {
			t.Fatalf("expected preserved findings and recorded endpoint limit: kept=%+v rep=%+v agentRep=%+v", kept, rep, agentRep)
		}
	})

	t.Run("filter-local TurnTimeout fails open without poisoning concurrent mandatory recheck", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		input.Prior = []source.PriorFinding{{Finding: findingForTest("prior-1")}}
		filterDone := make(chan struct{})
		var closeFilterDone sync.Once
		stream := &routeErrStreamer{handler: func(req llm.Request) ([]llm.Event, error) {
			last := req.Messages[len(req.Messages)-1]
			task := last.Parts[len(last.Parts)-1].Text
			switch {
			case req.ToolChoice == llm.ToolChoiceNone || strings.Contains(task, "conservative filter"):
				defer closeFilterDone.Do(func() { close(filterDone) })
				return nil, &llm.TurnTimeoutError{Timeout: 10 * time.Minute, Elapsed: 10 * time.Minute}
			case strings.Contains(task, "rechecker"):
				<-filterDone
				return terminalEvents("", `{"rechecks":[{"id":"prior-1","status":"open","note":"still present"}]}`), nil
			case strings.Contains(task, "plan the review"):
				return terminalEvents("", `{"assessment":{"verdict":"changes-requested","summary":"issues","direction":""},"directions":[{"name":"check","focus":"x.go","questions":["ok?"]}]}`), nil
			case strings.Contains(task, "review direction"):
				return terminalEvents("", `{"findings":[{"kind":"bug","severity":"error","path":"x.go","start_line":1,"end_line":1,"title":"Real Bug","scenario":"s","evidence":[{"path":"x.go","start_line":1,"end_line":1,"note":"line 1"}]}]}`), nil
			default:
				return terminalEvents("", "1. Purpose\nTest.\n2. Facts\nx.go:1.\n3. Open questions\nNone."), nil
			}
		}}
		res, err := Run(t.Context(), Options{
			Input:              input,
			Plan:               "survey",
			Language:           "en",
			Client:             stream,
			Model:              "model",
			EndpointModel:      "gateway/model",
			Concurrency:        4,
			FailoverIncomplete: true,
			FailoverAvailable:  func() bool { return true },
			Experiments:        Experiments{ConservativeFilter: true},
		})
		if err != nil {
			t.Fatalf("filter-local TurnTimeout poisoned review/recheck: %v", err)
		}
		if len(res.Findings) != 1 || len(res.Rechecks) != 1 || res.Rechecks[0].ExecutionFailed || res.FilterReport == nil || res.FilterReport.Error == "" {
			t.Fatalf("unexpected result: findings=%d rechecks=%+v filter=%+v", len(res.Findings), res.Rechecks, res.FilterReport)
		}
	})

	t.Run("keeps pre-headers idle retry even when failover backup exists", func(t *testing.T) {
		input := testInput()
		input.RepoDir = t.TempDir()
		input.MainDir = input.RepoDir
		if err := os.WriteFile(filepath.Join(input.RepoDir, "x.go"), []byte("fmt.Println(1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int32
		client := &scriptedStreamer{fn: func(_ context.Context, _ llm.Request) ([]llm.Event, error) {
			if calls.Add(1) == 1 {
				return nil, &llm.StreamIdleError{Idle: time.Millisecond, BeforeHeaders: true}
			}
			return terminalEvents("", `{"analysis":[{"id":"f1","protected_category":"none","repo_grounded_contradiction":true,"ground":"keep","reasoning":"valid"}],"comment_ids":[]}`), nil
		}}
		artifacts := &Artifacts{Dir: t.TempDir()}
		defer artifacts.Close()
		inFindings := []finding.Finding{findingForTest("f1")}
		opts := Options{
			Input:              input,
			Client:             client,
			Model:              "model",
			EndpointModel:      "gateway/model",
			Language:           "en",
			Pool:               NewWorkerPool(2),
			IdleTimeout:        time.Millisecond,
			FailoverIncomplete: true,
			FailoverAvailable:  func() bool { return true },
			Experiments:        Experiments{ConservativeFilter: true},
			passTracker:        newPassEndpointTracker("gateway/model", func() bool { return true }),
		}
		common := BuildCommonWithBudget(input, "en", 128_000)
		kept, rep, agentRep, runErr := runConservativeFilter(t.Context(), opts, common, nil, inFindings, nil, nil, stageReviewer, artifacts, func(string, llm.Usage) {})
		if runErr != nil {
			t.Fatalf("unexpected error: %v", runErr)
		}
		if calls.Load() != 2 {
			t.Fatalf("filter calls = %d, want 2 (must retry once on BeforeHeaders idle instead of failing open immediately)", calls.Load())
		}
		if len(kept) != 1 || rep.Error != "" || agentRep == nil || agentRep.Failed {
			t.Fatalf("expected filter recovery on retry: kept=%+v rep=%+v agentRep=%+v", kept, rep, agentRep)
		}
	})
}
