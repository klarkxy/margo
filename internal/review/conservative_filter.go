package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
)

// ProtectedCategory identifies one of the five subject categories that receive
// an unconditional retention veto BEFORE correctness evaluation in the
// conservative secondary filter.
type ProtectedCategory string

const (
	ProtectedNone                ProtectedCategory = "none"
	ProtectedMemorySafety        ProtectedCategory = "memory_safety"
	ProtectedConcurrency         ProtectedCategory = "concurrency"
	ProtectedDeclarationsLinkage ProtectedCategory = "declarations_linkage"
	ProtectedBehavioralCompat    ProtectedCategory = "behavioral_compat"
	ProtectedUnusedParams        ProtectedCategory = "unused_params"
)

// RemovalGround identifies the exhaustive grounds under which the
// conservative secondary filter may remove or downgrade a finding.
type RemovalGround string

const (
	GroundKeep                          RemovalGround = "keep"
	GroundAbsentFromDiff                RemovalGround = "ground_a_absent_from_diff"
	GroundLiteralContradiction          RemovalGround = "ground_b_literal_contradiction"
	GroundSpeculativeExternalDepOrAsset RemovalGround = "ground_c_unverified_external_speculation"
	GroundUnverifiedDependencyOrAsset   RemovalGround = "downgrade_unverified_dependency_or_asset"
	GroundPreExistingUntouched          RemovalGround = "downgrade_pre_existing_untouched"
)

// FilterAnalysisEntry records the filter's per-finding reasoning BEFORE
// committing final removal or downgrade IDs.
type FilterAnalysisEntry struct {
	ID                        string            `json:"id"`
	ProtectedCategory         ProtectedCategory `json:"protected_category"`
	RepoGroundedContradiction bool              `json:"repo_grounded_contradiction"`
	Ground                    RemovalGround     `json:"ground"`
	Reasoning                 string            `json:"reasoning"`
}

// ConservativeFilterDecision is the structured JSON reply returned by the
// conservative secondary filter. Note that analysis is ordered strictly before
// comment_ids and downgrade_to_investigate so the model evaluates protected
// subjects and grounds before committing action IDs.
type ConservativeFilterDecision struct {
	Analysis               []FilterAnalysisEntry `json:"analysis"`
	CommentIDs             []string              `json:"comment_ids"`
	DowngradeToInvestigate []string              `json:"downgrade_to_investigate,omitempty"`
}

// FilteredFindingRecord records a single removed, downgraded, or vetoed finding decision.
type FilteredFindingRecord struct {
	ID                string            `json:"id"`
	Ground            RemovalGround     `json:"ground,omitempty"`
	ProtectedCategory ProtectedCategory `json:"protected_category,omitempty"`
	Reasoning         string            `json:"reasoning,omitempty"`
}

// ConservativeFilterReport summarizes the outcome of the conservative filter.
type ConservativeFilterReport struct {
	Enabled            bool                    `json:"enabled"`
	ShortCircuited     bool                    `json:"short_circuited,omitempty"`
	EvaluatedCount     int                     `json:"evaluated_count"`
	KeptCount          int                     `json:"kept_count"`
	Removed            []FilteredFindingRecord `json:"removed,omitempty"`
	Downgraded         []FilteredFindingRecord `json:"downgraded,omitempty"`
	Vetoed             []FilteredFindingRecord `json:"vetoed,omitempty"`
	SkippedInvestigate []string                `json:"skipped_investigate,omitempty"`
	Error              string                  `json:"error,omitempty"`
}

