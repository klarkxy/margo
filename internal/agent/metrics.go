package agent

import (
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

const (
	dedupReceiptPrefix     = "[Unchanged in context:"
	metricsBaseReadPrefix  = "base version of "
	metricsHardTruncSuffix = "\n[output truncated]\n"
)

// ReadRecord captures normalized read telemetry for a single file entry inside
// a batch read_files call.
type ReadRecord struct {
	Path         string
	Base         bool
	Outline      bool
	Start        int
	End          int
	FullFile     bool
	IsError      bool
	RangeSwapped bool
	DedupHit     bool
	WholeReceipt bool
	ResultBytes  int
}

// ToolCallRecord captures decoupled per-tool telemetry extracted from a single
// tool invocation and its result, without depending on internal/tools internals.
type ToolCallRecord struct {
	Name         string
	Args         json.RawMessage
	IsError      bool
	Duration     time.Duration
	DedupHit     bool // Whole-result or inline read receipt.
	WholeReceipt bool
	ResultBytes  int
	ZeroMatch    bool   // grep content/files/count with 0 hits
	ReadPath     string // extracted from read_file/read_base_file/read_files args
	ReadStart    int
	ReadEnd      int
	ReadFullFile bool // true when a whole-file read had no explicit line range
	Outline      bool
	RangeSwapped bool // raw args had end_line > 0 && end_line < start_line
	BatchReads   []ReadRecord
}

// TurnEvent describes one completed agent LLM + tool turn for telemetry observers.
type TurnEvent struct {
	Turn                  int
	QueuedWait            time.Duration
	TTFT                  time.Duration
	ActiveDuration        time.Duration
	ToolDuration          time.Duration
	RequestStart          time.Time // when this turn's LLM request began
	ResponseEnd           time.Time // when this turn's LLM stream completed (before tool execution)
	Usage                 llm.Usage
	PromptTokens          int // usage.UncachedInput + usage.CacheRead + usage.CacheWrite
	EstimatedPromptTokens int // fallback when PromptTokens == 0
	ToolCalls             []ToolCallRecord
	StopReason            StopReason
	FinalIssue            string // A final reply rejected before the task's validator could run.
	InjectedCause         string // e.g. limit_reminder, format_retry, search_checkpoint, peer_sibling, soft_turn, safety_fuse
	WireFingerprint       *llm.WireFingerprint
	Timestamp             time.Time
}

// Observer receives per-turn telemetry from an agent run. Implementations must
// be safe for concurrent use if shared across agents.
type Observer interface {
	OnTurn(TurnEvent)
}

// StreamObserver is optional. Stream failures and backoff are independent
// of completed turns, even when a run ends without an assistant message.
type StreamObserver interface {
	OnStreamMetrics(StreamMetrics)
}

// StreamMetrics includes the last failed attempt. RetryWaitMs measures actual
// backoff (including interrupted waits), while Retries counts requests started.
type StreamMetrics struct {
	IdleBeforeHeaders StreamIdleMetrics `json:"idle_before_headers,omitzero"`
	IdleBeforeOutput  StreamIdleMetrics `json:"idle_before_output,omitzero"`
	IdleAfterOutput   StreamIdleMetrics `json:"idle_after_output,omitzero"`
	Retries           int               `json:"retries"`
	RetryWaitMs       int64             `json:"retry_wait_ms"`
}

type StreamIdleMetrics struct {
	Count       int   `json:"count"`
	RetryWaitMs int64 `json:"retry_wait_ms"`
}

func (m *StreamMetrics) Add(other StreamMetrics) {
	m.IdleBeforeHeaders.add(other.IdleBeforeHeaders)
	m.IdleBeforeOutput.add(other.IdleBeforeOutput)
	m.IdleAfterOutput.add(other.IdleAfterOutput)
	m.Retries += other.Retries
	m.RetryWaitMs += other.RetryWaitMs
}

func (m *StreamIdleMetrics) add(other StreamIdleMetrics) {
	m.Count += other.Count
	m.RetryWaitMs += other.RetryWaitMs
}

// ObserverFunc adapts a plain function to Observer.
type ObserverFunc func(TurnEvent)

func (f ObserverFunc) OnTurn(ev TurnEvent) {
	if f != nil {
		f(ev)
	}
}

type metricsRangeArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	EndLine   *int   `json:"end_line"`
	Outline   bool   `json:"outline"`
	Base      bool   `json:"base"`
}

