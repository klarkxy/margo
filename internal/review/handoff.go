package review

import (
	"encoding/json"
	pathpkg "path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

const (
	handoffSlimSurveyTokens       = 90_000
	handoffLargeWindowThreshold   = 300_000
	handoffLargeWindowSurveyCap   = 400_000
	handoffLargeWindowTargetMax   = 250_000
	handoffSlimFanoutTokens       = 250_000
	handoffTargetMaxTokens        = 90_000
	handoffMinPlannerHitRate      = 0.50
	handoffWarmPlannerHitRate     = 0.80
	handoffMaxPlannerDuration     = 90 * time.Second
	handoffWarmPlannerMaxDuration = 3 * time.Minute
	handoffMinNonReasoningExtra   = 16_384
	handoffMaxNonReasoningExtra   = 32_768
)

// handoffSurveyTokenCap scales the per-worker verbatim survey ceiling for
// large-context models (>300k, such as 1M-window models) up to 400k (<=45% of
// window), while retaining the 90k cap for <=300k windows.
func handoffSurveyTokenCap(contextWindow int) int {
	if contextWindow > handoffLargeWindowThreshold {
		return max(handoffSlimSurveyTokens, min(handoffLargeWindowSurveyCap, contextWindow*45/100))
	}
	return handoffSlimSurveyTokens
}

// handoffSlimFanoutCap scales the aggregate survey*workerCount slimming
// ceiling with large context windows in proportion to handoffSurveyTokenCap,
// avoiding premature fanout slimming on large-window models.
func handoffSlimFanoutCap(contextWindow int) int {
	if contextWindow > handoffLargeWindowThreshold {
		surveyCap := handoffSurveyTokenCap(contextWindow)
		return max(handoffSlimFanoutTokens, int(int64(surveyCap)*handoffSlimFanoutTokens/handoffSlimSurveyTokens))
	}
	return handoffSlimFanoutTokens
}

func handoffTargetTokensFor(contextWindow int) int {
	target := handoffTargetMaxTokens
	if contextWindow > handoffLargeWindowThreshold {
		target = handoffLargeWindowTargetMax
	}
	if contextWindow > 0 {
		if capWin := int(float64(contextWindow) * 0.45); capWin < target {
			target = capWin
		}
	}
	return target
}

// isPlannerCacheWarm estimates whether the home endpoint's KV cache is still
// hot after Planner finishes. When upstream omits usage (e.g. unit-test mocks),
// it conservatively treats the cache as warm unless Planner failed or was slow.
func isPlannerCacheWarm(usage llm.Usage, duration time.Duration, plannerFallback bool) bool {
	if plannerFallback {
		return false
	}
	prompt := usage.UncachedInput + usage.CacheRead + usage.CacheWrite
	maxDur := handoffMaxPlannerDuration
	if prompt > 0 && usage.CacheHitRate() >= handoffWarmPlannerHitRate {
		maxDur = handoffWarmPlannerMaxDuration
	}
	if duration > maxDur {
		return false
	}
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
	estTokens := estimateNonReasoningMessagesTokens(survey.Messages)
	if estTokens > handoffSurveyTokenCap(ep.ContextWindow) {
		return true
	}
	if workerCount > 1 && estTokens*workerCount > handoffSlimFanoutCap(ep.ContextWindow) {
		return true
	}
	if ep.ContextWindow > 0 && estTokens > int(float64(ep.ContextWindow)*0.45) {
		return true
	}
	// On protocols that retain PartReasoning blocks (non-openai-chat), guard
	// against extreme reasoning bloat that would exceed the safety fuse even
	// when non-reasoning tokens fit within 45% of the window.
	if ep.ContextWindow > 0 && !isOpenAIChatClient(opts.Client) &&
		agent.EstimateMessagesTokens(survey.Messages) > int(float64(ep.ContextWindow)*0.70) {
		return true
	}
	return false
}

// Restore the handoff choice without counting the earlier measurement
// as a live cache hit. JSON encoding may change the size of raw tool args.
type plannerCache struct {
	warm          bool
	verifiedInput int
	restoredFull  *bool
}

func (opts Options) surveyCache(warm bool, stats agent.Stats, usage llm.Usage) plannerCache {
	p := plannerCache{warm: warm}
	if warm && stats.Turns >= 1 && stats.StreamDrops == 0 && !stats.Failed &&
		stats.StopReason != agent.StopReasonContextWindow &&
		usage.CacheRead > 0 && usage.CacheHitRate() >= handoffMinPlannerHitRate {
		p.verifiedInput = usage.CacheRead + usage.UncachedInput + usage.CacheWrite
	}
	return p
}

func estimateNonReasoningMessageTokens(m llm.Message) int {
	tokens := 4
	for _, p := range m.Parts {
		switch p.Kind {
		case llm.PartText:
			tokens += agent.EstimateTextTokens(p.Text)
		case llm.PartToolUse:
			if p.ToolUse != nil {
				tokens += 8 + agent.EstimateTextTokens(p.ToolUse.ID) + agent.EstimateTextTokens(p.ToolUse.Name) + agent.EstimateTextTokens(string(p.ToolUse.Args))
			}
		case llm.PartToolResult:
			if p.ToolResult != nil {
				tokens += 8 + agent.EstimateTextTokens(p.ToolResult.ToolUseID) + agent.EstimateTextTokens(p.ToolResult.Content)
			}
		}
	}
	return tokens
}

func estimateNonReasoningMessagesTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateNonReasoningMessageTokens(m)
	}
	return total
}