// conservativeFilterSchema defines the JSON schema for the secondary filter.
// Load-bearing ordering: "analysis" strictly precedes "comment_ids" and
// "downgrade_to_investigate" in "properties" (and precedes "comment_ids" in
// "required").
func conservativeFilterSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["analysis", "comment_ids"],
  "properties": {
    "analysis": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "protected_category", "repo_grounded_contradiction", "ground", "reasoning"],
        "properties": {
          "id": { "type": "string" },
          "protected_category": {
            "enum": [
              "none",
              "memory_safety",
              "concurrency",
              "declarations_linkage",
              "behavioral_compat",
              "unused_params"
            ]
          },
          "repo_grounded_contradiction": { "type": "boolean" },
          "ground": {
            "enum": [
              "keep",
              "ground_a_absent_from_diff",
              "ground_b_literal_contradiction",
              "ground_c_unverified_external_speculation",
              "downgrade_unverified_dependency_or_asset",
              "downgrade_pre_existing_untouched"
            ]
          },
          "reasoning": { "type": "string" }
        }
      }
    },
    "comment_ids": {
      "type": "array",
      "items": { "type": "string" }
    },
    "downgrade_to_investigate": {
      "type": "array",
      "items": { "type": "string" }
    }
  }
}`)
}

func normalizeProtectedCategory(cat ProtectedCategory) ProtectedCategory {
	switch ProtectedCategory(strings.ToLower(strings.TrimSpace(string(cat)))) {
	case ProtectedMemorySafety:
		return ProtectedMemorySafety
	case ProtectedConcurrency:
		return ProtectedConcurrency
	case ProtectedDeclarationsLinkage:
		return ProtectedDeclarationsLinkage
	case ProtectedBehavioralCompat:
		return ProtectedBehavioralCompat
	case ProtectedUnusedParams:
		return ProtectedUnusedParams
	default:
		return ProtectedNone
	}
}

func normalizeRemovalGround(g RemovalGround) RemovalGround {
	switch RemovalGround(strings.ToLower(strings.TrimSpace(string(g)))) {
	case GroundAbsentFromDiff:
		return GroundAbsentFromDiff
	case GroundLiteralContradiction:
		return GroundLiteralContradiction
	case GroundSpeculativeExternalDepOrAsset:
		return GroundSpeculativeExternalDepOrAsset
	case GroundUnverifiedDependencyOrAsset:
		return GroundUnverifiedDependencyOrAsset
	case GroundPreExistingUntouched:
		return GroundPreExistingUntouched
	default:
		return GroundKeep
	}
}

func isRemovalGround(g RemovalGround) bool {
	return g == GroundAbsentFromDiff || g == GroundLiteralContradiction || g == GroundSpeculativeExternalDepOrAsset
}

func isDowngradeGround(g RemovalGround) bool {
	return g == GroundUnverifiedDependencyOrAsset || g == GroundPreExistingUntouched
}

var externalDepOrAssetPathMarkers = []string{
	"node_modules/", "vendor/",
}

var externalDepOrAssetExtensions = []string{
	".bin", ".wasm", ".so", ".dll", ".dylib", ".exe", ".jar", ".pyc", ".o", ".a", ".pb",
}

var repoManifestOrLockFileNames = map[string]bool{
	"go.mod":            true,
	"go.sum":            true,
	"package.json":      true,
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"cargo.toml":        true,
	"cargo.lock":        true,
	"setup.py":          true,
	"pyproject.toml":    true,
	"requirements.txt":  true,
	"gemfile":           true,
	"gemfile.lock":      true,
	"pom.xml":           true,
	"build.gradle":      true,
	"build.gradle.kts":  true,
}

// explicitExternalSpeculationPhrases matches unambiguous negative statements
// inside the finding itself that a third-party/external dependency or binary
// asset is absent, uninstalled, unreadable, or uninspectable locally. Generic
// words ("dependency", "third-party", "binary asset"), affirmative statements,
// and model-generated filter reasoning are intentionally excluded.
var explicitExternalSpeculationPhrases = []string{
	// English
	"not vendored", "source is not installed", "dependency is not installed", "dependencies are not installed",
	"package is not installed", "library is not installed", "not installed locally",
	"absent from checkout", "not in checkout", "unbundled", "not available locally",
	"cannot be inspected", "cannot be verified locally", "cannot verify locally",
	"uninspected binary", "unreadable binary", "uninspected asset", "unreadable asset",
	"assumes binary asset",
	"dependency internals", "package internals", "library internals", "module internals", "sdk internals",
	"unseen third-party", "unseen external",
	"unverified third-party", "unverified dependency", "unverified external dependency",
	"unverified external package", "unverified external library",
	"unverified upstream", "unverified host", "unverified asset",
	"speculates about third-party", "speculates third-party", "speculates about external",
	"node_modules", "vendor/",
	// Chinese
	"未安装依赖", "依赖未安装", "包未安装", "未安装该依赖", "未安装第三方",
	"不在仓库", "不在检出", "无对照制品", "无制品源码", "无源码可核对", "无法核对包源码",
	"无法在本地核对", "无法在仓库内核实", "无法在仓库内验证", "仓库内无法验证", "仓库内无法核实",
	"依赖内部", "依赖源码", "未检视的二进制", "不可读的二进制", "无法检视",
	// Japanese
	"未インストール", "未検証の依存", "未検証の外部依存",
	"ローカルで検証できない", "バイナリを検査できない",
}

func isExternalDepOrAssetPath(raw string) bool {
	norm := strings.ToLower(normalizeEvidencePath(raw))
	if norm == "" {
		return false
	}
	for _, marker := range externalDepOrAssetPathMarkers {
		if strings.Contains(norm, marker) {
			return true
		}
	}
	base := norm
	if idx := strings.LastIndexByte(norm, '/'); idx >= 0 {
		base = norm[idx+1:]
	}
	for _, ext := range externalDepOrAssetExtensions {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

func isRepoManifestOrLockPath(raw string) bool {
	norm := strings.ToLower(normalizeEvidencePath(raw))
	if norm == "" {
		return true
	}
	base := norm
	if idx := strings.LastIndexByte(norm, '/'); idx >= 0 {
		base = norm[idx+1:]
	}
	return repoManifestOrLockFileNames[base]
}

func findingHasBinaryEvidence(findingID string, evidence *EvidenceVerificationReport) bool {
	if evidence == nil || findingID == "" {
		return false
	}
	for _, fc := range evidence.Findings {
		if fc.FindingID != findingID {
			continue
		}
		for _, rc := range fc.Refs {
			if rc.Reason == EvidenceBinaryFile {
				return true
			}
		}
	}
	return false
}

func hasDeterministicExternalDepOrAssetEvidence(f finding.Finding, evidence *EvidenceVerificationReport) bool {
	if findingHasBinaryEvidence(f.ID, evidence) || isExternalDepOrAssetPath(f.Path) {
		return true
	}
	for _, ref := range f.Evidence {
		if isExternalDepOrAssetPath(ref.Path) {
			return true
		}
	}
	return false
}

// hasMultiFileRepoEvidence reports whether a finding cites at least two
// distinct non-manifest, non-external repository files (including test-versus-
// code pairs) whose citations were not deterministically flagged missing/binary.
func hasMultiFileRepoEvidence(f finding.Finding, evidence *EvidenceVerificationReport) bool {
	badPaths := map[string]bool{}
	if evidence != nil && f.ID != "" {
		for _, fc := range evidence.Findings {
			if fc.FindingID != f.ID {
				continue
			}
			for _, rc := range fc.Refs {
				if rc.Reason == EvidenceBinaryFile || rc.Reason == EvidenceFileMissing || rc.Reason == EvidenceFileDeleted || rc.Reason == EvidenceInvalidPath {
					if p := strings.ToLower(normalizeEvidencePath(rc.Ref.Path)); p != "" {
						badPaths[p] = true
					}
				}
			}
		}
	}
	files := map[string]bool{}
	add := func(raw string) {
		norm := strings.ToLower(normalizeEvidencePath(raw))
		if norm == "" || badPaths[norm] || isExternalDepOrAssetPath(norm) || isRepoManifestOrLockPath(norm) {
			return
		}
		files[norm] = true
	}
	add(f.Path)
	for _, ref := range f.Evidence {
		add(ref.Path)
	}
	return len(files) >= 2
}

// hasExplicitExternalSpeculationSignal reports whether the finding itself
// states that external dependency internals or binary assets cannot be
// inspected locally. Model-generated filter reasoning and repo-owned manifests
// are excluded.
func hasExplicitExternalSpeculationSignal(f finding.Finding) bool {
	var b strings.Builder
	b.WriteString(f.Title)
	b.WriteByte('\n')
	b.WriteString(f.Scenario)
	for _, ref := range f.Evidence {
		b.WriteByte('\n')
		b.WriteString(ref.Note)
	}
	haystack := strings.ToLower(b.String())
	for _, phrase := range explicitExternalSpeculationPhrases {
		if strings.Contains(haystack, phrase) {
			return true
		}
	}
	return false
}

func externalDepActionBlocked(f finding.Finding, ground RemovalGround, entry FilterAnalysisEntry, evidence *EvidenceVerificationReport) bool {
	if entry.RepoGroundedContradiction {
		return true
	}
	hasDetExt := hasDeterministicExternalDepOrAssetEvidence(f, evidence)

	// Destructive Ground C deletion on bug/security findings requires
	// deterministic external/binary artifact evidence (EvidenceBinaryFile,
	// node_modules/, vendor/, or binary/compiled asset extensions); natural-
	// language phrases alone can never delete a bug/security finding.
	if ground == GroundSpeculativeExternalDepOrAsset && f.Kind != finding.KindInvestigate {
		return !hasDetExt
	}

	// Investigate Ground C removal and bug/security external-dep downgrade both
	// require either deterministic external/binary evidence or an explicit
	// uninspectability statement inside the finding itself.
	if !hasDetExt && !hasExplicitExternalSpeculationSignal(f) {
		return true
	}

	// For bug/security downgrade_unverified_dependency_or_asset without
	// deterministic external/binary evidence, also block when the finding cites
	// multiple distinct repo files (including test-vs-code pairs) so mislabeled
	// repo-grounded contradictions cannot silently disappear via downgrade.
	if ground == GroundUnverifiedDependencyOrAsset && !hasDetExt && hasMultiFileRepoEvidence(f, evidence) {
		return true
	}
	return false
}

func effectiveFilterEffort(slotEffort string) string {
	eff := strings.TrimSpace(slotEffort)
	if eff == "" {
		return ""
	}
	switch strings.ToLower(eff) {
	case "none", "minimal", "low":
		return eff
	default:
		return "low"
	}
}

func (opts Options) filterEffort(slot agentSlot) string {
	// Match the endpoint that actually received this task, including spillover.
	if agent.EffortScopedCache(slot.Client, slot.Model) {
		return opts.stageEffort(slot.Effort, stageReviewer)
	}
	return effectiveFilterEffort(opts.stageEffort(slot.Effort, stageConservativeFilter))
}

func (opts Options) filterEffortForHistory(slot agentSlot, historyStage reviewStage) string {
	if historyStage == "" {
		historyStage = stageReviewer
	}
	return opts.stageEffort(slot.Effort, historyStage)
}

func filterPromptFits(client agent.Streamer, cfg agent.RunConfig, messages []llm.Message) bool {
	if !cfg.PromptFits(messages) {
		return false
	}
	wire, ok := client.(interface {
		EffectiveMaxTokens(model, effort string, limit int) int
	})
	if !ok {
		return true
	}
	win := cfg.ContextWindow
	if win <= 0 {
		win = agent.DefaultFallbackContextWindow
	}
	defs := make([]llm.ToolDef, 0, len(cfg.Tools))
	for _, t := range cfg.Tools {
		defs = append(defs, llm.ToolDef{Name: t.Name(), Description: t.Description(), Schema: t.Schema()})
	}
	input := agent.EstimatePromptTokens(cfg.System, defs, messages)
	required := wire.EffectiveMaxTokens(cfg.Model, cfg.Effort, cfg.MaxTokens)
	return input+required+64 <= win
}

func rangeTouchesDiffHunk(path string, start, end int, input *source.ReviewInput, diffIdx diffEvidenceIndex) bool {
	if input == nil {
		return false
	}
	norm := normalizeEvidencePath(path)
	if norm == "" {
		return false
	}
	if start < 1 {
		start = 1
	}
	if end < start {
		end = start
	}
	if diffIdx.overlapsHunk(norm, start, end) {
		return true
	}
	for _, set := range []*diff.Set{input.Diff, input.Anchor} {
		if set == nil {
			continue
		}
		for _, df := range set.Files {
			if df == nil || normalizeEvidencePath(df.Path) != norm {
				continue
			}
			if df.Status == diff.StatusAdded {
				return true
			}
			for _, h := range df.Hunks {
				if h == nil {
					continue
				}
				// Guard zero-context pure deletion hunks (HeadCount == 0) at their insertion boundary.
				if h.HeadCount == 0 && h.BaseCount > 0 {
					boundaryStart := max(1, h.HeadStart)
					boundaryEnd := h.HeadStart + 1
					if start <= boundaryEnd && boundaryStart <= end {
						return true
					}
				}
			}
		}
	}
	return false
}

func findingTouchesDiffHunk(f finding.Finding, input *source.ReviewInput, diffIdx diffEvidenceIndex) bool {
	if rangeTouchesDiffHunk(f.Path, f.StartLine, f.EndLine, input, diffIdx) {
		return true
	}
	for _, ref := range f.Evidence {
		if rangeTouchesDiffHunk(ref.Path, ref.StartLine, ref.EndLine, input, diffIdx) {
			return true
		}
	}
	return false
}

var protectedCategoryMatchers = []struct {
	category ProtectedCategory
	phrases  []string
}{
	{
		category: ProtectedMemorySafety,
		phrases: []string{
			// English
			"use-after-free", "use after free",
			"double-free", "double free",
			"buffer overflow", "heap overflow", "stack overflow",
			"out-of-bounds", "out of bounds",
			"dangling pointer", "memory leak", "resource leak", "fd leak", "file descriptor leak",
			"memory corruption", "nil pointer dereference", "null pointer dereference", "null dereference",
			"uninitialized memory", "memory safety",
			// Chinese
			"释放后使用", "重复释放", "双重释放", "越界", "缓冲区溢出", "栈溢出", "堆溢出",
			"悬空指针", "空指针", "内存泄漏", "资源泄漏", "句柄泄漏", "未初始化内存", "内存安全",
			// Japanese
			"解放後使用", "二重解放", "範囲外アクセス", "バッファオーバーフロー",
			"ヌルポインタ", "メモリリーク", "リソースリーク", "ダングリングポインタ",
		},
	},
	{
		category: ProtectedConcurrency,
		phrases: []string{
			// English
			"data race", "race condition", "deadlock", "livelock",
			"lock order", "lock ordering", "goroutine leak",
			"concurrent map", "thread safety", "thread-safe",
			"atomicity", "atomic race", "non-atomic", "mutex deadlock",
			// Chinese
			"数据竞争", "竞态条件", "竞态", "死锁", "活锁", "锁顺序",
			"并发读写", "并发安全", "线程安全", "原子性", "非原子", "协程泄漏", "goroutine泄漏", "goroutine 泄漏",
			// Japanese
			"データ競合", "競合状態", "デッドロック", "ロック順序", "スレッドセーフ", "アトミック性", "ゴルーチンリーク",
		},
	},
	{
		category: ProtectedDeclarationsLinkage,
		phrases: []string{
			// English
			"undefined symbol", "duplicate symbol", "linkage error", "linkage mismatch",
			"abi break", "abi mismatch", "declaration mismatch", "signature mismatch",
			"interface mismatch", "header mismatch", "missing declaration", "symbol visibility", "visibility break",
			// Chinese
			"未定义符号", "重复符号", "链接错误", "符号冲突", "签名不匹配",
			"声明不匹配", "接口不匹配", "头文件不匹配", "可见性破坏", "导出符号",
			// Japanese
			"未定義シンボル", "リンクエラー", "シグネチャ不一致", "宣言不一致", "インタフェース不一致",
		},
	},
	{
		category: ProtectedBehavioralCompat,
		phrases: []string{
			// English
			"backward compat", "backwards compat", "backward-compat", "backwards-compat",
			"compatibility break", "breaking change", "breaking api", "api compat",
			"wire format", "protocol compat", "schema compat", "serialization compat",
			"behavioral change", "behavior change", "behavioural change",
			// Chinese
			"向后兼容", "后向兼容", "兼容性破坏", "破坏性变更", "不兼容变更",
			"协议兼容", "行为变更", "语义变更", "序列化兼容",
			// Japanese
			"後方互換", "互換性破壊", "破壊的変更", "挙動変更", "プロトコル互換",
		},
	},
	{
		category: ProtectedUnusedParams,
		phrases: []string{
			// English
			"unused parameter", "unused param", "ignored parameter", "ignored param",
			"unused argument", "ignored argument", "shadowed parameter",
			"dropped parameter", "discarded parameter",
			// Chinese
			"未使用参数", "未使用的参数", "忽略参数", "被忽略的参数", "未使用入参", "参数被遮蔽", "参数未使用",
			// Japanese
			"未使用パラメータ", "未使用引数", "無視されたパラメータ", "シャドーイングされたパラメータ",
		},
	},
}

// DetectProtectedCategory deterministically identifies whether a finding falls
// into one of the five protected subject categories that cannot be removed by
// the conservative filter.
func DetectProtectedCategory(f finding.Finding) ProtectedCategory {
	haystack := strings.ToLower(f.Title + "\n" + f.Scenario)
	for _, m := range protectedCategoryMatchers {
		for _, phrase := range m.phrases {
			if strings.Contains(haystack, phrase) {
				return m.category
			}
		}
	}
	return ProtectedNone
}

// ApplyConservativeFilterDecision applies a parsed filter decision with hard
// code-level enforcement of:
//  1. protected-subject veto runs BEFORE any removal check (all 5 categories),
//  2. both bug/security and investigate findings are evaluated against the
//     three-ground removal bar (Ground A, Ground B, Ground C),
//  3. repo-grounded contradictions hard-block external-dependency removal and
//     downgrade grounds, and pre-existing downgrade requires untouched lines.
func ApplyConservativeFilterDecision(findings []finding.Finding, decision ConservativeFilterDecision) ([]finding.Finding, ConservativeFilterReport) {
	return applyConservativeFilterDecisionWithContext(findings, decision, nil, nil, true, nil)
}

type filterDiffCoverage struct {
	fullCovered map[string]bool
	truncated   map[string]bool
}

func (c *filterDiffCoverage) hasFullDiffFor(f finding.Finding) bool {
	if c == nil {
		return false
	}
	norm := normalizeEvidencePath(f.Path)
	if norm == "" {
		return false
	}
	return c.fullCovered[norm] && !c.truncated[norm]
}

func applyConservativeFilterDecisionWithContext(
	findings []finding.Finding,
	decision ConservativeFilterDecision,
	input *source.ReviewInput,
	evidence *EvidenceVerificationReport,
	fullInL2 bool,
	coverage *filterDiffCoverage,
) ([]finding.Finding, ConservativeFilterReport) {
	report := ConservativeFilterReport{
		Enabled: true,
	}
	var diffIdx *diffEvidenceIndex
	requestedRemove := make(map[string]bool, len(decision.CommentIDs))
	for _, id := range decision.CommentIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			requestedRemove[trimmed] = true
		}
	}
	requestedDowngrade := make(map[string]bool, len(decision.DowngradeToInvestigate))
	for _, id := range decision.DowngradeToInvestigate {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			requestedDowngrade[trimmed] = true
		}
	}
	analysisByID := make(map[string]FilterAnalysisEntry, len(decision.Analysis))
	for _, entry := range decision.Analysis {
		id := strings.TrimSpace(entry.ID)
		if id != "" {
			analysisByID[id] = entry
		}
	}

	kept := make([]finding.Finding, 0, len(findings))
	for _, f := range findings {
		report.EvaluatedCount++
		entry, hasEntry := analysisByID[f.ID]
		ground := normalizeRemovalGround(entry.Ground)
		reasoning := strings.TrimSpace(entry.Reasoning)

		// Step 1: Protected-subject veto against removal applied BEFORE correctness check.
		protected := DetectProtectedCategory(f)
		if protected == ProtectedNone && hasEntry {
			protected = normalizeProtectedCategory(entry.ProtectedCategory)
		}
		if protected != ProtectedNone && requestedRemove[f.ID] {
			report.Vetoed = append(report.Vetoed, FilteredFindingRecord{
				ID:                f.ID,
				ProtectedCategory: protected,
				Reasoning:         reasoning,
			})
			kept = append(kept, f)
			continue
		}

		// Step 2: Downgrade bug/security -> investigate (non-destructive; no-op if already investigate).
		if f.Kind != finding.KindInvestigate && requestedDowngrade[f.ID] && !requestedRemove[f.ID] && hasEntry {
			if isDowngradeGround(ground) && reasoning != "" {
				if ground == GroundPreExistingUntouched && input != nil && (input.Diff != nil || input.Anchor != nil) {
					if diffIdx == nil {
						idx := buildDiffEvidenceIndex(input)
						diffIdx = &idx
					}
					if findingTouchesDiffHunk(f, input, *diffIdx) {
						kept = append(kept, f)
						continue
					}
				}
				if ground == GroundUnverifiedDependencyOrAsset && externalDepActionBlocked(f, ground, entry, evidence) {
					kept = append(kept, f)
					continue
				}
				f.Kind = finding.KindInvestigate
				report.Downgraded = append(report.Downgraded, FilteredFindingRecord{
					ID:                f.ID,
					Ground:            ground,
					ProtectedCategory: protected,
					Reasoning:         reasoning,
				})
				kept = append(kept, f)
				continue
			}
			kept = append(kept, f)
			continue
		}

		// Step 3: Three-ground removal bar (Ground A, B, or C only, never protected).
		// Applies to bug, security, AND investigate findings so pure external-dep/binary
		// speculation or literally contradicted claims cannot survive as investigate noise.
		if protected != ProtectedNone || !requestedRemove[f.ID] || !hasEntry {
			kept = append(kept, f)
			continue
		}
		if !isRemovalGround(ground) || reasoning == "" {
			kept = append(kept, f)
			continue
		}
		// Missing text only proves absence when the complete file diff was shown.
		if ground == GroundAbsentFromDiff && !fullInL2 && !coverage.hasFullDiffFor(f) {
			kept = append(kept, f)
			continue
		}
		// Hard repo-internal guard for Ground C: forbid removing a finding as
		// external-dependency/binary speculation when its triggering path and
		// contradiction exist inside the repository or no external-dep/asset signal exists.
		if ground == GroundSpeculativeExternalDepOrAsset && externalDepActionBlocked(f, ground, entry, evidence) {
			kept = append(kept, f)
			continue
		}
		report.Removed = append(report.Removed, FilteredFindingRecord{
			ID:        f.ID,
			Ground:    ground,
			Reasoning: reasoning,
		})
	}
	report.KeptCount = len(kept)
	return kept, report
}

// BuildConservativeFilterTask renders the task-level prompt for the opt-in
// conservative secondary filter without touching L0-L2.
func BuildConservativeFilterTask(findings []finding.Finding, evidence *EvidenceVerificationReport, language string) string {
	return BuildConservativeFilterTaskWithDiff(findings, evidence, nil, true, language)
}

// BuildConservativeFilterTaskWithDiff renders the filter task prompt and, when
// L2 omitted the full diff (!fullInL2), embeds numbered diffs for the files
// referenced by candidate findings so Ground A/B checks have the subject diff.
func BuildConservativeFilterTaskWithDiff(findings []finding.Finding, evidence *EvidenceVerificationReport, input *source.ReviewInput, fullInL2 bool, language string) string {
	task, _ := buildConservativeFilterTaskWithCoverage(findings, evidence, input, CommonPrompts{FullDiff: fullInL2}, language)
	return task
}

func buildConservativeFilterTaskWithCoverage(findings []finding.Finding, evidence *EvidenceVerificationReport, input *source.ReviewInput, common CommonPrompts, language string) (string, *filterDiffCoverage) {
	return buildConservativeFilterTaskWithHistory(findings, evidence, input, common, language, false, nil)
}

func buildConservativeFilterTaskWithHistory(findings []finding.Finding, evidence *EvidenceVerificationReport, input *source.ReviewInput, common CommonPrompts, language string, hasHistory bool, historyCoveredDiffs map[string]bool) (string, *filterDiffCoverage) {
	var b strings.Builder
	b.WriteString("# Next task: conservative secondary verification filter\n\n")
	if hasHistory {
		b.WriteString("You are reviewing deduplicated findings (`bug`, `security`, and `investigate`) before publication. Use only the evidence in this message, the visible diff, and the survey context above. Tools are disabled; do not call any tools. If a fact is missing, keep the finding unless one of the rules below applies.\n\n")
	} else {
		b.WriteString("You are reviewing deduplicated findings (`bug`, `security`, and `investigate`) before publication. Use only the evidence in this message and the visible diff. Tools are disabled; do not call any tools. If a fact is missing, keep the finding unless one of the rules below applies.\n\n")
	}
	b.WriteString("## Asymmetric loss rule\n\n")
	b.WriteString("Dropping a real bug is far worse than keeping a borderline finding. Your default decision for every finding is KEEP. Remove a finding ONLY when you can prove beyond reasonable doubt that it meets one of the three exhaustive removal grounds below.\n\n")
	b.WriteString("## Step 1: Protected-subject removal veto (apply BEFORE checking removal)\n\n")
	b.WriteString("Before evaluating removal, classify `protected_category`. If a finding concerns any of the following five protected subjects, set `protected_category` accordingly and NEVER place its ID in `comment_ids` (never delete it):\n")
	b.WriteString("1. `memory_safety` (use-after-free, double-free, out-of-bounds, nil/null dereference, memory/resource leak, uninitialized memory)\n")
	b.WriteString("2. `concurrency` (data race, race condition, deadlock, lock ordering, atomicity, concurrent map access, goroutine leak)\n")
	b.WriteString("3. `declarations_linkage` (declarations, linkage, symbol/ABI/signature/interface/header/visibility breaks)\n")
	b.WriteString("4. `behavioral_compat` (behavioral or backward-compatibility breaks, API/wire/protocol/schema/serialization compatibility)\n")
	b.WriteString("5. `unused_params` (unused, ignored, or shadowed parameters/arguments)\n\n")
	b.WriteString("## Step 2: Check for repository-grounded contradiction (`repo_grounded_contradiction`)\n\n")
	b.WriteString("Before selecting any external-dependency removal or downgrade ground, determine `repo_grounded_contradiction`:\n")
	b.WriteString("- Set `repo_grounded_contradiction: true` when the finding's triggering path and contradiction/defect exist inside inspected repository source, diff, or tests (for example, an internal regex/validation bug, sibling implementation or migration mismatch, CLI argument parsing bug, state/control-flow bug, WAL/checkpoint logic bug, or test-versus-code contradiction) — even if the scenario also mentions an external dependency or host as secondary context.\n")
	b.WriteString("- When `repo_grounded_contradiction` is `true`, you MUST NOT remove it via `ground_c_unverified_external_speculation` and MUST NOT downgrade it via `downgrade_unverified_dependency_or_asset`.\n")
	b.WriteString("- Set `repo_grounded_contradiction: false` when no repo-internal contradiction is shown and the claim depends solely on guessing an unseen external dependency contract or unreadable binary/generated asset.\n\n")
	b.WriteString("## Step 3: Exhaustive three-ground removal bar (`comment_ids`)\n\n")
	b.WriteString("Only when `protected_category` is `none` may you remove a finding (whether `bug`, `security`, or `investigate`) via `comment_ids`, and ONLY on one of three grounds:\n")
	b.WriteString("- `ground_a_absent_from_diff`: the cited code, symbol, or line does not exist in the subject diff at all.\n")
	b.WriteString("- `ground_b_literal_contradiction`: a literal line visible in the subject diff directly contradicts the finding's factual claim in a single step with zero speculation.\n")
	b.WriteString("- `ground_c_unverified_external_speculation`: `repo_grounded_contradiction` is `false` AND the claim's ONLY basis is guessing an unseen third-party dependency's API signature, return type, exception, runtime behavior, or an unreadable binary/generated asset, with ZERO repo-internal contradiction. Remove pure external speculation instead of parking it in `investigate`; keep legitimate repo-grounded `investigate` items.\n\n")
	b.WriteString("## Step 4: Downgrade `bug`/`security` to `investigate` (`downgrade_to_investigate`)\n\n")
	b.WriteString("For `bug`/`security` findings that are NOT removed, downgrade to `investigate` via `downgrade_to_investigate` ONLY on one of two grounds:\n")
	b.WriteString("- `downgrade_unverified_dependency_or_asset`: ONLY when `repo_grounded_contradiction` is `false` AND the finding is NOT pure external speculation (if it is pure external speculation, remove it via `ground_c_unverified_external_speculation` instead), yet confirming the `bug`/`security` claim still depends on unverified external dependency or asset behavior.\n")
	b.WriteString("- `downgrade_pre_existing_untouched`: the finding complains solely about a pre-existing issue in code untouched by the diff (not introduced, exposed, or regressed by the diff).\n")
	b.WriteString("Do NOT remove or downgrade a finding for low impact, style, or assumed intent, and never remove or downgrade verified repo-internal bugs.\n\n")
	var cov *filterDiffCoverage
	if !common.FullDiff {
		var excerpt string
		budget := fullDiffCap
		if common.DiffBudget > 0 {
			budget = min(budget, common.DiffBudget)
		}
		excerpt, cov = renderCandidateSubjectDiffWithHistory(findings, input, common.FoldedFiles, historyCoveredDiffs, budget)
		if excerpt != "" {
			b.WriteString("## Subject diff for candidate findings (partial excerpt)\n\n")
			b.WriteString("Use these excerpts together with the visible diff above. Do NOT use `ground_a_absent_from_diff` for any file whose diff is omitted or truncated.\n\n")
			b.WriteString(excerpt)
			b.WriteString("\n\n")
		} else {
			b.WriteString("Note: The full PR diff is not shown here. Do NOT use `ground_a_absent_from_diff` when a file's subject diff is unavailable.\n\n")
		}
	}
	if summary := FormatUnverifiedEvidenceSummary(evidence); summary != "" {
		b.WriteString("## Deterministic citation check signals\n\n")
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	b.WriteString("## Candidate findings to evaluate\n\n")
	for _, f := range findings {
		fmt.Fprintf(&b, "### %s\n[%s/%s] %s:%d-%d\nTitle: %s\nScenario: %s\n", f.ID, f.Kind, f.Severity, f.Path, f.StartLine, f.EndLine, f.Title, f.Scenario)
		for _, ref := range f.Evidence {
			fmt.Fprintf(&b, "Evidence: %s:%d-%d %s\n", ref.Path, ref.StartLine, ref.EndLine, ref.Note)
		}
		b.WriteByte('\n')
	}
	b.WriteString("## Output format\n\nWrite `reasoning` in English. Always emit `analysis` BEFORE `comment_ids` and `downgrade_to_investigate` so you evaluate protected subjects, repo-grounded contradictions, and grounds before selecting action IDs. Reply without calling any tool, with JSON in this exact format and nothing else:\n\n")
	b.WriteString("```json\n")
	b.WriteString(`{
  "analysis": [
    {
      "id": "finding-id",
      "protected_category": "none | memory_safety | concurrency | declarations_linkage | behavioral_compat | unused_params",
      "repo_grounded_contradiction": true,
      "ground": "keep | ground_a_absent_from_diff | ground_b_literal_contradiction | ground_c_unverified_external_speculation | downgrade_unverified_dependency_or_asset | downgrade_pre_existing_untouched",
      "reasoning": "one concise sentence"
    }
  ],
  "comment_ids": ["id-to-remove-only-when-ground-a-b-or-c-and-not-protected"],
  "downgrade_to_investigate": ["id-to-downgrade-only-when-downgrade-ground"]
}`)
	b.WriteString("\n```\n")
	return b.String(), cov
}

