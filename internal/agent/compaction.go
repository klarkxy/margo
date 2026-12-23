package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/prompts"
)

const (
	compactionSoftRatio              = 0.60
	compactionHardRatio              = 0.80
	compactionKeepRecent             = 2
	compactionMaxSuccessful          = 6
	compactionMaxConsecutiveFailures = 2
	compactionMinSummaryPercent      = 85
	compactionDefaultSummaryTokens   = 2048
	compactionPerPartInputCap        = 12000
	compactionSummaryOpenTag         = "<previous_review_summary>"
	compactionSummaryCloseTag        = "</previous_review_summary>"
)

var (
	compactionPromptOnce sync.Once
	compactionPromptText string
)

func compactionSystemPrompt() string {
	compactionPromptOnce.Do(func() {
		data, err := prompts.FS.ReadFile("compaction.md")
		if err != nil {
			panic(err)
		}
		compactionPromptText = strings.TrimSpace(string(data))
	})
	return compactionPromptText
}

// estimateTextTokens approximates token count for mixed ASCII/code and
// non-ASCII (e.g. CJK) text without external tokenizer dependencies.
func estimateTextTokens(s string) int {
	if s == "" {
		return 0
	}
	asciiBytes := 0
	nonASCIIRunes := 0
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf {
			asciiBytes++
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		nonASCIIRunes++
		i += size
	}
	return (asciiBytes+3)/4 + nonASCIIRunes
}

func estimateMessageTokens(m llm.Message) int {
	tokens := 4
	for _, p := range m.Parts {
		switch p.Kind {
		case llm.PartText:
			tokens += estimateTextTokens(p.Text)
		case llm.PartToolUse:
			if p.ToolUse != nil {
				tokens += 8 + estimateTextTokens(p.ToolUse.ID) + estimateTextTokens(p.ToolUse.Name) + estimateTextTokens(string(p.ToolUse.Args))
			}
		case llm.PartToolResult:
			if p.ToolResult != nil {
				tokens += 8 + estimateTextTokens(p.ToolResult.ToolUseID) + estimateTextTokens(p.ToolResult.Content)
			}
		case llm.PartReasoning:
			if p.Reasoning != nil {
				tokens += estimateTextTokens(p.Reasoning.Text) + estimateTextTokens(string(p.Reasoning.Raw))
			}
		}
	}
	return tokens
}

func estimateMessagesTokens(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += estimateMessageTokens(m)
	}
	return total
}

// frozenPrefixLen returns the exclusive end index of Zone 1 (the immutable
// frozen prefix). Zone 1 always covers the entire pre-seeded history (such as
// Survey + Survey tail cache breakpoint), the initial user task message (which
// holds L1/L2 cache breakpoints), and any message carrying an explicit Cache
// breakpoint.
func frozenPrefixLen(baseHistoryLen, initialPartsLen int, messages []llm.Message) int {
	frozen := baseHistoryLen
	if initialPartsLen > 0 {
		frozen++
	}
	for i, msg := range messages {
		for _, p := range msg.Parts {
			if p.Cache && i+1 > frozen {
				frozen = i + 1
			}
		}
	}
	if frozen < 0 {
		return 0
	}
	if frozen > len(messages) {
		return len(messages)
	}
	return frozen
}

type compactionPartition struct {
	frozenEnd   int // exclusive end of Zone 1: messages[:frozenEnd]
	compressEnd int // exclusive end of Zone 2: messages[frozenEnd:compressEnd]
	keptRounds  int // number of complete rounds in Zone 3: messages[compressEnd:]
}

type messageRound struct {
	start int // inclusive index (always an assistant message)
	end   int // exclusive index (includes all following non-assistant messages)
}

func collectRounds(messages []llm.Message, start int) []messageRound {
	var rounds []messageRound
	for i := start; i < len(messages); {
		if messages[i].Role != "assistant" {
			i++
			continue
		}
		rStart := i
		i++
		for i < len(messages) && messages[i].Role != "assistant" {
			i++
		}
		rounds = append(rounds, messageRound{start: rStart, end: i})
	}
	return rounds
}

