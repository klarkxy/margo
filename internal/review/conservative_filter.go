package review

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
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

// RemovalGround identifies the exhaustive grounds under which the opt-in
// conservative secondary filter may remove a finding.
type RemovalGround string

const (
	GroundKeep                 RemovalGround = "keep"
	GroundAbsentFromDiff       RemovalGround = "ground_a_absent_from_diff"
	GroundLiteralContradiction RemovalGround = "ground_b_literal_contradiction"
)

// FilterAnalysisEntry records the filter's per-finding reasoning BEFORE
// committing final removal IDs.
type FilterAnalysisEntry struct {
	ID                string            `json:"id"`
	ProtectedCategory ProtectedCategory `json:"protected_category"`
	Ground            RemovalGround     `json:"ground"`
	Reasoning         string            `json:"reasoning"`
}

// ConservativeFilterDecision is the structured JSON reply returned by the
// conservative secondary filter. Note that analysis is ordered strictly before
// comment_ids so the model evaluates protected subjects and grounds before
// committing removal IDs.
type ConservativeFilterDecision struct {
	Analysis   []FilterAnalysisEntry `json:"analysis"`
	CommentIDs []string              `json:"comment_ids"`
}

// FilteredFindingRecord records a single removed or vetoed finding decision.
type FilteredFindingRecord struct {
	ID                string            `json:"id"`
	Ground            RemovalGround     `json:"ground,omitempty"`
	ProtectedCategory ProtectedCategory `json:"protected_category,omitempty"`
	Reasoning         string            `json:"reasoning,omitempty"`
}

// ConservativeFilterReport summarizes the outcome of the opt-in conservative filter.
type ConservativeFilterReport struct {
	Enabled            bool                    `json:"enabled"`
	EvaluatedCount     int                     `json:"evaluated_count"`
	KeptCount          int                     `json:"kept_count"`
	Removed            []FilteredFindingRecord `json:"removed,omitempty"`
	Vetoed             []FilteredFindingRecord `json:"vetoed,omitempty"`
	SkippedInvestigate []string                `json:"skipped_investigate,omitempty"`
	Error              string                  `json:"error,omitempty"`
}

// conservativeFilterSchema defines the JSON schema for the opt-in secondary
// filter. Load-bearing ordering: "analysis" strictly precedes "comment_ids" in
// both "required" and "properties".
func conservativeFilterSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["analysis", "comment_ids"],
  "properties": {
    "analysis": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["id", "protected_category", "ground", "reasoning"],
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
          "ground": {
            "enum": [
              "keep",
              "ground_a_absent_from_diff",
              "ground_b_literal_contradiction"
            ]
          },
          "reasoning": { "type": "string" }
        }
      }
    },
    "comment_ids": {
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
	default:
		return GroundKeep
	}
}