func trimDiffFileToBudget(f *diff.File, targetLines map[int]bool, budget int) (string, bool) {
	if f == nil || budget <= 0 {
		return "", false
	}
	offsets := f.NumberedOffsets()
	if size := offsets[len(offsets)-1]; size <= budget {
		var out strings.Builder
		out.Grow(size)
		diff.AppendNumberedFile(&out, f, nil)
		return out.String(), false
	}
	const marker = "\n[file diff truncated to fit filter budget]"
	remaining := budget - len(marker) - offsets[0]
	if remaining <= 0 || len(offsets) == 1 {
		return "", true
	}
	// Prioritize hunks overlapping candidate findings' lines, then fit remaining hunks.
	var primary, secondary []int
	for i, h := range f.Hunks {
		if h == nil {
			continue
		}
		overlaps := false
		for _, l := range h.Lines {
			if (l.Kind == diff.LineContext || l.Kind == diff.LineAdded) && targetLines[l.HeadLine] {
				overlaps = true
				break
			}
		}
		if overlaps {
			primary = append(primary, i)
		} else {
			secondary = append(secondary, i)
		}
	}
	ordered := append(primary, secondary...)
	selected := ordered[:0]
	for _, i := range ordered {
		size := offsets[i+1] - offsets[i]
		if size <= remaining {
			selected = append(selected, i)
			remaining -= size
		}
	}
	if len(selected) == 0 {
		return "", true
	}
	var out strings.Builder
	out.Grow(budget - remaining)
	diff.AppendNumberedFile(&out, f, selected)
	out.WriteString(marker)
	return out.String(), true
}