// partitionForCompaction splits messages into:
//   - Zone 1: messages[:frozenEnd] (frozen prefix, never mutated)
//   - Zone 2: messages[frozenEnd:compressEnd] (intermediate rounds to summarize)
//   - Zone 3: messages[compressEnd:] (K most recent complete rounds)
//
// It requires at least two complete rounds after frozenEnd so at least one
// round is compacted and at least one recent complete round is preserved.
func partitionForCompaction(messages []llm.Message, frozenEnd, keepRecent, contextWindow int) (compactionPartition, bool) {
	if frozenEnd < 0 || frozenEnd >= len(messages) {
		return compactionPartition{}, false
	}
	if keepRecent < 1 {
		keepRecent = compactionKeepRecent
	}
	rounds := collectRounds(messages, frozenEnd)
	if len(rounds) < 2 {
		return compactionPartition{}, false
	}

	keep := min(keepRecent, len(rounds)-1)
	if contextWindow > 0 && keep > 1 {
		tailBudget := int(float64(contextWindow) * 0.30)
		for keep > 1 {
			tailStart := rounds[len(rounds)-keep].start
			if estimateMessagesTokens(messages[tailStart:]) <= tailBudget {
				break
			}
			keep--
		}
	}

	compressEnd := rounds[len(rounds)-keep].start
	if compressEnd <= frozenEnd || compressEnd >= len(messages) {
		return compactionPartition{}, false
	}
	if !hasValidToolPairs(messages[compressEnd:]) {
		return compactionPartition{}, false
	}
	return compactionPartition{
		frozenEnd:   frozenEnd,
		compressEnd: compressEnd,
		keptRounds:  keep,
	}, true
}

// hasValidToolPairs checks that every tool_use in msgs is matched by a
// subsequent tool_result and every tool_result references a preceding tool_use
// within msgs.
func hasValidToolPairs(msgs []llm.Message) bool {
	pending := map[string]bool{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && p.ToolUse.ID != "" {
					pending[p.ToolUse.ID] = true
				}
			case llm.PartToolResult:
				if p.ToolResult != nil && p.ToolResult.ToolUseID != "" {
					if !pending[p.ToolResult.ToolUseID] {
						return false
					}
					delete(pending, p.ToolResult.ToolUseID)
				}
			}
		}
	}
	return len(pending) == 0
}

func buildCompactionSummaryMessage(summary string) llm.Message {
	body := compactionSummaryOpenTag + "\n" +
		"Earlier investigation turns were compacted to stay within the context window. " +
		"Continue from this working memory without repeating already completed checks.\n\n" +
		summary + "\n" +
		compactionSummaryCloseTag
	return llm.TextMessage("user", body)
}

func buildCompactionContextXML(msgs []llm.Message, maxInputTokens int) string {
	var sb strings.Builder
	sb.WriteString("Compress the following earlier code review conversation history into the structured 5-dimension working-memory summary:\n\n")
	sb.WriteString("<conversation_history>\n")

	perPartCap := compactionPerPartInputCap
	if maxInputTokens > 0 {
		// Rough upper byte budget (~3 bytes/token to stay safe for mixed CJK/ASCII).
		if budgetPerMsg := (maxInputTokens * 3) / max(1, len(msgs)); budgetPerMsg > 512 && budgetPerMsg < perPartCap {
			perPartCap = budgetPerMsg
		}
	}

	for i, m := range msgs {
		fmt.Fprintf(&sb, "<message id=\"%d\" role=\"%s\">\n", i, m.Role)
		for _, p := range m.Parts {
			switch p.Kind {
			case llm.PartText:
				if strings.TrimSpace(p.Text) == "" {
					continue
				}
				sb.WriteString("  <text>\n")
				sb.WriteString(compactText(p.Text, perPartCap))
				sb.WriteString("\n  </text>\n")
			case llm.PartToolUse:
				if p.ToolUse == nil {
					continue
				}
				args := compactText(string(p.ToolUse.Args), perPartCap)
				fmt.Fprintf(&sb, "  <tool_use id=%q name=%q>%s</tool_use>\n", p.ToolUse.ID, p.ToolUse.Name, args)
			case llm.PartToolResult:
				if p.ToolResult == nil {
					continue
				}
				content := compactText(p.ToolResult.Content, perPartCap)
				fmt.Fprintf(&sb, "  <tool_result tool_use_id=%q is_error=\"%t\">\n%s\n  </tool_result>\n", p.ToolResult.ToolUseID, p.ToolResult.IsError, content)
			}
		}
		sb.WriteString("</message>\n")
	}
	sb.WriteString("</conversation_history>")

	out := sb.String()
	if maxInputTokens > 0 && estimateTextTokens(out) > maxInputTokens {
		// Trim safely to fit within the summarizer's context budget.
		maxBytes := max(512, maxInputTokens*3)
		out = compactText(out, maxBytes)
	}
	return out
}