type metricsBatchReadArgs struct {
	Files []metricsRangeArgs `json:"files"`
}

// IsDedupReceipt reports whether content is an unchanged-in-context dedup stub.
func IsDedupReceipt(content string) bool {
	return strings.HasPrefix(strings.TrimSpace(content), dedupReceiptPrefix)
}

func containsReadReceipt(s string) bool {
	if IsDedupReceipt(s) {
		return true
	}
	for line := range strings.Lines(s) {
		if strings.HasPrefix(line, dedupReceiptPrefix) {
			if _, _, ok := parseDedupReceiptSpan(line); ok {
				return true
			}
		}
	}
	return false
}

// IsZeroMatchGrepResult reports whether a non-error grep tool output represents
// zero matches across content, files, or count modes.
func IsZeroMatchGrepResult(content string) bool {
	rest := strings.TrimSpace(content)
	if rest == "" {
		return true
	}
	for len(rest) > 0 {
		line := rest
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = ""
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "[adjusted:") {
			continue
		}
		return strings.HasPrefix(line, "Found 0 matches ") || strings.HasPrefix(line, "Found 0 files ")
	}
	return true
}

// ExtractToolCallRecords derives decoupled ToolCallRecords from a turn's raw
// tool calls, tool results, and optional per-call durations.
func ExtractToolCallRecords(calls []*llm.ToolUse, results []llm.Part, durations []time.Duration) []ToolCallRecord {
	if len(calls) == 0 {
		return nil
	}
	byID := make(map[string]*llm.ToolResult, len(results))
	for _, p := range results {
		if p.Kind == llm.PartToolResult && p.ToolResult != nil && p.ToolResult.ToolUseID != "" {
			byID[p.ToolResult.ToolUseID] = p.ToolResult
		}
	}

	out := make([]ToolCallRecord, 0, len(calls))
	for i, call := range calls {
		if call == nil {
			continue
		}
		var tr *llm.ToolResult
		if call.ID != "" {
			tr = byID[call.ID]
		}
		if tr == nil && i < len(results) && results[i].Kind == llm.PartToolResult {
			tr = results[i].ToolResult
		}

		rec := ToolCallRecord{
			Name: call.Name,
			Args: append(json.RawMessage(nil), call.Args...),
		}
		if i < len(durations) && durations[i] > 0 {
			rec.Duration = durations[i]
		}
		content := ""
		if tr != nil {
			rec.IsError = tr.IsError
			content = tr.Content
			rec.ResultBytes = len(content)
		}

		switch call.Name {
		case "grep":
			if !rec.IsError && tr != nil {
				rec.ZeroMatch = IsZeroMatchGrepResult(content)
			}
		case "read_file", "read_base_file":
			populateSingleReadRecord(&rec, call.Args, content, rec.IsError)
		case "read_files":
			populateBatchReadRecord(&rec, call.Args, content, rec.IsError)
		case "blame", "file_stats":
			var a metricsRangeArgs
			if json.Unmarshal(call.Args, &a) == nil {
				rec.RangeSwapped = isRangeSwapped(a.StartLine, a.EndLine)
			}
		}

		out = append(out, rec)
	}
	return out
}

func isRangeSwapped(start, end *int) bool {
	if start == nil || end == nil {
		return false
	}
	return *end > 0 && *end < *start
}

func normalizeMetricsPath(raw string) string {
	if raw == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	s := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" || cleaned == "." {
		return ""
	}
	return cleaned
}