func isOpenAIChatClient(client agent.Streamer) bool {
	if client == nil {
		return false
	}
	if c, ok := client.(*llm.Client); ok {
		return c.Provider.Protocol == "" || c.Provider.Protocol == llm.ProtocolOpenAIChat
	}
	if p, ok := client.(interface{ WireProtocol() string }); ok {
		proto := p.WireProtocol()
		return proto == "" || proto == llm.ProtocolOpenAIChat
	}
	return false
}

// stripOpenAIChatSurveyReasoning drops historical PartReasoning blocks from
// Survey assistant turns at the Survey->Planner handoff when running over the
// openai-chat wire protocol. Message 0 (L1/L2/task) is never modified so
// L0/L1/L2 prefix invariance is strictly preserved, and Planner + all
// downstream reviewers inherit the same reasoning-free Survey prefix.
func stripOpenAIChatSurveyReasoning(client agent.Streamer, messages []llm.Message) []llm.Message {
	if !isOpenAIChatClient(client) || len(messages) <= 1 {
		return messages
	}
	var out []llm.Message
	for i := 1; i < len(messages); i++ {
		msg := messages[i]
		if msg.Role != "assistant" {
			continue
		}
		hasReasoning := false
		hasOther := false
		for _, p := range msg.Parts {
			if p.Kind == llm.PartReasoning {
				hasReasoning = true
			} else {
				hasOther = true
			}
		}
		if !hasReasoning || !hasOther {
			continue
		}
		if out == nil {
			out = make([]llm.Message, len(messages))
			copy(out, messages)
		}
		filtered := make([]llm.Part, 0, len(msg.Parts))
		for _, p := range msg.Parts {
			if p.Kind != llm.PartReasoning {
				filtered = append(filtered, p)
			}
		}
		out[i].Parts = filtered
	}
	if out == nil {
		return messages
	}
	return out
}

// Avoid rewriting a large warm prefix for negligible savings. Count only
// non-reasoning tokens in the removable part of the transcript so normal
// cached reasoning never triggers slimming, and apply a floor so concise
// summaries do not discard modest warm tool history, while huge uncited
// tool dumps still compact.
func worthKeepingSurvey(raw, compact []llm.Message) bool {
	if len(raw) < 2 || len(compact) < 2 {
		return false
	}
	short := estimateNonReasoningMessagesTokens(compact[1:])
	extra := max(0, estimateNonReasoningMessagesTokens(raw[1:])-short)
	allow := min(handoffMaxNonReasoningExtra, max(handoffMinNonReasoningExtra, short))
	return extra <= allow
}

// The agent treats its inherited history as frozen. Share it across workers
// in this review, building a compact transcript once per distinct window.
func directionHistory(opts Options, common CommonPrompts, survey agent.Result, workerCount int, planner plannerCache) (func(Endpoint) []llm.Message, bool) {
	home := opts.homeEndpoint()
	verbatim := !shouldSlimSurveyHistory(opts, survey, home, workerCount, planner.warm)
	var mu sync.Mutex
	type variant struct {
		window   int
		warmHome bool
	}
	compact := make(map[variant][]llm.Message)
	historyFor := func(ep Endpoint) []llm.Message {
		if verbatim && ep.Name == home.Name {
			return survey.Messages
		}
		key := variant{ep.ContextWindow, planner.warm && ep.Name == home.Name}
		mu.Lock()
		defer mu.Unlock()
		if history, ok := compact[key]; ok {
			return history
		}
		taskText := opts.surveyTaskText
		if taskText == "" {
			taskText = surveyTaskForOpts(common, opts, opts.checklists)
		}
		history := slimSurveyHistory(common, taskText, survey, key.window, key.warmHome)
		compact[key] = history
		return history
	}
	// Only relax the aggregate fan-out threshold when Planner measured a
	// warm prefix hit. Keep all per-worker window and transcript limits,
	// including the observed input size.
	if planner.warm && planner.verifiedInput > 0 {
		capTokens := handoffSurveyTokenCap(home.ContextWindow)
		limit := capTokens
		if home.ContextWindow > 0 {
			limit = min(capTokens, home.ContextWindow*45/100)
		}
		fits := planner.verifiedInput <= limit
		if !fits || shouldSlimSurveyHistory(opts, survey, home, 1, true) {
			verbatim = false
		} else if planner.restoredFull != nil {
			verbatim = *planner.restoredFull
		} else if !verbatim {
			verbatim = worthKeepingSurvey(survey.Messages, historyFor(home))
		}
	}
	return historyFor, verbatim
}