func renderCandidateSubjectDiff(findings []finding.Finding, input *source.ReviewInput, folded map[string]bool, budget int) (string, *filterDiffCoverage) {
	return renderCandidateSubjectDiffWithHistory(findings, input, folded, nil, budget)
}

func renderCandidateSubjectDiffWithHistory(findings []finding.Finding, input *source.ReviewInput, folded, historyCovered map[string]bool, budget int) (string, *filterDiffCoverage) {
	cov := &filterDiffCoverage{
		fullCovered: map[string]bool{},
		truncated:   map[string]bool{},
	}
	if input == nil || input.Diff == nil || budget <= 0 {
		return "", cov
	}
	wanted := map[string]bool{}
	targetLines := map[string]map[int]bool{}
	addLines := func(path string, start, end int) {
		norm := normalizeEvidencePath(path)
		if norm == "" {
			return
		}
		wanted[norm] = true
		if targetLines[norm] == nil {
			targetLines[norm] = map[int]bool{}
		}
		if start > 0 && end >= start && end-start <= 200 {
			for ln := start; ln <= end; ln++ {
				targetLines[norm][ln] = true
			}
		}
	}
	for _, f := range findings {
		addLines(f.Path, f.StartLine, f.EndLine)
		for _, ref := range f.Evidence {
			addLines(ref.Path, ref.StartLine, ref.EndLine)
		}
	}
	if len(wanted) == 0 {
		return "", cov
	}
	var selected []*diff.File
	for _, f := range input.Diff.Reviewed() {
		if f != nil && wanted[normalizeEvidencePath(f.Path)] {
			norm := normalizeEvidencePath(f.Path)
			// When L2 is partially folded the remaining files are already
			// present verbatim. Also skip files whose complete diff was
			// already delivered verbatim in the inherited survey history.
			if (len(folded) > 0 && !folded[f.Path]) || historyCovered[norm] {
				cov.fullCovered[norm] = true
				continue
			}
			selected = append(selected, f)
		}
	}
	if len(selected) == 0 {
		return "", cov
	}
	var out strings.Builder
	omittedAny := false
	for _, f := range selected {
		norm := normalizeEvidencePath(f.Path)
		remaining := budget - out.Len()
		if out.Len() > 0 {
			remaining-- // newline separator
		}
		if remaining <= 0 {
			cov.truncated[norm] = true
			omittedAny = true
			continue
		}
		chunk, truncated := trimDiffFileToBudget(f, targetLines[norm], remaining)
		if chunk == "" {
			cov.truncated[norm] = true
			omittedAny = true
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(chunk)
		if truncated {
			cov.truncated[norm] = true
			omittedAny = true
		} else {
			cov.fullCovered[norm] = true
		}
	}
	const omitted = "\n[some candidate diffs were truncated or omitted due to size limit]"
	if omittedAny && out.Len() > 0 && out.Len()+len(omitted) <= budget {
		out.WriteString(omitted)
	}
	return strings.TrimSpace(out.String()), cov
}

func decodeConservativeFilterDecision(raw json.RawMessage) (ConservativeFilterDecision, error) {
	var d ConservativeFilterDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return ConservativeFilterDecision{}, err
	}
	return d, nil
}