func populateSingleReadRecord(rec *ToolCallRecord, rawArgs json.RawMessage, content string, isError bool) {
	var a metricsRangeArgs
	if json.Unmarshal(rawArgs, &a) == nil {
		rec.ReadPath = normalizeMetricsPath(a.Path)
		rec.Outline = a.Outline
		rec.RangeSwapped = isRangeSwapped(a.StartLine, a.EndLine)
		applyReadSpan(&rec.ReadStart, &rec.ReadEnd, &rec.ReadFullFile, a.StartLine, a.EndLine, content, isError)
	}
	if !isError && containsReadReceipt(content) {
		rec.DedupHit = true
		rec.WholeReceipt = IsDedupReceipt(content)
	}
	if rec.ReadPath == "" && !isError {
		if prefix, _, _, _, ok := parseMetricsReadHeader(content); ok {
			prefix = strings.TrimPrefix(prefix, metricsBaseReadPrefix)
			rec.ReadPath = normalizeMetricsPath(prefix)
		}
	}
}

func populateBatchReadRecord(rec *ToolCallRecord, rawArgs json.RawMessage, content string, isError bool) {
	var batch metricsBatchReadArgs
	if json.Unmarshal(rawArgs, &batch) != nil || len(batch.Files) == 0 {
		return
	}
	var sections []string
	if !isError {
		if parsed, ok := splitMetricsBatchSections(content, len(batch.Files)); ok {
			sections = parsed
		}
	}
	reads := make([]ReadRecord, 0, len(batch.Files))
	for i, item := range batch.Files {
		sec := ""
		if i < len(sections) {
			sec = sections[i]
		}
		swapped := isRangeSwapped(item.StartLine, item.EndLine)
		itemErr := isError || (sec != "" && isBatchSectionError(sec))
		dedup := !itemErr && sec != "" && containsReadReceipt(sec)
		rr := ReadRecord{
			Path:         normalizeMetricsPath(item.Path),
			Base:         item.Base,
			Outline:      item.Outline,
			IsError:      itemErr,
			RangeSwapped: swapped,
			DedupHit:     dedup,
			WholeReceipt: dedup && IsDedupReceipt(sec),
			ResultBytes:  len(sec),
		}
		applyReadSpan(&rr.Start, &rr.End, &rr.FullFile, item.StartLine, item.EndLine, sec, itemErr)
		if rr.Path == "" && !itemErr && sec != "" {
			if prefix, _, _, _, ok := parseMetricsReadHeader(sec); ok {
				prefix = strings.TrimPrefix(prefix, metricsBaseReadPrefix)
				rr.Path = normalizeMetricsPath(prefix)
			}
		}
		if swapped {
			rec.RangeSwapped = true
		}
		if dedup {
			rec.DedupHit = true
		}
		reads = append(reads, rr)
	}
	rec.BatchReads = reads
	if len(reads) == 1 {
		rec.ReadPath = reads[0].Path
		rec.ReadStart = reads[0].Start
		rec.ReadEnd = reads[0].End
		rec.ReadFullFile = reads[0].FullFile
		rec.Outline = reads[0].Outline
	}
}

func applyReadSpan(startOut, endOut *int, fullFileOut *bool, startArg, endArg *int, content string, isError bool) {
	hasExplicitRange := startArg != nil || endArg != nil
	if startArg != nil && endArg != nil && *startArg > 0 && *endArg > 0 {
		s, e := *startArg, *endArg
		if e < s {
			s, e = e, s
		}
		*startOut = s
		*endOut = e
		return
	}
	if !isError && content != "" {
		if _, first, last, total, ok := parseMetricsReadHeader(content); ok {
			*startOut = first
			*endOut = last
			if !hasExplicitRange && first == 1 && last == total {
				*fullFileOut = true
			}
			return
		}
		if first, last, ok := parseDedupReceiptSpan(content); ok {
			*startOut = first
			*endOut = last
			return
		}
	}
	if startArg != nil && *startArg > 0 {
		*startOut = *startArg
	}
	if endArg != nil && *endArg > 0 {
		*endOut = *endArg
		if *startOut == 0 {
			*startOut = 1
		}
	}
}