type surveySourceRead struct {
	path    string
	first   int
	last    int
	isBase  bool
	output  string
	message int
}

type citedExcerpt struct {
	message int
	text    string
	tokens  int
}

func slimSurveyHistory(common CommonPrompts, surveyTaskText string, survey agent.Result, contextWindow int, warmHome bool) []llm.Message {
	var msg0 llm.Message
	if len(survey.Messages) > 0 && survey.Messages[0].Role == "user" {
		msg0 = agent.CloneMessagesWithCacheMarks(survey.Messages[:1], agent.ExtractCacheMarks(survey.Messages[:1]))[0]
	} else {
		msg0 = llm.Message{Role: "user", Parts: surveyInitialParts(common, surveyTaskText)}
	}

	summary := strings.TrimSpace(survey.Text)
	reads := extractSurveyCitedReads(survey.Messages, summary)

	targetTokens := handoffTargetTokensFor(contextWindow)
	budget := targetTokens - agent.EstimateMessageTokens(msg0) - agent.EstimateTextTokens(summary) - 64

	assistantText := summary
	history := []llm.Message{msg0}
	if len(reads) > 0 && budget > 0 {
		included, used := selectCitedExcerpts(reads, budget)
		slices.SortStableFunc(included, func(a, b citedExcerpt) int { return a.message - b.message })
		if warmHome {
			end, covered := cachedSurveyPrefix(survey.Messages, included, budget-used)
			if end > 1 {
				history = append(history, survey.Messages[1:end]...)
				included = included[covered:]
			}
		}
		if len(included) > 0 {
			var b strings.Builder
			b.WriteString(summary)
			b.WriteString("\n\n<survey_cited_context>\n")
			for i, entry := range included {
				if i > 0 {
					b.WriteString("\n\n")
				}
				b.WriteString(entry.text)
			}
			b.WriteString("\n</survey_cited_context>")
			assistantText = b.String()
		}
	}

	return markLastPartCache(append(history, llm.TextMessage("assistant", assistantText)))
}

func (r surveySourceRead) covers(other surveySourceRead) bool {
	return r.path == other.path && r.isBase == other.isBase && r.first <= other.first && r.last >= other.last
}

// Keep a narrower citation until its replacement actually fits. Reserve
// space for current code before considering historical comparisons.
func selectCitedExcerpts(reads []surveySourceRead, budget int) ([]citedExcerpt, int) {
	type selection struct {
		read    surveySourceRead
		excerpt citedExcerpt
	}
	var chosen []selection
	used := 0
	for _, base := range []bool{false, true} {
	nextRead:
		for _, r := range reads {
			if r.isBase != base {
				continue
			}
			reclaim := 0
			for _, prev := range chosen {
				if prev.read.covers(r) {
					continue nextRead
				}
				if r.covers(prev.read) {
					reclaim += prev.excerpt.tokens
				}
			}
			label := r.path
			if base {
				label += " (base)"
			}
			entry := "### " + label + "\n" + strings.TrimSpace(r.output)
			cost := agent.EstimateTextTokens(entry) + 4
			if used-reclaim+cost > budget {
				continue
			}
			if reclaim > 0 {
				chosen = slices.DeleteFunc(chosen, func(prev selection) bool { return r.covers(prev.read) })
			}
			used += cost - reclaim
			chosen = append(chosen, selection{r, citedExcerpt{r.message, entry, cost}})
		}
	}
	out := make([]citedExcerpt, len(chosen))
	for i, s := range chosen {
		out[i] = s.excerpt
	}
	return out, used
}