var protectedCategoryMatchers = []struct {
	category ProtectedCategory
	phrases  []string
}{
	{
		category: ProtectedMemorySafety,
		phrases: []string{
			"use-after-free", "use after free",
			"double-free", "double free",
			"buffer overflow", "heap overflow", "stack overflow",
			"out-of-bounds", "out of bounds",
			"dangling pointer", "memory leak", "memory corruption",
			"nil pointer dereference", "null pointer dereference", "null dereference",
			"uninitialized memory", "memory safety",
		},
	},
	{
		category: ProtectedConcurrency,
		phrases: []string{
			"data race", "race condition", "deadlock", "livelock",
			"lock order", "lock ordering", "goroutine leak",
			"concurrent map", "thread safety", "thread-safe",
			"atomic race", "non-atomic", "mutex deadlock",
		},
	},
	{
		category: ProtectedDeclarationsLinkage,
		phrases: []string{
			"undefined symbol", "duplicate symbol", "linkage error", "linkage mismatch",
			"abi break", "abi mismatch", "declaration mismatch", "signature mismatch",
			"interface mismatch", "missing declaration", "symbol visibility",
		},
	},
	{
		category: ProtectedBehavioralCompat,
		phrases: []string{
			"backward compat", "backwards compat", "compatibility break",
			"breaking change", "breaking api", "wire format",
			"protocol compat", "schema compat", "serialization compat",
			"behavioral change", "behavior change", "behavioural change",
		},
	},
	{
		category: ProtectedUnusedParams,
		phrases: []string{
			"unused parameter", "unused param", "ignored parameter", "ignored param",
			"unused argument", "ignored argument", "shadowed parameter",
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
//  1. investigate findings are always untouched,
//  2. protected-subject veto runs BEFORE any correctness/removal check,
//  3. removal requires an explicit Ground A or Ground B entry with reasoning.
func ApplyConservativeFilterDecision(findings []finding.Finding, decision ConservativeFilterDecision) ([]finding.Finding, ConservativeFilterReport) {
	report := ConservativeFilterReport{
		Enabled: true,
	}
	requestedRemove := make(map[string]bool, len(decision.CommentIDs))
	for _, id := range decision.CommentIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			requestedRemove[trimmed] = true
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
		if f.Kind == finding.KindInvestigate {
			report.SkippedInvestigate = append(report.SkippedInvestigate, f.ID)
			kept = append(kept, f)
			continue
		}
		report.EvaluatedCount++
		entry, hasEntry := analysisByID[f.ID]

		// Step 1: Protected-subject veto applied BEFORE correctness check.
		protected := DetectProtectedCategory(f)
		if protected == ProtectedNone && hasEntry {
			protected = normalizeProtectedCategory(entry.ProtectedCategory)
		}
		if protected != ProtectedNone {
			if requestedRemove[f.ID] {
				report.Vetoed = append(report.Vetoed, FilteredFindingRecord{
					ID:                f.ID,
					ProtectedCategory: protected,
					Reasoning:         strings.TrimSpace(entry.Reasoning),
				})
			}
			kept = append(kept, f)
			continue
		}

		// Step 2: 2-ground removal bar (Ground A or Ground B only).
		if !requestedRemove[f.ID] || !hasEntry {
			kept = append(kept, f)
			continue
		}
		ground := normalizeRemovalGround(entry.Ground)
		reasoning := strings.TrimSpace(entry.Reasoning)
		if (ground != GroundAbsentFromDiff && ground != GroundLiteralContradiction) || reasoning == "" {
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
	var b strings.Builder
	b.WriteString("# Next task: conservative secondary verification filter\n\n")
	b.WriteString("You are reviewing deduplicated bug/security findings before publication.\n\n")
	b.WriteString("## Asymmetric loss rule\n\n")
	b.WriteString("Dropping a real bug is far worse than keeping a borderline finding. Your default decision for every finding is KEEP. Remove a finding ONLY when you can prove beyond reasonable doubt that it meets one of the two exhaustive removal grounds below.\n\n")
	b.WriteString("## Step 1: Protected-subject veto (apply BEFORE checking correctness)\n\n")
	b.WriteString("Before evaluating whether a finding is right or wrong, classify `protected_category`. If a finding concerns any of the following five protected subjects, set `protected_category` accordingly, set `ground` to `keep`, and NEVER place its ID in `comment_ids`:\n")
	b.WriteString("1. `memory_safety` (use-after-free, double-free, out-of-bounds, nil/null dereference, memory/resource leak, uninitialized memory)\n")
	b.WriteString("2. `concurrency` (data race, race condition, deadlock, lock ordering, atomicity, concurrent map access, goroutine leak)\n")
	b.WriteString("3. `declarations_linkage` (declarations, linkage, symbol/ABI/signature/interface/header/visibility breaks)\n")
	b.WriteString("4. `behavioral_compat` (behavioral or backward-compatibility breaks, API/wire/protocol/schema/serialization compatibility)\n")
	b.WriteString("5. `unused_params` (unused, ignored, or shadowed parameters/arguments)\n\n")
	b.WriteString("## Step 2: Exhaustive two-ground removal bar\n\n")
	b.WriteString("Only when `protected_category` is `none` may you consider removal, and ONLY on one of two grounds:\n")
	b.WriteString("- `ground_a_absent_from_diff`: the cited code, symbol, or line does not exist in the subject diff at all.\n")
	b.WriteString("- `ground_b_literal_contradiction`: a literal line visible in the subject diff directly contradicts the finding's factual claim in a single step with zero speculation.\n")
	b.WriteString("Do NOT remove a finding for low impact, style, speculation, or assumed intent.\n\n")
	if summary := FormatUnverifiedEvidenceSummary(evidence); summary != "" {
		b.WriteString("## Deterministic citation check signals\n\n")
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	b.WriteString("## Candidate findings to evaluate\n\n")
	for _, f := range findings {
		if f.Kind == finding.KindInvestigate {
			continue
		}
		fmt.Fprintf(&b, "### %s\n[%s/%s] %s:%d-%d\nTitle: %s\nScenario: %s\n", f.ID, f.Kind, f.Severity, f.Path, f.StartLine, f.EndLine, f.Title, f.Scenario)
		for _, ref := range f.Evidence {
			fmt.Fprintf(&b, "Evidence: %s:%d-%d %s\n", ref.Path, ref.StartLine, ref.EndLine, ref.Note)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "## Output format\n\nWrite `reasoning` in %s. Always emit `analysis` BEFORE `comment_ids` so you evaluate protected subjects and removal grounds before selecting IDs to remove. Reply without calling any tool, with JSON in this exact format and nothing else:\n\n", languageName(language))
	b.WriteString("```json\n")
	b.WriteString(`{
  "analysis": [
    {
      "id": "finding-id",
      "protected_category": "none | memory_safety | concurrency | declarations_linkage | behavioral_compat | unused_params",
      "ground": "keep | ground_a_absent_from_diff | ground_b_literal_contradiction",
      "reasoning": "one concise sentence"
    }
  ],
  "comment_ids": ["id-to-remove-only-when-ground-a-or-b-and-not-protected"]
}`)
	b.WriteString("\n```\n")
	return b.String()
}

func decodeConservativeFilterDecision(raw json.RawMessage) (ConservativeFilterDecision, error) {
	var d ConservativeFilterDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return ConservativeFilterDecision{}, err
	}
	return d, nil
}

func runConservativeFilter(
	ctx context.Context,
	opts Options,
	common CommonPrompts,
	toolset []agent.Tool,
	findings []finding.Finding,
	evidence *EvidenceVerificationReport,
	artifacts *Artifacts,
	addUsage func(string, llm.Usage),
) ([]finding.Finding, ConservativeFilterReport, *AgentReport) {
	if !opts.Experiments.ConservativeFilter {
		return findings, ConservativeFilterReport{Enabled: false, KeptCount: len(findings)}, nil
	}
	eligibleCount := 0
	var skipped []string
	for _, f := range findings {
		if f.Kind == finding.KindInvestigate {
			skipped = append(skipped, f.ID)
		} else {
			eligibleCount++
		}
	}
	if eligibleCount == 0 {
		return findings, ConservativeFilterReport{
			Enabled:            true,
			EvaluatedCount:     0,
			KeptCount:          len(findings),
			SkippedInvestigate: skipped,
		}, nil
	}

	report := AgentReport{Name: "conservative-filter", Kind: "filter"}
	failOpen := func(err error) ([]finding.Finding, ConservativeFilterReport, *AgentReport) {
		msg := llm.SanitizeErrorText(err.Error())
		report.Failed = true
		report.Stats.Failed = true
		markTimeoutStop(&report, err)
		report.Error = msg
		return findings, ConservativeFilterReport{
			Enabled:            true,
			EvaluatedCount:     eligibleCount,
			KeptCount:          len(findings),
			SkippedInvestigate: skipped,
			Error:              msg,
		}, &report
	}

	logger, err := artifacts.Logger("conservative-filter")
	if err != nil {
		return failOpen(err)
	}
	slot, err := acquireAgentSlot(ctx, opts, nil, "conservative-filter", priorityFanout, true)
	if err != nil {
		return failOpen(timeoutError(ctx, err, opts.Timeout))
	}
	defer slot.release()
	slot.report(&report)

	cfg := agent.RunConfig{
		Model:           slot.Model,
		CheckpointModel: slot.Name,
		Effort:          slot.Effort,
		SessionID:       opts.sessionID,
		System:          common.System,
		Tools:           toolset,
		ToolChoice:      llm.ToolChoiceNone,
		Finish:          jsonFinish(conservativeFilterSchema(), logger),
		MaxTurns:        3,
		ContextWindow:   slot.ContextWindow,
		IdleTimeout:     slot.IdleTimeout,
		Logger:          logger,
	}
	task := BuildConservativeFilterTask(findings, evidence, opts.Language)
	res, err := runAgent(ctx, slot.Client, cfg, initialParts(common, task))
	report.Stats = res.Stats
	addUsage("conservative-filter", res.Usage)
	if err != nil {
		return failOpen(timeoutError(ctx, slot.wrap(err), opts.Timeout))
	}
	decision, err := decodeConservativeFilterDecision(res.Raw)
	if err != nil {
		return failOpen(fmt.Errorf("conservative filter returned invalid JSON: %w", err))
	}
	filtered, filterReport := ApplyConservativeFilterDecision(findings, decision)
	report.Findings = len(filtered)
	return filtered, filterReport, &report
}