func unwrapOuterMarkdownFence(text string) string {
	trimmed := strings.TrimSpace(text)
	var fence string
	if strings.HasPrefix(trimmed, "```") {
		fence = "```"
	} else if strings.HasPrefix(trimmed, "~~~") {
		fence = "~~~"
	} else {
		return trimmed
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return trimmed
	}
	header := strings.TrimSpace(strings.TrimLeft(trimmed[:nl], fence[:1]))
	switch strings.ToLower(header) {
	case "", "md", "markdown", "text", "plaintext":
	default:
		return trimmed
	}
	rest := trimmed[nl+1:]
	if !strings.HasSuffix(rest, fence) {
		return trimmed
	}
	body := strings.TrimSuffix(rest, fence)
	// Ensure no intermediate closing fence splits this into multiple blocks.
	if strings.Contains(body, "\n"+fence) {
		return trimmed
	}
	return strings.TrimSpace(body)
}

func stripThinkTags(text string) (string, bool) {
	if !strings.Contains(text, "<think>") && !strings.Contains(text, "</think>") {
		return text, true
	}
	var out strings.Builder
	depth := 0
	pos := 0
	inFence := false
	fenceChar := byte(0)
	inCodeSpan := false
	for pos < len(text) {
		// Track fenced code blocks at line starts when outside <think>.
		if depth == 0 && !inCodeSpan && (pos == 0 || text[pos-1] == '\n') {
			if !inFence && (strings.HasPrefix(text[pos:], "```") || strings.HasPrefix(text[pos:], "~~~")) {
				inFence = true
				fenceChar = text[pos]
				nl := strings.IndexByte(text[pos:], '\n')
				if nl < 0 {
					out.WriteString(text[pos:])
					break
				}
				out.WriteString(text[pos : pos+nl+1])
				pos += nl + 1
				continue
			}
			if inFence && len(text[pos:]) >= 3 && text[pos] == fenceChar && text[pos+1] == fenceChar && text[pos+2] == fenceChar {
				inFence = false
				nl := strings.IndexByte(text[pos:], '\n')
				if nl < 0 {
					out.WriteString(text[pos:])
					break
				}
				out.WriteString(text[pos : pos+nl+1])
				pos += nl + 1
				continue
			}
		}
		if depth == 0 && inFence {
			nl := strings.IndexByte(text[pos:], '\n')
			if nl < 0 {
				out.WriteString(text[pos:])
				break
			}
			out.WriteString(text[pos : pos+nl+1])
			pos += nl + 1
			continue
		}
		if depth == 0 && text[pos] == '`' {
			inCodeSpan = !inCodeSpan
			out.WriteByte('`')
			pos++
			continue
		}
		if depth == 0 && inCodeSpan {
			out.WriteByte(text[pos])
			pos++
			continue
		}
		if strings.HasPrefix(text[pos:], "<think>") {
			depth++
			pos += len("<think>")
			continue
		}
		if strings.HasPrefix(text[pos:], "</think>") {
			if depth == 0 {
				// Only treat a leading unmatched </think> (before any markdown heading)
				// as gateway-stripped opening reasoning; otherwise keep literal text.
				if !strings.Contains(out.String(), "### ") {
					out.Reset()
				} else {
					out.WriteString("</think>")
				}
			} else {
				depth--
			}
			pos += len("</think>")
			continue
		}
		if depth == 0 {
			out.WriteByte(text[pos])
		}
		pos++
	}
	if depth != 0 {
		return "", false
	}
	return out.String(), true
}