// Keep complete, consecutive tool turns that the planner has already read
// on this endpoint. Replace only excerpts already carried by those turns.
// Total tokens stay within the spare context budget; incidental non-reasoning
// overhead (searches, framing) is bounded relative to cited text so normal
// cached reasoning never disqualifies warm turns.
func cachedSurveyPrefix(messages []llm.Message, cited []citedExcerpt, spare int) (end, covered int) {
	if len(cited) == 0 || len(messages) < 4 || messages[0].Role != "user" {
		return 0, 0
	}
	raw, rawNoReas, replaced, j := 0, 0, 0, 0
	for i := 1; i+2 < len(messages) && j < len(cited); i += 2 {
		calls, results := messages[i], messages[i+1]
		if !completeSurveyTurn(calls, results) {
			break
		}
		raw += agent.EstimateMessageTokens(calls) + agent.EstimateMessageTokens(results)
		rawNoReas += estimateNonReasoningMessageTokens(calls) + estimateNonReasoningMessageTokens(results)
		for j < len(cited) && cited[j].message <= i+1 {
			replaced += cited[j].tokens
			j++
		}
		if j > covered && raw-replaced <= spare && rawNoReas-replaced <= max(replaced/2, 2_048) {
			end, covered = i+2, j
		}
	}
	return end, covered
}

func completeSurveyTurn(calls, results llm.Message) bool {
	if calls.Role != "assistant" || results.Role != "user" || len(results.Parts) == 0 {
		return false
	}
	n := 0
	for _, p := range calls.Parts {
		if p.Kind == llm.PartText || p.Kind == llm.PartReasoning {
			continue
		}
		if p.Kind != llm.PartToolUse || p.ToolUse == nil || p.ToolUse.ID == "" || n >= len(results.Parts) {
			return false
		}
		switch p.ToolUse.Name {
		case "read_file", "read_base_file", "read_files", "grep", "find_files", "file_stats", "read_diff":
		default:
			return false
		}
		r := results.Parts[n]
		if r.Kind != llm.PartToolResult || r.ToolResult == nil || r.ToolResult.IsError || r.ToolResult.ToolUseID != p.ToolUse.ID {
			return false
		}
		n++
	}
	return n == len(results.Parts)
}

func extractSurveyCitedReads(messages []llm.Message, summary string) []surveySourceRead {
	if len(messages) <= 1 {
		return nil
	}
	callsByID := map[string]*llm.ToolUse{}
	var rawReads []surveySourceRead

	for i, msg := range messages[1:] {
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
						rawReads = append(rawReads, surveySourceRead{message: i + 1, path: pth, first: first, last: last, output: content})
					} else if pth, first, last, ok := fallbackReadWindow(tu.Args, content); ok {
						rawReads = append(rawReads, surveySourceRead{message: i + 1, path: pth, first: first, last: last, output: content})
					}
				case "read_base_file":
					if pth, first, last, ok := fallbackReadWindow(tu.Args, content); ok {
						rawReads = append(rawReads, surveySourceRead{message: i + 1, path: pth, first: first, last: last, isBase: true, output: content})
					}
				case "read_files":
					for _, w := range agent.BatchReadWindows(tu.Args, content) {
						rawReads = append(rawReads, surveySourceRead{message: i + 1, path: w.Path, first: w.First, last: w.Last, isBase: w.Base, output: w.Output})
					}
				}
			}
		}
	}
	if len(rawReads) == 0 {
		return nil
	}

	// Keep affordable alternatives until the destination's budget is known.
	// Keep only reads cited in survey.Text so uncited exploratory noise is stripped.
	lowerSummary := strings.ReplaceAll(strings.ToLower(summary), "\\", "/")
	var cited []surveySourceRead
	for _, r := range rawReads {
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
	if strings.Contains(norm, "/") && citesPath(lowerSummary, norm) {
		return true
	}
	base := pathpkg.Base(norm)
	if len(base) < 3 && norm != base {
		return false
	}
	// A qualified citation to api/types.go should not pull every other
	// package's types.go into the prompt. Still accept a bare filename.
	return citesPath(lowerSummary, base)
}

func citesPath(summary, name string) bool {
	for {
		before, after, found := strings.Cut(summary, name)
		if !found {
			return false
		}
		before = strings.TrimSuffix(before, "./")
		start := before == "" || !fileNameByte(before[len(before)-1])
		end := after == "" || !fileNameByte(after[0]) || after[0] == '.' && (len(after) == 1 || !fileNameByte(after[1]))
		if start && end {
			return true
		}
		summary = after
	}
}

func fileNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '/' || c == '_' || c == '.' || c == '-'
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
