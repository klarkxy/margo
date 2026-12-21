package agent

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/llm"
)

const (
	compactedSuffix  = "\n[compacted]" + hardTruncatedSuffix
	ProgramOutputCap = 8 << 20
	ModelOutputCap   = 64 << 10
	maxToolResult    = 16 << 20
)

// OutputStore owns only results produced by this review. Model input never becomes a path.
type OutputStore struct {
	Dir   string
	Head  string
	files sync.Map // opaque ID -> savedResult
}

func (*OutputStore) Name() string   { return "read_result" }
func (*OutputStore) ReadOnly() bool { return true }
func (*OutputStore) Description() string {
	return "Read a saved tool result from this review. Start at byte offset 0. Returns JSON with body and next_offset (byte offset or null at EOF)."
}
func (*OutputStore) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string"},"offset":{"type":"integer","minimum":0}}}`)
}

func (s *OutputStore) Close() {
	s.files.Range(func(key, value any) bool {
		s.files.Delete(key)
		os.Remove(value.(savedResult).name)
		return true
	})
}

func (s *OutputStore) save(ctx context.Context, call *llm.ToolUse, text string) string {
	if s.Dir == "" || ctx.Err() != nil {
		return ""
	}
	f, err := os.CreateTemp(s.Dir, "result-*")
	if err != nil {
		return ""
	}
	_, err = f.WriteString(text)
	if closeErr := f.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
		os.Remove(f.Name())
		return ""
	}
	id := rand.Text()
	s.files.Store(id, savedResult{f.Name(), s.Head, sourceWindows(call, text)})
	return id
}

func (s *OutputStore) Call(ctx context.Context, raw json.RawMessage) (string, error) {
	return s.readPage(ctx, raw, ModelOutputCap, nil)
}

func (s *OutputStore) readPage(ctx context.Context, raw json.RawMessage, limit int, delivered *ReadPage) (string, error) {
	var a struct {
		ID     string `json:"id"`
		Offset int64  `json:"offset"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	name, ok := s.files.Load(a.ID)
	unavailable := errors.New("result unavailable; repeat the original tool call")
	if !ok {
		return "", unavailable
	}
	saved := name.(savedResult)
	f, err := os.Open(saved.name)
	if err != nil {
		return "", unavailable
	}
	defer f.Close()
	if a.Offset < 0 || a.Offset >= maxToolResult {
		return "", errors.New("invalid byte offset")
	}
	buf := make([]byte, limit+1)
	n, err := f.ReadAt(buf, a.Offset)
	if err != nil && err != io.EOF {
		return "", unavailable
	}
	if n == 0 || !utf8.RuneStart(buf[0]) {
		return "", errors.New("invalid byte offset")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	text := string(buf[:n])
	// JSON escaping can expand the body. Fit the serialized envelope before advancing the source cursor.
	const envelope = len(`{"body":"","next_offset":16777216}`)
	size := max(1, limit-envelope)
	for end := trimIncompleteUTF8(text, min(size, n)); end > 0; end = trimIncompleteUTF8(text, end/2) {
		page := struct {
			Body string `json:"body"`
			Next *int64 `json:"next_offset"`
		}{Body: text[:end]}
		if end < n {
			next := a.Offset + int64(end)
			page.Next = &next
		}
		encoded, err := json.Marshal(page)
		if err != nil {
			return "", err
		}
		if len(encoded) <= limit {
			if delivered != nil {
				*delivered = ReadPage{a.ID, saved.head, int(a.Offset), int(a.Offset) + end, saved.windows}
			}
			return string(encoded), nil
		}
	}
	return "", errors.New("output budget too small for a result page")
}

func (cfg RunConfig) outputLimit() int {
	if cfg.ToolOutputCap <= 0 {
		return ModelOutputCap
	}
	return min(cfg.ToolOutputCap, ModelOutputCap)
}

func modelOutput(ctx context.Context, cfg RunConfig, call *llm.ToolUse, out string) llm.Part {
	if len(out) > maxToolResult {
		return toolResultPart(*call, "tool result exceeds 16 MiB; request a smaller range", true)
	}
	if strings.IndexByte(out, 0) >= 0 {
		return toolResultPart(*call, "binary output omitted", true)
	}
	if !utf8.ValidString(out) {
		out = strings.ToValidUTF8(out, "�")
	}
	if len(out) > maxToolResult {
		return toolResultPart(*call, "tool result exceeds 16 MiB; request a smaller range", true)
	}
	full := out
	if len(out) > ProgramOutputCap {
		out = compactText(out, ProgramOutputCap)
	}
	limit := cfg.outputLimit()
	if len(out) <= limit {
		return toolResultPart(*call, out, false)
	}
	if limit <= len(compactedSuffix) {
		return toolResultPart(*call, out[:trimIncompleteUTF8(out, limit)], false)
	}
	hint := compactedSuffix
	if store, ok := findTool(cfg.Tools, "read_result").(*OutputStore); ok && limit > 128 {
		if id := store.save(ctx, call, full); id != "" {
			hint = "\n[read_result id=" + id + " offset=0]" + compactedSuffix
		} else {
			hint = "\n[save failed; request a smaller range]" + compactedSuffix
		}
	}

	if err := ctx.Err(); err != nil {
		return toolResultPart(*call, err.Error(), true)
	}
	return toolResultPart(*call, compactOutput(out, limit-len(hint))+hint, false)
}