func isCancelOrTimeoutError(ctx context.Context, err error) bool {
	if err == nil {
		return ctx.Err() != nil
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrReviewTimeout) || ctx.Err() != nil
}

// historyCoveredDiffFiles finds changed files whose complete numbered diff was
// already delivered verbatim by read_diff inside an inherited survey history.
func historyCoveredDiffFiles(history []llm.Message) map[string]bool {
	if len(history) <= 1 {
		return nil
	}
	callsByID := map[string]*llm.ToolUse{}
	var covered map[string]bool
	for _, msg := range history[1:] {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && p.ToolUse.ID != "" && p.ToolUse.Name == "read_diff" {
					callsByID[p.ToolUse.ID] = p.ToolUse
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				if _, ok := callsByID[p.ToolResult.ToolUseID]; !ok {
					continue
				}
				content := p.ToolResult.Content
				if strings.Contains(content, "[output truncated]") ||
					strings.Contains(content, "[compacted]") ||
					strings.Contains(content, "[read_result id=") ||
					strings.Contains(content, "[diff truncated") ||
					strings.Contains(content, "...[truncated to fit context window for final summary]") ||
					strings.TrimSpace(content) == "[omitted]" {
					continue
				}
				for line := range strings.Lines(content) {
					trimmed := strings.TrimSpace(line)
					if !strings.HasPrefix(trimmed, "=== ") || !strings.HasSuffix(trimmed, ") ===") {
						continue
					}
					inner := strings.TrimSuffix(strings.TrimPrefix(trimmed, "=== "), ") ===")
					if idx := strings.LastIndex(inner, " ("); idx > 0 {
						meta := inner[idx+2:]
						if strings.HasPrefix(meta, "excluded:") || !strings.Contains(meta, ", +") {
							continue
						}
						if norm := normalizeEvidencePath(inner[:idx]); norm != "" {
							if covered == nil {
								covered = map[string]bool{}
							}
							covered[norm] = true
						}
					}
				}
			}
		}
	}
	return covered
}