func cleanCompactionSummary(raw string) string {
	s := unwrapOuterMarkdownFence(raw)
	s, ok := stripThinkTags(s)
	if !ok {
		return ""
	}
	return unwrapOuterMarkdownFence(s)
}

type compactionCallResult struct {
	rebuilt     []llm.Message
	summary     string
	beforeEst   int
	afterEst    int
	frozenEnd   int
	compressEnd int
	usage       llm.Usage
}

func runCompactionCall(ctx context.Context, client Streamer, cfg RunConfig, snapshot []llm.Message, part compactionPartition) (compactionCallResult, error) {
	sysPrompt := compactionSystemPrompt()
	summaryMaxTokens := compactionDefaultSummaryTokens
	if cfg.ContextWindow > 0 {
		if quarter := cfg.ContextWindow / 4; quarter < summaryMaxTokens {
			summaryMaxTokens = max(64, quarter)
		}
	}
	inputTokenBudget := 0
	if cfg.ContextWindow > 0 {
		inputTokenBudget = int(float64(cfg.ContextWindow)*0.75) - estimateTextTokens(sysPrompt) - summaryMaxTokens
		if inputTokenBudget < 256 {
			inputTokenBudget = 256
		}
	}

	contextXML := buildCompactionContextXML(snapshot[part.frozenEnd:part.compressEnd], inputTokenBudget)
	sessionID := ""
	if cfg.SessionID != "" {
		sessionID = cfg.SessionID + ":compact"
	}
	req := llm.Request{
		Model:       cfg.Model,
		System:      sysPrompt,
		Messages:    []llm.Message{llm.TextMessage("user", contextXML)},
		MaxTokens:   summaryMaxTokens,
		SessionID:   sessionID,
		IdleTimeout: cfg.IdleTimeout,
	}

	events, usage, err := consumeStream(ctx, client, req, nil)
	if err != nil {
		return compactionCallResult{usage: usage}, fmt.Errorf("context compaction: %w", err)
	}
	assistant, _, stopReason := assembleAssistant(events)
	if truncatedStop(stopReason) {
		return compactionCallResult{usage: usage}, fmt.Errorf("context compaction: summary truncated (%s)", stopReason)
	}
	summary := cleanCompactionSummary(assistantText(assistant))
	if summary == "" {
		return compactionCallResult{usage: usage}, errors.New("context compaction: empty summary")
	}

	summaryMsg := buildCompactionSummaryMessage(summary)
	zone2Tokens := estimateMessagesTokens(snapshot[part.frozenEnd:part.compressEnd])
	summaryTokens := estimateMessageTokens(summaryMsg)
	if zone2Tokens <= 0 || summaryTokens >= zone2Tokens || summaryTokens*100 > zone2Tokens*compactionMinSummaryPercent {
		return compactionCallResult{usage: usage}, fmt.Errorf("context compaction: summary did not reduce middle zone (%d -> %d est tokens)", zone2Tokens, summaryTokens)
	}

	// Build three-zone layout:
	//   Zone 1: snapshot[:part.frozenEnd] copied untouched (byte-identical)
	//   Zone 2: NEW user message containing the 5-dimension summary
	//   Zone 3: snapshot[part.compressEnd:] (K recent complete rounds)
	rebuilt := make([]llm.Message, 0, part.frozenEnd+1+(len(snapshot)-part.compressEnd))
	rebuilt = append(rebuilt, snapshot[:part.frozenEnd]...)
	rebuilt = append(rebuilt, summaryMsg)
	rebuilt = append(rebuilt, snapshot[part.compressEnd:]...)

	if !hasValidToolPairs(rebuilt[part.frozenEnd:]) {
		return compactionCallResult{usage: usage}, errors.New("context compaction: invalid tool call pairing after rebuild")
	}

	beforeEst := estimateMessagesTokens(snapshot)
	afterEst := estimateMessagesTokens(rebuilt)
	if afterEst >= beforeEst {
		return compactionCallResult{usage: usage}, fmt.Errorf("context compaction: rebuilt context did not shrink (%d -> %d est tokens)", beforeEst, afterEst)
	}

	return compactionCallResult{
		rebuilt:     rebuilt,
		summary:     summary,
		beforeEst:   beforeEst,
		afterEst:    afterEst,
		frozenEnd:   part.frozenEnd,
		compressEnd: part.compressEnd,
		usage:       usage,
	}, nil
}

