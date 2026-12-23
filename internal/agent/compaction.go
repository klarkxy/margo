package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/prompts"
)

const (
	compactionDefaultSoftRatio       = 0.60
	compactionDefaultHardRatio       = 0.80
	compactionKeepRecent             = 2
	compactionMaxConsecutiveFailures = 2
	compactionFailureCooldownTurns   = 3
	compactionMinZone2Tokens         = 100
	compactionLargeZone2Tokens       = 500
	compactionMinSummaryPercent      = 85
	compactionDefaultSummaryTokens   = 2048
	compactionPerPartInputCap        = 12000
	compactionMinPartInputCap        = 256
	compactionSummaryOpenTag         = "<previous_review_summary>"
	compactionSummaryCloseTag        = "</previous_review_summary>"
	compactionAckText                = "Understood. Continuing the review from the compacted working memory."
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

func isCompactionAckMsg(m llm.Message) bool {
	return m.Role == "assistant" && len(m.Parts) == 1 && m.Parts[0].Kind == llm.PartText && m.Parts[0].Text == compactionAckText
}

func isCompactionSummaryMsg(m llm.Message) bool {
	return m.Role == "user" && len(m.Parts) == 1 && m.Parts[0].Kind == llm.PartText && strings.HasPrefix(m.Parts[0].Text, compactionSummaryOpenTag)
}

func isCompactionBridge(messages []llm.Message, idx int) bool {
	return idx+1 < len(messages) && isCompactionAckMsg(messages[idx]) && isCompactionSummaryMsg(messages[idx+1])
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
	start int // inclusive index (always a real assistant turn)
	end   int // exclusive index (includes all following non-assistant messages)
}

func collectRounds(messages []llm.Message, start int) []messageRound {
	var rounds []messageRound
	i := start
	// Skip any prior compaction bridge (synthetic assistant ack + summary user)
	// or bare summary user message at the start of Zone 2 so they are folded
	// into the next compaction rather than counted as an independent round.
	if i < len(messages) && isCompactionBridge(messages, i) {
		i += 2
	} else if i < len(messages) && isCompactionSummaryMsg(messages[i]) {
		i++
	}
	for i < len(messages) {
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
// It requires at least two complete real rounds after frozenEnd and enough
// tokens in Zone 2 so compaction can meaningfully reduce context size.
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
	if estimateMessagesTokens(messages[frozenEnd:compressEnd]) < compactionMinZone2Tokens {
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

func buildZone2Insertion(zone1 []llm.Message, summary string) []llm.Message {
	summaryMsg := buildCompactionSummaryMessage(summary)
	// Preserve strict role alternation (important for Anthropic Messages API)
	// without mutating any message inside Zone 1: when Zone 1 ends with a user
	// message, insert a minimal non-cached assistant bridge before the new
	// summary user message.
	if len(zone1) > 0 && zone1[len(zone1)-1].Role == "user" {
		return []llm.Message{
			llm.TextMessage("assistant", compactionAckText),
			summaryMsg,
		}
	}
	return []llm.Message{summaryMsg}
}

func renderSingleCompactionMessageXML(id int, m llm.Message, perPartCap int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "<message id=\"%d\" role=\"%s\">\n", id, m.Role)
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
	return sb.String()
}

func joinCompactionXMLBlocks(blocks []string, omitted int) string {
	var sb strings.Builder
	sb.WriteString("Compress the following earlier code review conversation history into the structured 5-dimension working-memory summary:\n\n")
	sb.WriteString("<conversation_history>\n")
	if omitted > 0 {
		fmt.Fprintf(&sb, "<omitted count=\"%d\">earlier messages omitted to fit compaction input budget</omitted>\n", omitted)
	}
	for _, b := range blocks {
		sb.WriteString(b)
	}
	sb.WriteString("</conversation_history>")
	return sb.String()
}

// buildCompactionContextXML renders msgs into well-formed <message> XML blocks
// bounded to maxInputTokens without ever slicing mid-tag or splitting UTF-8.
func buildCompactionContextXML(msgs []llm.Message, maxInputTokens int) string {
	// Filter out synthetic assistant bridge ack messages.
	filtered := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if isCompactionAckMsg(m) {
			continue
		}
		filtered = append(filtered, m)
	}

	perPartCap := compactionPerPartInputCap
	if maxInputTokens > 0 && len(filtered) > 0 {
		if est := (maxInputTokens * 3) / len(filtered); est < perPartCap {
			perPartCap = max(compactionMinPartInputCap, est)
		}
	}

	renderAll := func(capBytes int) []string {
		blocks := make([]string, len(filtered))
		for i, m := range filtered {
			blocks[i] = renderSingleCompactionMessageXML(i, m, capBytes)
		}
		return blocks
	}

	blocks := renderAll(perPartCap)
	out := joinCompactionXMLBlocks(blocks, 0)
	if maxInputTokens <= 0 || estimateTextTokens(out) <= maxInputTokens {
		return out
	}

	// Iteratively tighten per-part caps while preserving all messages and valid XML.
	for perPartCap > compactionMinPartInputCap {
		perPartCap = max(compactionMinPartInputCap, perPartCap/2)
		blocks = renderAll(perPartCap)
		out = joinCompactionXMLBlocks(blocks, 0)
		if estimateTextTokens(out) <= maxInputTokens {
			return out
		}
	}

	// Still over budget: preserve any leading prior summary and the newest messages,
	// dropping oldest middle messages whole with an explicit <omitted> marker.
	var head []string
	body := blocks
	if len(filtered) > 0 && isCompactionSummaryMsg(filtered[0]) {
		head = blocks[:1]
		body = blocks[1:]
	}
	omitted := 0
	for len(body) > 1 {
		body = body[1:]
		omitted++
		kept := make([]string, 0, len(head)+len(body))
		kept = append(kept, head...)
		kept = append(kept, body...)
		out = joinCompactionXMLBlocks(kept, omitted)
		if estimateTextTokens(out) <= maxInputTokens {
			return out
		}
	}

	// Final fallback for extreme tiny budgets: tighten cap further on the remaining
	// message(s) while keeping tags intact.
	keptMsgs := make([]llm.Message, 0, 2)
	if len(head) > 0 {
		keptMsgs = append(keptMsgs, filtered[0])
	}
	if len(filtered) > 0 && (len(head) == 0 || len(filtered) > 1) {
		keptMsgs = append(keptMsgs, filtered[len(filtered)-1])
	}
	for capBytes := compactionMinPartInputCap / 2; capBytes >= 32; capBytes /= 2 {
		tiny := make([]string, len(keptMsgs))
		for i, m := range keptMsgs {
			tiny[i] = renderSingleCompactionMessageXML(i, m, capBytes)
		}
		out = joinCompactionXMLBlocks(tiny, omitted)
		if estimateTextTokens(out) <= maxInputTokens {
			return out
		}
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
	if strings.Contains(body, "\n"+fence) {
		return trimmed
	}
	return strings.TrimSpace(body)
}

func isAtLineStart(text string, pos int) bool {
	if pos == 0 {
		return true
	}
	i := pos - 1
	for i >= 0 && (text[i] == ' ' || text[i] == '\t') {
		i--
	}
	return i < 0 || text[i] == '\n'
}

func isLineEndAfter(text string, end int) bool {
	i := end
	for i < len(text) && (text[i] == ' ' || text[i] == '\t' || text[i] == '\r') {
		i++
	}
	return i >= len(text) || text[i] == '\n'
}

// stripThinkTags removes reasoning <think>...</think> blocks emitted by
// OpenAI-compatible gateways while preserving literal inline <think> / </think>
// mentions inside prose, inline code spans, and fenced code blocks.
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
		if strings.HasPrefix(text[pos:], "<think>") && (depth > 0 || isAtLineStart(text, pos)) {
			depth++
			pos += len("<think>")
			continue
		}
		if strings.HasPrefix(text[pos:], "</think>") {
			after := pos + len("</think>")
			if depth > 0 {
				depth--
				pos = after
				continue
			}
			// Only treat an unmatched </think> as a gateway-stripped opening tag
			// when it closes a leading reasoning block before any markdown heading
			// and terminates its line.
			if isLineEndAfter(text, after) && !strings.Contains(out.String(), "### ") {
				out.Reset()
				pos = after
				continue
			}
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

const unchangedReceiptPrefix = "[Unchanged in context: "

func parseDedupReceiptLine(line string) (toolName, prefix string, first, last, total int, ok bool) {
	if !strings.HasPrefix(line, unchangedReceiptPrefix) {
		return "", "", 0, 0, 0, false
	}
	rest := strings.TrimPrefix(line, unchangedReceiptPrefix)
	idx := strings.Index(rest, " lines ")
	if idx <= 0 {
		return "", "", 0, 0, 0, false
	}
	prefix = rest[:idx]
	toolName = "read_file"
	if strings.HasPrefix(prefix, baseVersionPrefix) {
		toolName = "read_base_file"
	}
	afterLines := rest[idx+len(" lines "):]
	rangeStr, afterOf, hasOf := strings.Cut(afterLines, " (of ")
	if !hasOf {
		return "", "", 0, 0, 0, false
	}
	firstStr, lastStr, hasDash := strings.Cut(rangeStr, "-")
	if !hasDash {
		return "", "", 0, 0, 0, false
	}
	totalStr, _, hasLinesEnd := strings.Cut(afterOf, " lines) are identical to the earlier read of lines ")
	if !hasLinesEnd {
		return "", "", 0, 0, 0, false
	}
	f, err1 := strconv.Atoi(firstStr)
	l, err2 := strconv.Atoi(lastStr)
	tot, err3 := strconv.Atoi(totalStr)
	if err1 != nil || err2 != nil || err3 != nil || f < 1 || l < f || tot < l {
		return "", "", 0, 0, 0, false
	}
	return toolName, prefix, f, l, tot, true
}

func rewriteDanglingReceiptSection(section string, surviving []contextReadWindow) (string, bool) {
	trimmed := strings.TrimSpace(section)
	toolName, prefix, first, last, total, ok := parseDedupReceiptLine(trimmed)
	if !ok {
		return section, false
	}
	for _, prev := range surviving {
		if prev.tool == toolName && prev.prefix == prefix && prev.total == total && prev.first <= first && last <= prev.last {
			return section, false
		}
	}
	return fmt.Sprintf("[Earlier read of %s lines %d-%d (of %d lines) was compacted into the summary above; call %s again if you need the exact lines.]\n", prefix, first, last, total, toolName), true
}

// sanitizeDanglingDedupReceipts rewrites any "[Unchanged in context: ...]"
// dedup receipt in zone3 whose referenced earlier read was removed with Zone 2
// (and does not survive in zone1 or an earlier message in zone3).
func sanitizeDanglingDedupReceipts(zone1, zone3 []llm.Message) []llm.Message {
	surviving := collectContextReads(zone1)
	type callMeta struct {
		name    string
		path    string
		outline bool
		batch   []batchReadItemArgs
		valid   bool
	}
	callsByID := map[string]callMeta{}
	out := make([]llm.Message, len(zone3))
	copy(out, zone3)

	for mi, msg := range out {
		var clonedParts []llm.Part
		for pi, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse == nil {
					continue
				}
				switch {
				case isSingleDedupReadTool(p.ToolUse.Name):
					args, ok := parseReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = callMeta{name: p.ToolUse.Name, path: args.Path, outline: args.Outline, valid: ok}
				case p.ToolUse.Name == "read_files":
					args, ok := parseBatchReadCallArgs(p.ToolUse.Args)
					callsByID[p.ToolUse.ID] = callMeta{name: "read_files", batch: args.Files, valid: ok}
				}
			case llm.PartToolResult:
				if p.ToolResult == nil || p.ToolResult.IsError {
					continue
				}
				c, ok := callsByID[p.ToolResult.ToolUseID]
				if !ok || !c.valid {
					continue
				}
				content := p.ToolResult.Content
				if c.name == "read_files" {
					sections, ok := splitBatchReadSections(content, len(c.batch))
					if !ok {
						continue
					}
					changed := false
					var sb strings.Builder
					for si, sec := range sections {
						item := c.batch[si]
						nextSec, replaced := rewriteDanglingReceiptSection(sec, surviving)
						if replaced {
							changed = true
						} else if w, ok := extractReadWindow(effectiveReadToolName(item.Base), item.Path, item.Outline, sec); ok {
							surviving = append(surviving, w)
						}
						fmt.Fprintf(&sb, "=== [%d/%d] ===\n%s", si+1, len(sections), nextSec)
					}
					if changed {
						if clonedParts == nil {
							clonedParts = slices.Clone(msg.Parts)
						}
						tr := *p.ToolResult
						tr.Content = sb.String()
						clonedParts[pi].ToolResult = &tr
					}
					continue
				}
				if nextContent, replaced := rewriteDanglingReceiptSection(content, surviving); replaced {
					if clonedParts == nil {
						clonedParts = slices.Clone(msg.Parts)
					}
					tr := *p.ToolResult
					tr.Content = nextContent
					clonedParts[pi].ToolResult = &tr
				} else if w, ok := extractReadWindow(c.name, c.path, c.outline, content); ok {
					surviving = append(surviving, w)
				}
			}
		}
		if clonedParts != nil {
			out[mi].Parts = clonedParts
		}
	}
	return out
}

func verifiedNumberedSpan(output string, first, last int) bool {
	if first < 1 || last < first || strings.Contains(output, "[dependency fallback:") {
		return false
	}
	// Verify both boundary lines are actually present in the numbered output.
	firstPrefix := fmt.Sprintf("%5d  ", first)
	lastPrefix := fmt.Sprintf("%5d  ", last)
	hasFirst, hasLast := false, false
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, firstPrefix) {
			hasFirst = true
		}
		if strings.HasPrefix(line, lastPrefix) {
			hasLast = true
		}
		if hasFirst && hasLast {
			return true
		}
	}
	return false
}