func parseMetricsReadHeader(content string) (prefix string, first, last, total int, ok bool) {
	if strings.HasSuffix(content, metricsHardTruncSuffix) {
		return "", 0, 0, 0, false
	}
	rest := content
	for len(rest) > 0 {
		line := rest
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = ""
		}
		if strings.HasPrefix(line, "[adjusted:") {
			continue
		}
		if strings.HasPrefix(line, dedupReceiptPrefix) {
			return "", 0, 0, 0, false
		}
		const marker = " (lines "
		idx := strings.LastIndex(line, marker)
		if idx <= 0 || !strings.HasSuffix(line, ")") {
			return "", 0, 0, 0, false
		}
		prefix = line[:idx]
		if strings.HasSuffix(prefix, " [outline]") {
			return "", 0, 0, 0, false
		}
		span := line[idx+len(marker) : len(line)-1]
		rangePart, totalPart, hasOf := strings.Cut(span, " of ")
		if !hasOf {
			return "", 0, 0, 0, false
		}
		firstStr, lastStr, hasDash := strings.Cut(rangePart, "-")
		if !hasDash {
			return "", 0, 0, 0, false
		}
		f, err1 := strconv.Atoi(firstStr)
		l, err2 := strconv.Atoi(lastStr)
		tot, err3 := strconv.Atoi(totalPart)
		if err1 != nil || err2 != nil || err3 != nil || f < 1 || l < f || tot < l {
			return "", 0, 0, 0, false
		}
		return prefix, f, l, tot, true
	}
	return "", 0, 0, 0, false
}

// parseDedupReceiptSpan extracts the requested line span from:
// "[Unchanged in context: foo.go lines 10-30 (of 200 lines) are identical ...]"
func parseDedupReceiptSpan(content string) (first, last int, ok bool) {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, dedupReceiptPrefix) {
		return 0, 0, false
	}
	const marker = " lines "
	end := strings.LastIndex(trimmed, " (of ")
	if end < 0 {
		return 0, 0, false
	}
	idx := strings.LastIndex(trimmed[:end], marker)
	if idx < 0 {
		return 0, 0, false
	}
	rest := trimmed[idx+len(marker):]
	span, _, hasSpace := strings.Cut(rest, " ")
	if !hasSpace {
		return 0, 0, false
	}
	firstStr, lastStr, hasDash := strings.Cut(span, "-")
	if !hasDash {
		return 0, 0, false
	}
	f, err1 := strconv.Atoi(firstStr)
	l, err2 := strconv.Atoi(lastStr)
	if err1 != nil || err2 != nil || f < 1 || l < f {
		return 0, 0, false
	}
	return f, l, true
}

func splitMetricsBatchSections(content string, count int) ([]string, bool) {
	if count <= 0 {
		return nil, false
	}
	firstHeader := fmt.Sprintf("=== [1/%d] ===\n", count)
	if !strings.HasPrefix(content, firstHeader) {
		return nil, false
	}
	sections := make([]string, count)
	pos := len(firstHeader)
	for i := 2; i <= count; i++ {
		marker := fmt.Sprintf("\n=== [%d/%d] ===\n", i, count)
		idx := strings.Index(content[pos:], marker)
		if idx < 0 {
			return nil, false
		}
		sections[i-2] = content[pos : pos+idx+1]
		pos += idx + len(marker)
	}
	sections[count-1] = content[pos:]
	if count > 1 && strings.Contains(sections[count-1], fmt.Sprintf("\n=== [%d/%d] ===\n", count, count)) {
		return nil, false
	}
	return sections, true
}

// isBatchSectionError reports whether a single read_files batch section
// represents a per-item failure formatted as "<label> [error: ...]" (optionally
// preceded by "[adjusted: ...]" lines).
func isBatchSectionError(content string) bool {
	rest := content
	for len(rest) > 0 {
		line := rest
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = ""
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "[adjusted:") {
			continue
		}
		if strings.HasPrefix(trimmed, dedupReceiptPrefix) {
			return false
		}
		if _, _, _, _, ok := parseMetricsReadHeader(trimmed); ok {
			return false
		}
		return strings.HasPrefix(trimmed, "[error: ") || strings.Contains(trimmed, " [error: ")
	}
	return false
}