func remapInlineReads(reads []InlineRead, frozenEnd, compressEnd int) []InlineRead {
	if len(reads) == 0 {
		return reads
	}
	delta := (frozenEnd + 1) - compressEnd
	out := make([]InlineRead, 0, len(reads))
	for _, r := range reads {
		switch {
		case r.Message < frozenEnd:
			out = append(out, r)
		case r.Message >= compressEnd:
			r.Message += delta
			out = append(out, r)
		}
	}
	return out
}

func scalePromptTokens(lastPromptTokens, systemTokens, beforeEst, afterEst int) int {
	if lastPromptTokens <= 0 || beforeEst <= 0 {
		return afterEst + systemTokens
	}
	denom := beforeEst + systemTokens
	numer := afterEst + systemTokens
	if denom <= 0 {
		return lastPromptTokens
	}
	return int(float64(lastPromptTokens) * float64(numer) / float64(denom))
}

type asyncCompactionJob struct {
	done        chan struct{}
	cancel      context.CancelFunc
	snapshotLen int
	generation  int
	res         compactionCallResult
	err         error
}

type compactionApplyResult struct {
	applied   bool
	beforeEst int
	afterEst  int
}

type compactionTurnOutcome struct {
	applied               bool
	effectivePromptTokens int
}

type compactionController struct {
	client       Streamer
	cfg          RunConfig
	frozenEnd    int
	systemTokens int

	compactions         int
	consecutiveFailures int
	generation          int

	mu             sync.Mutex
	pending        *asyncCompactionJob
	unclaimedUsage llm.Usage
	wg             sync.WaitGroup
}

func newCompactionController(client Streamer, cfg RunConfig, frozenEnd, initialCompactions int) *compactionController {
	return &compactionController{
		client:       client,
		cfg:          cfg,
		frozenEnd:    frozenEnd,
		systemTokens: estimateTextTokens(cfg.System),
		compactions:  initialCompactions,
	}
}

func (c *compactionController) enabled() bool {
	return c != nil && c.cfg.ContextWindow > 0 && c.client != nil
}

func (c *compactionController) exhausted() bool {
	return c.compactions >= compactionMaxSuccessful || c.consecutiveFailures >= compactionMaxConsecutiveFailures
}

func (c *compactionController) addUsage(u llm.Usage) {
	c.mu.Lock()
	c.unclaimedUsage.Add(u)
	c.mu.Unlock()
}

// TakeUsage drains all token usage accrued by compaction calls since the last
// call to TakeUsage.
func (c *compactionController) TakeUsage() llm.Usage {
	if c == nil {
		return llm.Usage{}
	}
	c.mu.Lock()
	u := c.unclaimedUsage
	c.unclaimedUsage = llm.Usage{}
	c.mu.Unlock()
	return u
}

// Close cancels any in-flight background compaction and waits for its goroutine
// to exit cleanly.
func (c *compactionController) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	job := c.pending
	c.pending = nil
	c.mu.Unlock()
	if job != nil {
		job.cancel()
	}
	c.wg.Wait()
}