func appendUniqueCompactedRead(dst []CompactedRead, r CompactedRead) []CompactedRead {
	for _, existing := range dst {
		if existing.Path == r.Path && existing.First <= r.First && r.Last <= existing.Last {
			return dst
		}
	}
	return append(dst, r)
}

func appendUniqueCompactedPage(dst []ReadPage, p ReadPage) []ReadPage {
	for _, existing := range dst {
		if existing.Head == p.Head && existing.ID == p.ID && existing.Start <= p.Start && p.End <= existing.End {
			return dst
		}
	}
	return append(dst, p)
}

// extractZone2Provenance captures verified head-file reads, read_result pages,
// and verified inline run_code read pages from Zone 2 before those messages
// are compacted away so checkpointed recheck sessions never lose read evidence.
func extractZone2Provenance(messages []llm.Message, frozenEnd, compressEnd int, inlineReads []InlineRead, tools []Tool, existingReads []CompactedRead, existingPages []ReadPage) ([]CompactedRead, []ReadPage) {
	reads := existingReads
	pages := existingPages
	if frozenEnd < 0 || compressEnd > len(messages) || frozenEnd >= compressEnd {
		return reads, pages
	}

	var outputs *OutputStore
	if t := findTool(tools, "read_result"); t != nil {
		outputs, _ = t.(*OutputStore)
	}

	callsByID := map[string]*llm.ToolUse{}
	for _, msg := range messages[frozenEnd:compressEnd] {
		for _, p := range msg.Parts {
			switch p.Kind {
			case llm.PartToolUse:
				if p.ToolUse != nil && (p.ToolUse.Name == "read_file" || p.ToolUse.Name == "read_files" || p.ToolUse.Name == "read_result") {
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
				switch tu.Name {
				case "read_file":
					if path, first, last, ok := HeadReadWindow(tu.Args, content); ok && verifiedNumberedSpan(content, first, last) {
						reads = appendUniqueCompactedRead(reads, CompactedRead{Path: path, First: first, Last: last})
					}
				case "read_files":
					for _, w := range BatchHeadReadWindows(tu.Args, content) {
						if verifiedNumberedSpan(w.Output, w.First, w.Last) {
							reads = appendUniqueCompactedRead(reads, CompactedRead{Path: w.Path, First: w.First, Last: w.Last})
						}
					}
				case "read_result":
					if outputs != nil {
						if page, ok := outputs.DeliveredPage(tu.Args, content); ok && len(page.Windows) > 0 {
							pages = appendUniqueCompactedPage(pages, page)
						}
					}
				}
			}
		}
	}

	for _, r := range inlineReads {
		if r.Message < frozenEnd || r.Message >= compressEnd || r.Message <= 0 || r.Message >= len(messages) || r.CallID == "" {
			continue
		}
		request, response := messages[r.Message-1], messages[r.Message]
		if request.Role != "assistant" || response.Role != "user" || r.Part < 0 || r.Part >= len(response.Parts) {
			continue
		}
		calls := toolUses(request)
		if r.Part >= len(calls) || calls[r.Part].Name != "run_code" || calls[r.Part].ID != r.CallID {
			continue
		}
		p := response.Parts[r.Part]
		res := p.ToolResult
		if p.Kind != llm.PartToolResult || res == nil || res.IsError || res.ToolUseID != r.CallID || r.Page.Start != 0 || r.Page.End != len(res.Content) || sha256.Sum256([]byte(res.Content)) != r.Digest {
			continue
		}
		if len(r.Page.Windows) > 0 {
			pages = appendUniqueCompactedPage(pages, r.Page)
		}
	}

	return reads, pages
}

type compactionCallResult struct {
	rebuilt       []llm.Message
	summary       string
	beforeEst     int
	afterEst      int
	frozenEnd     int
	compressEnd   int
	insertedCount int
	usage         llm.Usage
}

func effectiveCompactionModelWindow(cfg RunConfig) int {
	if cfg.CompactionModelWindow > 0 {
		return cfg.CompactionModelWindow
	}
	return cfg.ContextWindow
}

func runCompactionCall(ctx context.Context, client Streamer, cfg RunConfig, snapshot []llm.Message, part compactionPartition) (compactionCallResult, error) {
	sysPrompt := compactionSystemPrompt()
	modelWindow := effectiveCompactionModelWindow(cfg)
	summaryMaxTokens := compactionDefaultSummaryTokens
	if modelWindow > 0 {
		if quarter := modelWindow / 4; quarter < summaryMaxTokens {
			summaryMaxTokens = max(64, quarter)
		}
	}
	inputTokenBudget := 0
	if modelWindow > 0 {
		inputTokenBudget = int(float64(modelWindow)*0.75) - estimateTextTokens(sysPrompt) - summaryMaxTokens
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

	events, retryUsage, err := callWithRetries(ctx, client, req, nil)
	totalUsage := retryUsage
	if err != nil {
		return compactionCallResult{usage: totalUsage}, fmt.Errorf("context compaction: %w", err)
	}
	assistant, usage, stopReason := assembleAssistant(events)
	totalUsage.Add(usage)
	if truncatedStop(stopReason) {
		return compactionCallResult{usage: totalUsage}, fmt.Errorf("context compaction: summary truncated (%s)", stopReason)
	}
	summary := cleanCompactionSummary(assistantText(assistant))
	if summary == "" {
		return compactionCallResult{usage: totalUsage}, errors.New("context compaction: empty summary")
	}

	inserted := buildZone2Insertion(snapshot[:part.frozenEnd], summary)
	zone2Tokens := estimateMessagesTokens(snapshot[part.frozenEnd:part.compressEnd])
	insertedTokens := estimateMessagesTokens(inserted)
	if zone2Tokens <= 0 || insertedTokens >= zone2Tokens {
		return compactionCallResult{usage: totalUsage}, fmt.Errorf("context compaction: summary did not reduce middle zone (%d -> %d est tokens)", zone2Tokens, insertedTokens)
	}
	if zone2Tokens >= compactionLargeZone2Tokens && insertedTokens*100 > zone2Tokens*compactionMinSummaryPercent {
		return compactionCallResult{usage: totalUsage}, fmt.Errorf("context compaction: summary reduced large middle zone too little (%d -> %d est tokens)", zone2Tokens, insertedTokens)
	}

	zone3 := sanitizeDanglingDedupReceipts(snapshot[:part.frozenEnd], snapshot[part.compressEnd:])

	// Build three-zone layout:
	//   Zone 1: snapshot[:part.frozenEnd] copied untouched (byte-identical)
	//   Zone 2: synthetic bridge (if Zone 1 ended with user) + NEW user summary message
	//   Zone 3: sanitized K recent complete rounds
	rebuilt := make([]llm.Message, 0, part.frozenEnd+len(inserted)+len(zone3))
	rebuilt = append(rebuilt, snapshot[:part.frozenEnd]...)
	rebuilt = append(rebuilt, inserted...)
	rebuilt = append(rebuilt, zone3...)

	if !hasValidToolPairs(rebuilt[part.frozenEnd:]) {
		return compactionCallResult{usage: totalUsage}, errors.New("context compaction: invalid tool call pairing after rebuild")
	}

	beforeEst := estimateMessagesTokens(snapshot)
	afterEst := estimateMessagesTokens(rebuilt)
	if afterEst >= beforeEst {
		return compactionCallResult{usage: totalUsage}, fmt.Errorf("context compaction: rebuilt context did not shrink (%d -> %d est tokens)", beforeEst, afterEst)
	}

	return compactionCallResult{
		rebuilt:       rebuilt,
		summary:       summary,
		beforeEst:     beforeEst,
		afterEst:      afterEst,
		frozenEnd:     part.frozenEnd,
		compressEnd:   part.compressEnd,
		insertedCount: len(inserted),
		usage:         totalUsage,
	}, nil
}

func remapInlineReads(reads []InlineRead, frozenEnd, compressEnd, insertedCount int) []InlineRead {
	if len(reads) == 0 {
		return reads
	}
	delta := (frozenEnd + insertedCount) - compressEnd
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
	failed    bool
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
	softRatio    float64
	hardRatio    float64

	compactions         int
	consecutiveFailures int
	cooldownRemaining   int
	generation          int

	mu             sync.Mutex
	pending        *asyncCompactionJob
	unclaimedUsage llm.Usage
	wg             sync.WaitGroup
}

func newCompactionController(client Streamer, cfg RunConfig, frozenEnd, initialCompactions int) *compactionController {
	soft := cfg.CompactionSoftRatio
	if soft <= 0 || soft >= 1 {
		soft = compactionDefaultSoftRatio
	}
	hard := cfg.CompactionHardRatio
	if hard <= 0 || hard >= 1 {
		hard = compactionDefaultHardRatio
	}
	if hard < soft {
		hard = soft
	}
	return &compactionController{
		client:       client,
		cfg:          cfg,
		frozenEnd:    frozenEnd,
		systemTokens: estimateTextTokens(cfg.System),
		softRatio:    soft,
		hardRatio:    hard,
		compactions:  initialCompactions,
	}
}

func (c *compactionController) enabled() bool {
	return c != nil && c.cfg.ContextWindow > 0 && c.client != nil
}

func (c *compactionController) recordFailure() {
	c.consecutiveFailures++
	if c.consecutiveFailures >= compactionMaxConsecutiveFailures {
		c.cooldownRemaining = compactionFailureCooldownTurns
	}
}

func (c *compactionController) advanceCooldown() {
	if c.cooldownRemaining > 0 {
		c.cooldownRemaining--
		if c.cooldownRemaining == 0 {
			c.consecutiveFailures = 0
		}
	}
}

func (c *compactionController) inCooldown() bool {
	return c.cooldownRemaining > 0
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
	if !c.enabled() || c.inCooldown() {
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

	var releaseSlot func()
	if c.cfg.TryAcquireAsyncCompactionSlot != nil {
		releaseSlot = c.cfg.TryAcquireAsyncCompactionSlot()
		if releaseSlot == nil {
			c.mu.Unlock()
			return false
		}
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
		if releaseSlot != nil {
			defer releaseSlot()
		}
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
func (c *compactionController) tryApplyPending(messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats) compactionApplyResult {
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
	return c.consumeFinishedJob(job, messages, inlineReads, compactedReads, compactedPages, logged, stats)
}

func (c *compactionController) waitAndApplyPending(ctx context.Context, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats) compactionApplyResult {
	c.mu.Lock()
	job := c.pending
	c.mu.Unlock()
	if job == nil {
		return compactionApplyResult{}
	}
	select {
	case <-job.done:
		return c.consumeFinishedJob(job, messages, inlineReads, compactedReads, compactedPages, logged, stats)
	case <-ctx.Done():
		job.cancel()
		return compactionApplyResult{}
	}
}

func (c *compactionController) consumeFinishedJob(job *asyncCompactionJob, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats) compactionApplyResult {
	c.mu.Lock()
	if c.pending == job {
		c.pending = nil
	}
	res := job.res
	err := job.err
	c.mu.Unlock()

	if err != nil {
		c.recordFailure()
		log(c.cfg.Logger, "compaction_failed", map[string]any{"mode": "async", "error": err.Error()})
		return compactionApplyResult{failed: true}
	}
	if job.generation != c.generation || len(*messages) < job.snapshotLen || res.frozenEnd != c.frozenEnd || res.compressEnd > job.snapshotLen {
		log(c.cfg.Logger, "compaction_discarded", map[string]any{"reason": "stale_snapshot"})
		return compactionApplyResult{}
	}

	merged := make([]llm.Message, 0, len(res.rebuilt)+(len(*messages)-job.snapshotLen))
	merged = append(merged, res.rebuilt...)
	suffixEst := 0
	if job.snapshotLen < len(*messages) {
		suffix := sanitizeDanglingDedupReceipts(res.rebuilt, (*messages)[job.snapshotLen:])
		suffixEst = estimateMessagesTokens(suffix)
		merged = append(merged, suffix...)
	}
	if !hasValidToolPairs(merged[res.frozenEnd:]) {
		log(c.cfg.Logger, "compaction_discarded", map[string]any{"reason": "invalid_tool_pairs"})
		return compactionApplyResult{}
	}

	c.applyCompacted(merged, res.frozenEnd, res.compressEnd, res.insertedCount, res.beforeEst+suffixEst, res.afterEst+suffixEst, "async", messages, inlineReads, compactedReads, compactedPages, logged, stats)
	return compactionApplyResult{
		applied:   true,
		beforeEst: res.beforeEst + suffixEst,
		afterEst:  res.afterEst + suffixEst,
	}
}

func (c *compactionController) runSync(ctx context.Context, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats) compactionApplyResult {
	if !c.enabled() || c.inCooldown() {
		return compactionApplyResult{}
	}
	part, ok := partitionForCompaction(*messages, c.frozenEnd, compactionKeepRecent, c.cfg.ContextWindow)
	if !ok {
		return compactionApplyResult{}
	}
	res, err := runCompactionCall(ctx, c.client, c.cfg, *messages, part)
	c.addUsage(res.usage)
	if err != nil {
		c.recordFailure()
		log(c.cfg.Logger, "compaction_failed", map[string]any{"mode": "sync", "error": err.Error()})
		return compactionApplyResult{failed: true}
	}
	c.applyCompacted(res.rebuilt, res.frozenEnd, res.compressEnd, res.insertedCount, res.beforeEst, res.afterEst, "sync", messages, inlineReads, compactedReads, compactedPages, logged, stats)
	return compactionApplyResult{
		applied:   true,
		beforeEst: res.beforeEst,
		afterEst:  res.afterEst,
	}
}

func (c *compactionController) applyCompacted(rebuilt []llm.Message, frozenEnd, compressEnd, insertedCount, beforeEst, afterEst int, mode string, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats) {
	beforeLen := len(*messages)
	*compactedReads, *compactedPages = extractZone2Provenance(*messages, frozenEnd, compressEnd, *inlineReads, c.cfg.Tools, *compactedReads, *compactedPages)
	*messages = rebuilt
	*inlineReads = remapInlineReads(*inlineReads, frozenEnd, compressEnd, insertedCount)
	if *logged > frozenEnd {
		*logged = frozenEnd
	}
	c.generation++
	c.compactions++
	c.consecutiveFailures = 0
	c.cooldownRemaining = 0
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

func (c *compactionController) onTurnEnd(ctx context.Context, turn int, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats, lastPromptTokens int, limitReminderUsed bool) compactionTurnOutcome {
	effective := lastPromptTokens
	if !c.enabled() || limitReminderUsed {
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	// First apply any already-finished background compaction non-blockingly.
	if applied := c.tryApplyPending(messages, inlineReads, compactedReads, compactedPages, logged, stats); applied.applied {
		effective = scalePromptTokens(effective, c.systemTokens, applied.beforeEst, applied.afterEst)
		return compactionTurnOutcome{applied: true, effectivePromptTokens: effective}
	} else if applied.failed {
		// Do not immediately stack a second compaction failure in the same turn.
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	if c.inCooldown() {
		c.advanceCooldown()
		return compactionTurnOutcome{effectivePromptTokens: effective}
	}

	hardLimit := int(float64(c.cfg.ContextWindow) * c.hardRatio)
	softLimit := int(float64(c.cfg.ContextWindow) * c.softRatio)

	if effective >= hardLimit {
		if c.hasPending() {
			applied := c.waitAndApplyPending(ctx, messages, inlineReads, compactedReads, compactedPages, logged, stats)
			if applied.applied {
				effective = scalePromptTokens(effective, c.systemTokens, applied.beforeEst, applied.afterEst)
				return compactionTurnOutcome{applied: true, effectivePromptTokens: effective}
			}
			if applied.failed || ctx.Err() != nil || c.inCooldown() {
				return compactionTurnOutcome{effectivePromptTokens: effective}
			}
		}
		if applied := c.runSync(ctx, messages, inlineReads, compactedReads, compactedPages, logged, stats); applied.applied {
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

// onFormatRetry ensures the final-reply format-retry path still honors the 80%
// hard compaction threshold so retries do not overflow the context window.
func (c *compactionController) onFormatRetry(ctx context.Context, messages *[]llm.Message, inlineReads *[]InlineRead, compactedReads *[]CompactedRead, compactedPages *[]ReadPage, logged *int, stats *Stats, lastPromptTokens int) {
	if !c.enabled() {
		return
	}
	if applied := c.tryApplyPending(messages, inlineReads, compactedReads, compactedPages, logged, stats); applied.applied || applied.failed {
		return
	}
	if c.inCooldown() {
		c.advanceCooldown()
		return
	}
	hardLimit := int(float64(c.cfg.ContextWindow) * c.hardRatio)
	if lastPromptTokens < hardLimit {
		return
	}
	if c.hasPending() {
		applied := c.waitAndApplyPending(ctx, messages, inlineReads, compactedReads, compactedPages, logged, stats)
		if applied.applied || applied.failed || ctx.Err() != nil || c.inCooldown() {
			return
		}
	}
	c.runSync(ctx, messages, inlineReads, compactedReads, compactedPages, logged, stats)
}