func findingHasUnverifiedRefs(findingID string, evidence *EvidenceVerificationReport) bool {
	if evidence == nil || findingID == "" || evidence.UnverifiedRefs == 0 {
		return false
	}
	for _, fc := range evidence.Findings {
		if fc.FindingID == findingID {
			return fc.UnverifiedRefs > 0
		}
	}
	return false
}

// canShortCircuitConservativeFilter reports whether every candidate finding is
// deterministically immune to both removal and downgrade so invoking the
// secondary filter LLM cannot alter the output.
func canShortCircuitConservativeFilter(findings []finding.Finding, input *source.ReviewInput, evidence *EvidenceVerificationReport) bool {
	if len(findings) == 0 {
		return false
	}
	var diffIdx *diffEvidenceIndex
	hasDiff := input != nil && (input.Diff != nil || input.Anchor != nil)
	for _, f := range findings {
		// Only deterministically protected findings have an unconditional
		// removal veto covering Grounds A, B, and C.
		if DetectProtectedCategory(f) == ProtectedNone {
			return false
		}
		if findingHasUnverifiedRefs(f.ID, evidence) {
			return false
		}
		if f.Kind == finding.KindInvestigate {
			continue
		}
		// Non-investigate protected findings can still be downgraded unless
		// both downgrade grounds are deterministically blocked.
		if !hasDiff {
			return false
		}
		if diffIdx == nil {
			idx := buildDiffEvidenceIndex(input)
			diffIdx = &idx
		}
		if !findingTouchesDiffHunk(f, input, *diffIdx) {
			return false
		}
		if !externalDepActionBlocked(f, GroundUnverifiedDependencyOrAsset, FilterAnalysisEntry{}, evidence) {
			return false
		}
	}
	return true
}

