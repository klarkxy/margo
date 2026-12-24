package review

import (
	"encoding/json"
	pathpkg "path"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

const (
	handoffSlimSurveyTokens   = 90_000
	handoffSlimFanoutTokens   = 250_000
	handoffTargetMaxTokens    = 90_000
	handoffMinPlannerHitRate  = 0.50
	handoffMaxPlannerDuration = 90 * time.Second
)

// isPlannerCacheWarm estimates whether the home endpoint's KV cache is still
// hot after Planner finishes. When upstream omits usage (e.g. unit-test mocks),
// it conservatively treats the cache as warm unless Planner failed or was slow.
func isPlannerCacheWarm(usage llm.Usage, duration time.Duration, plannerFallback bool) bool {
	if plannerFallback {
		return false
	}
	if duration > handoffMaxPlannerDuration {
		return false
	}
	prompt := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
	if prompt <= 0 {
		return true
	}
	return usage.CacheHitRate() >= handoffMinPlannerHitRate
}

// shouldSlimSurveyHistory decides whether downstream workers (directions /
// recheck) should receive a zero-LLM deterministically slimmed Survey handoff
// instead of the full raw Survey transcript.
func shouldSlimSurveyHistory(opts Options, survey agent.Result, ep Endpoint, workerCount int, plannerWarm bool) bool {
	if strings.TrimSpace(survey.Text) == "" {
		return false
	}
	// Overflow / cross-endpoint workers never share home KV cache.
	if ep.Name != opts.checkpointEndpoint() {
		return true
	}
	// If the home cache is already cold, replaying raw Survey noise hurts cost
	// and latency with no prefix-cache payoff.
	if !plannerWarm {
		return true
	}
	estTokens := agent.EstimateMessagesTokens(survey.Messages)
	if estTokens > handoffSlimSurveyTokens {
		return true
	}
	if workerCount > 1 && estTokens*workerCount > handoffSlimFanoutTokens {
		return true
	}
	if ep.ContextWindow > 0 && estTokens > int(float64(ep.ContextWindow)*0.45) {
		return true
	}
	return false
}

// buildDirectionHistory selects either the verbatim Survey transcript (when
// home KV cache is warm and size/fanout stays compact) or a deterministic,
// zero-LLM slimmed 2-message handoff that keeps L0-L2 byte-identical, preserves
// full survey.Text plus deduplicated cited source reads, and strips reasoning
// blocks, 0-match greps, errored retries, and superseded reads.
func buildDirectionHistory(opts Options, common CommonPrompts, survey agent.Result, ep Endpoint, workerCount int, plannerWarm bool) []llm.Message {
	if !shouldSlimSurveyHistory(opts, survey, ep, workerCount, plannerWarm) {
		return survey.Messages
	}
	taskText := opts.surveyTaskText
	if taskText == "" {
		taskText = surveyTaskForOpts(common, opts, opts.checklists)
	}
	return slimSurveyHistory(common, taskText, survey, ep.ContextWindow)
}

type surveySourceRead struct {
	path   string
	first  int
	last   int
	isBase bool
	output string
}

func slimSurveyHistory(common CommonPrompts, surveyTaskText string, survey agent.Result, contextWindow int) []llm.Message {
	var msg0 llm.Message
	if len(survey.Messages) > 0 && survey.Messages[0].Role == "user" {
		msg0 = agent.CloneMessagesWithCacheMarks(survey.Messages[:1], agent.ExtractCacheMarks(survey.Messages[:1]))[0]
	} else {
		msg0 = llm.Message{Role: "user", Parts: surveyInitialParts(common, surveyTaskText)}
	}

	summary := strings.TrimSpace(survey.Text)
	reads := extractSurveyCitedReads(survey.Messages, summary)

	targetTokens := handoffTargetMaxTokens
	if contextWindow > 0 {
		if capWin := int(float64(contextWindow) * 0.45); capWin < targetTokens {
			targetTokens = capWin
		}
	}
	budget := targetTokens - agent.EstimateMessageTokens(msg0) - agent.EstimateTextTokens(summary) - 64

	assistantText := summary
	if len(reads) > 0 && budget > 0 {
		var b strings.Builder
		b.WriteString(summary)
		var included []string
		used := 0
		for _, r := range reads {
			label := r.path
			if r.isBase {
				label += " (base)"
			}
			entry := "### " + label + "\n" + strings.TrimSpace(r.output)
			tok := agent.EstimateTextTokens(entry) + 4
			if used+tok > budget {
				continue
			}
			used += tok
			included = append(included, entry)
		}
		if len(included) > 0 {
			b.WriteString("\n\n<survey_cited_context>\n")
			b.WriteString(strings.Join(included, "\n\n"))
			b.WriteString("\n</survey_cited_context>")
			assistantText = b.String()
		}
	}

	return markLastPartCache([]llm.Message{
		msg0,
		{Role: "assistant", Parts: []llm.Part{{Kind: llm.PartText, Text: assistantText}}},
	})
}

func extractSurveyCitedReads(messages []llm.Message, summary string) []surveySourceRead {
	if len(messages) <= 1 {
		return nil
	}
	callsByID := map[string]*llm.ToolUse{}
	var rawReads []surveySourceRead

	for _, msg := range messages[1:] {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && p.ToolUse.ID != "" {
					callsByID[p.ToolUse.ID] = p.ToolUse
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				tu, ok := callsByID[p.ToolResult.ToolUseID]
				if !ok {
					continue
				}
				content := p.ToolResult.Content
				if strings.TrimSpace(content) == "" || strings.HasPrefix(content, "[Unchanged in context:") {
					continue
				}
				switch tu.Name {
				case "read_file":
					if pth, first, last, ok := agent.HeadReadWindow(tu.Args, content); ok {
						rawReads = append(rawReads, surveySourceRead{path: pth, first: first, last: last, output: content})
					} else if pth, first, last, ok := fallbackReadWindow(tu.Args, content); ok {
						rawReads = append(rawReads, surveySourceRead{path: pth, first: first, last: last, output: content})
					}
				case "read_base_file":
					if pth, first, last, ok := fallbackReadWindow(tu.Args, content); ok {
						rawReads = append(rawReads, surveySourceRead{path: pth, first: first, last: last, isBase: true, output: content})
					}
				case "read_files":
					for _, w := range agent.BatchHeadReadWindows(tu.Args, content) {
						rawReads = append(rawReads, surveySourceRead{path: w.Path, first: w.First, last: w.Last, output: w.Output})
					}
				}
			}
		}
	}
	if len(rawReads) == 0 {
		return nil
	}

	// Deduplicate superseded reads: if a later read covers the same or wider
	// line range of the same (path, isBase), drop the earlier superseded read;
	// if an earlier read already strictly covers a later read, drop the later one.
	deduped := make([]surveySourceRead, 0, len(rawReads))
	for _, r := range rawReads {
		coveredByExisting := false
		kept := deduped[:0]
		for _, prev := range deduped {
			if prev.path == r.path && prev.isBase == r.isBase {
				if prev.first <= r.first && prev.last >= r.last && prev.output != "" {
					coveredByExisting = true
					kept = append(kept, prev)
					continue
				}
				if r.first <= prev.first && r.last >= prev.last {
					continue // prev is superseded by r
				}
			}
			kept = append(kept, prev)
		}
		deduped = kept
		if !coveredByExisting {
			deduped = append(deduped, r)
		}
	}

	// Keep only reads cited in survey.Text so uncited exploratory noise is stripped.
	lowerSummary := strings.ToLower(summary)
	var cited []surveySourceRead
	for _, r := range deduped {
		if readPathCited(lowerSummary, r.path) {
			cited = append(cited, r)
		}
	}
	return cited
}

func readPathCited(lowerSummary, p string) bool {
	if lowerSummary == "" || p == "" {
		return false
	}
	norm := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(p, "\\", "/"), "./"))
	if strings.Contains(lowerSummary, norm) {
		return true
	}
	base := pathpkg.Base(norm)
	return len(base) >= 3 && strings.Contains(lowerSummary, base)
}

func fallbackReadWindow(raw json.RawMessage, output string) (string, int, int, bool) {
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", 0, 0, false
	}
	p := strings.TrimPrefix(strings.ReplaceAll(strings.TrimSpace(args.Path), "\\", "/"), "./")
	if p == "" {
		return "", 0, 0, false
	}
	first, last := 0, 0
	for line := range strings.Lines(output) {
		num, ok := parseNumberedOutputLine(line)
		if !ok {
			continue
		}
		if first == 0 || num < first {
			first = num
		}
		if num > last {
			last = num
		}
	}
	if first <= 0 || last < first {
		return "", 0, 0, false
	}
	return p, first, last, true
}

func parseNumberedOutputLine(line string) (int, bool) {
	if len(line) < 7 || line[5] != ' ' || line[6] != ' ' {
		return 0, false
	}
	s := strings.TrimSpace(line[:5])
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, n > 0
}