func (c *compactionController) hasPending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending != nil
}

func (c *compactionController) triggerAsync(ctx context.Context, messages []llm.Message) bool {
	if !c.enabled() || c.exhausted() {
		return false
	}
	part, ok := partitionForCompaction(messages, c.frozenEnd, compactionKeepRecent, c.cfg.ContextWindow)
	if !ok {
		return false
	}

	c.mu.Lock()
	if c.pending != nil {
		c.mu.Unlock()
		return false
	}
	snapshot := CloneMessagesWithCacheMarks(messages, ExtractCacheMarks(messages))
	jobCtx, cancel := context.WithCancel(ctx)
	job := &asyncCompactionJob{
		done:        make(chan struct{}),
		cancel:      cancel,
		snapshotLen: len(snapshot),
		generation:  c.generation,
	}
	c.pending = job
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		defer cancel()
		res, err := runCompactionCall(jobCtx, c.client, c.cfg, snapshot, part)
		c.mu.Lock()
		c.unclaimedUsage.Add(res.usage)
		job.res = res
		job.err = err
		close(job.done)
		c.mu.Unlock()
	}()
	return true
}

// tryApplyPending checks non-blockingly whether an in-flight background
// compaction has finished and, if still compatible with messages, atomically
// swaps the compacted conversation into place.
func (c *compactionController) tryApplyPending(messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats) compactionApplyResult {
	if c == nil {
		return compactionApplyResult{}
	}
	c.mu.Lock()
	job := c.pending
	c.mu.Unlock()
	if job == nil {
		return compactionApplyResult{}
	}
	select {
	case <-job.done:
	default:
		return compactionApplyResult{}
	}
	return c.consumeFinishedJob(job, messages, inlineReads, logged, stats)
}

func (c *compactionController) waitAndApplyPending(ctx context.Context, messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats) compactionApplyResult {
	c.mu.Lock()
	job := c.pending
	c.mu.Unlock()
	if job == nil {
		return compactionApplyResult{}
	}
	select {
	case <-job.done:
		return c.consumeFinishedJob(job, messages, inlineReads, logged, stats)
	case <-ctx.Done():
		job.cancel()
		return compactionApplyResult{}
	}
}

func (c *compactionController) consumeFinishedJob(job *asyncCompactionJob, messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats) compactionApplyResult {
	c.mu.Lock()
	if c.pending == job {
		c.pending = nil
	}
	res := job.res
	err := job.err
	c.mu.Unlock()

	if err != nil {
		c.consecutiveFailures++
		log(c.cfg.Logger, "compaction_failed", map[string]any{"mode": "async", "error": err.Error()})
		return compactionApplyResult{}
	}
	if job.generation != c.generation || len(*messages) < job.snapshotLen || res.frozenEnd != c.frozenEnd || res.compressEnd > job.snapshotLen {
		log(c.cfg.Logger, "compaction_discarded", map[string]any{"reason": "stale_snapshot"})
		return compactionApplyResult{}
	}

	merged := make([]llm.Message, 0, len(res.rebuilt)+(len(*messages)-job.snapshotLen))
	merged = append(merged, res.rebuilt...)
	suffixEst := 0
	if job.snapshotLen < len(*messages) {
		suffix := (*messages)[job.snapshotLen:]
		suffixEst = estimateMessagesTokens(suffix)
		merged = append(merged, suffix...)
	}
	if !hasValidToolPairs(merged[res.frozenEnd:]) {
		log(c.cfg.Logger, "compaction_discarded", map[string]any{"reason": "invalid_tool_pairs"})
		return compactionApplyResult{}
	}

	c.applyCompacted(merged, res.frozenEnd, res.compressEnd, res.beforeEst+suffixEst, res.afterEst+suffixEst, "async", messages, inlineReads, logged, stats)
	return compactionApplyResult{
		applied:   true,
		beforeEst: res.beforeEst + suffixEst,
		afterEst:  res.afterEst + suffixEst,
	}
}