func runConservativeFilter(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	toolset []agent.Tool,
	findings []finding.Finding,
	evidence *EvidenceVerificationReport,
	historyFor func(Endpoint) []llm.Message,
	historyStage reviewStage,
	artifacts *Artifacts,
	addUsage func(string, llm.Usage),
) ([]finding.Finding, ConservativeFilterReport, *AgentReport, error) {
	if !opts.Experiments.ConservativeFilter {
		return findings, ConservativeFilterReport{Enabled: false, KeptCount: len(findings)}, nil, nil
	}
	eligibleCount := len(findings)
	if eligibleCount == 0 {
		return findings, ConservativeFilterReport{
			Enabled:        true,
			EvaluatedCount: 0,
			KeptCount:      0,
		}, nil, nil
	}
	if canShortCircuitConservativeFilter(findings, opts.Input, evidence) {
		return findings, ConservativeFilterReport{
			Enabled:        true,
			ShortCircuited: true,
			EvaluatedCount: eligibleCount,
			KeptCount:      len(findings),
		}, nil, nil
	}

	report := AgentReport{Name: "conservative-filter", Kind: "filter"}
	liveWorker := opts.Live.StartWorker(opts.AttemptID, opts.PR, report.Name, report.Kind, "", opts.checkpointEndpoint())
	obs := opts.metrics.AgentObserver(AgentMeta{
		Name: "conservative-filter",
		Kind: "filter",
	})
	failOpen := func(err error) ([]finding.Finding, ConservativeFilterReport, *AgentReport, error) {
		liveWorker.Finish(err)
		report.fail(err)
		var retErr error
		if isCancelOrTimeoutError(ctx, err) {
			retErr = err
		}
		return findings, ConservativeFilterReport{
			Enabled:        true,
			EvaluatedCount: eligibleCount,
			KeptCount:      len(findings),
			Error:          report.Error,
		}, &report, retErr
	}

	if trippedErr := opts.passTracker.trippedError(opts.checkpointEndpoint()); trippedErr != nil {
		return failOpen(trippedErr)
	}
	logger, err := artifacts.Logger("conservative-filter")
	if err != nil {
		return failOpen(err)
	}
	slotStart := time.Now()
	// Pin conservative-filter to the warm home endpoint without overflow spill
	// and with critical priority so this single-turn call hits the hot prefix.
	slot, err := acquireAgentSlot(ctx, opts, nil, "conservative-filter", priorityCritical, false)
	obs.RecordQueueWait(time.Since(slotStart))
	if err != nil {
		return failOpen(timeoutError(ctx, err, opts.Timeout))
	}
	defer slot.release()
	if trippedErr := opts.passTracker.trippedError(slot.Name); trippedErr != nil {
		return failOpen(slot.wrap(trippedErr))
	}
	liveWorker.SlotAcquired(slot.Name, slot.spilled)
	slot.report(&report)
	baseEffort := opts.filterEffort(slot)
	var history []llm.Message
	if historyFor != nil {
		history = historyFor(slot.Endpoint)
	}
	filterEffort := baseEffort
	if len(history) > 0 {
		filterEffort = opts.filterEffortForHistory(slot, historyStage)
	}
	obs.SetModel(slotMetricsModel(slot), filterEffort, slot.spilled)

	cfg := agent.RunConfig{
		Model:           slot.Model,
		CheckpointModel: slot.Name,
		Effort:          filterEffort,
		SessionID:       opts.sessionID,
		System:          common.System,
		Tools:           toolset,
		ToolChoice:      llm.ToolChoiceNone,
		Finish:          jsonFinish(conservativeFilterSchema(), logger),
		MaxTurns:        3,
		ContextWindow:   slot.ContextWindow,
		ToolOutputCap:   reviewToolOutputCap,
		TurnOutputCap:   reviewTurnOutputCap,
		IdleTimeout:     slot.IdleTimeout,
		TurnTimeout:     opts.TurnTimeout,
		// Omit CanFailover: conservative-filter is fail-open and never triggers
		// runner failover, so it should keep its single retry on pre-headers idle.
		Logger:   logger,
		Observer: agentObserverInterface(obs),
		OnLiveEvent: func(ev agent.LiveEvent) {
			if ev.Kind == agent.LiveEventTurnDone {
				opts.passTracker.recordSuccess(slot.Name)
			}
			liveWorker.OnAgentEvent(ev)
		},
	}
	var initial []llm.Part
	var cov *filterDiffCoverage
	var histInitial []llm.Part
	var histCov *filterDiffCoverage
	if len(history) > 0 {
		coveredInHistory := historyCoveredDiffFiles(history)
		task, hCov := buildConservativeFilterTaskWithHistory(findings, evidence, opts.Input, common, opts.Language, true, coveredInHistory)
		histInitial = []llm.Part{{Kind: llm.PartText, Text: task}}
		histCov = hCov
		if filterPromptFits(slot.Client, cfg, append(slices.Clip(history), llm.Message{Role: "user", Parts: histInitial})) {
			cfg.History = history
			initial = histInitial
			cov = histCov
		}
	}
	if len(initial) == 0 {
		task, fCov := buildConservativeFilterTaskWithHistory(findings, evidence, opts.Input, common, opts.Language, false, nil)
		freshInitial := initialParts(common, task)
		// When a protocol's thinking budget overflows a tight context window,
		// try stepped-down effort on inherited history first, then fall back
		// to the standalone no-history prompt at baseEffort or lower.
		var histFallbacks []string
		if len(histInitial) > 0 {
			if low := effectiveFilterEffort(cfg.Effort); low != cfg.Effort {
				histFallbacks = append(histFallbacks, low)
			}
			if cfg.Effort != "" && !slices.Contains(histFallbacks, "") {
				histFallbacks = append(histFallbacks, "")
			}
		}
		fitted := false
		for _, eff := range histFallbacks {
			cand := cfg
			cand.Effort = eff
			if filterPromptFits(slot.Client, cand, append(slices.Clip(history), llm.Message{Role: "user", Parts: histInitial})) {
				cfg.Effort = eff
				cfg.History = history
				initial = histInitial
				cov = histCov
				fitted = true
				break
			}
		}
		if !fitted {
			cfg.Effort = baseEffort
			if filterPromptFits(slot.Client, cfg, []llm.Message{{Role: "user", Parts: freshInitial}}) {
				initial = freshInitial
				cov = fCov
			} else {
				var freshFallbacks []string
				if low := effectiveFilterEffort(cfg.Effort); low != cfg.Effort {
					freshFallbacks = append(freshFallbacks, low)
				}
				if cfg.Effort != "" && !slices.Contains(freshFallbacks, "") {
					freshFallbacks = append(freshFallbacks, "")
				}
				for _, eff := range freshFallbacks {
					cand := cfg
					cand.Effort = eff
					if filterPromptFits(slot.Client, cand, []llm.Message{{Role: "user", Parts: freshInitial}}) {
						cfg.Effort = eff
						initial = freshInitial
						cov = fCov
						fitted = true
						break
					}
				}
				if !fitted {
					if len(freshFallbacks) > 0 {
						cfg.Effort = freshFallbacks[len(freshFallbacks)-1]
					}
					initial = freshInitial
					cov = fCov
				}
			}
		}
	}
	cfg.PreferStableToolChoice = len(cfg.History) > 0 && len(cfg.Tools) > 0
	obs.SetModel(slotMetricsModel(slot), cfg.Effort, slot.spilled)
	activeStart := time.Now()
	res, err := runAgent(context.WithValue(ctx, softRoleKey{}, "conservative-filter"), slot.Client, cfg, initial)
	obs.RecordTiming(activeStart, time.Now())
	report.Stats = res.Stats
	addUsage("conservative-filter", res.Usage)
	if err != nil {
		// Record hard endpoint failures (auth, not-found, quota, long 429) so
		// concurrent mandatory workers stop burning calls on a dead endpoint,
		// without letting optional-filter-local timeouts or transient hiccups
		// terminate a productive concurrent recheck.
		if isHardEndpointFailure(err) {
			opts.passTracker.recordFailure(slot.Name, "conservative-filter", err)
		}
		return failOpen(timeoutError(ctx, slot.wrap(err), opts.Timeout))
	}
	opts.passTracker.recordSuccess(slot.Name)
	decision, err := decodeConservativeFilterDecision(res.Raw)
	if err != nil {
		return failOpen(fmt.Errorf("conservative filter returned invalid JSON: %w", err))
	}
	filtered, filterReport := applyConservativeFilterDecisionWithContext(findings, decision, opts.Input, evidence, common.FullDiff, cov)
	report.Findings = len(filtered)
	liveWorker.Finish(nil)
	return filtered, filterReport, &report, nil
}