func (c *compactionController) runSync(ctx context.Context, messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats) compactionApplyResult {
	if !c.enabled() || c.exhausted() {
		return compactionApplyResult{}
	}
	part, ok := partitionForCompaction(*messages, c.frozenEnd, compactionKeepRecent, c.cfg.ContextWindow)
	if !ok {
		return compactionApplyResult{}
	}
	res, err := runCompactionCall(ctx, c.client, c.cfg, *messages, part)
	c.addUsage(res.usage)
	if err != nil {
		c.consecutiveFailures++
		log(c.cfg.Logger, "compaction_failed", map[string]any{"mode": "sync", "error": err.Error()})
		return compactionApplyResult{}
	}
	c.applyCompacted(res.rebuilt, res.frozenEnd, res.compressEnd, res.beforeEst, res.afterEst, "sync", messages, inlineReads, logged, stats)
	return compactionApplyResult{
		applied:   true,
		beforeEst: res.beforeEst,
		afterEst:  res.afterEst,
	}
}

func (c *compactionController) applyCompacted(rebuilt []llm.Message, frozenEnd, compressEnd, beforeEst, afterEst int, mode string, messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats) {
	beforeLen := len(*messages)
	*messages = rebuilt
	*inlineReads = remapInlineReads(*inlineReads, frozenEnd, compressEnd)
	if *logged > frozenEnd {
		*logged = frozenEnd
	}
	c.generation++
	c.compactions++
	c.consecutiveFailures = 0
	stats.Compactions = c.compactions
	log(c.cfg.Logger, "compaction", map[string]any{
		"mode":            mode,
		"frozen_end":      frozenEnd,
		"compress_end":    compressEnd,
		"before_messages": beforeLen,
		"after_messages":  len(rebuilt),
		"before_tokens":   beforeEst,
		"after_tokens":    afterEst,
		"compactions":     c.compactions,
	})
}

func (c *compactionController) onTurnEnd(ctx context.Context, turn int, messages *[]llm.Message, inlineReads *[]InlineRead, logged *int, stats *Stats, lastPromptTokens int, limitReminderUsed bool) compactionTurnOutcome {
	effective := lastPromptTokens
	if !c.enabled() || limitReminderUsed {
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	// First apply any already-finished background compaction non-blockingly.
	if applied := c.tryApplyPending(messages, inlineReads, logged, stats); applied.applied {
		effective = scalePromptTokens(effective, c.systemTokens, applied.beforeEst, applied.afterEst)
		return compactionTurnOutcome{applied: true, effectivePromptTokens: effective}
	}
	if c.exhausted() {
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	hardLimit := int(float64(c.cfg.ContextWindow) * compactionHardRatio)
	softLimit := int(float64(c.cfg.ContextWindow) * compactionSoftRatio)

	if effective >= hardLimit {
		if c.hasPending() {
			if applied := c.waitAndApplyPending(ctx, messages, inlineReads, logged, stats); applied.applied {
				effective = scalePromptTokens(effective, c.systemTokens, applied.beforeEst, applied.afterEst)
				return compactionTurnOutcome{applied: true, effectivePromptTokens: effective}
			}
			if ctx.Err() != nil || c.exhausted() {
				return compactionTurnOutcome{effectivePromptTokens: effective}
			}
		}
		if applied := c.runSync(ctx, messages, inlineReads, logged, stats); applied.applied {
			effective = scalePromptTokens(effective, c.systemTokens, applied.beforeEst, applied.afterEst)
			return compactionTurnOutcome{applied: true, effectivePromptTokens: effective}
		}
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	if effective >= softLimit {
		if c.cfg.MaxTurns > 0 && c.cfg.MaxTurns-turn <= 1 {
			return compactionTurnOutcome{effectivePromptTokens: effective}
		}
		c.triggerAsync(ctx, *messages)
	}
	return compactionTurnOutcome{effectivePromptTokens: effective}
}
