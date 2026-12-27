package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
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
	Dir        string
	Head       string
	checkpoint string
	saveMu     sync.Mutex
	files      sync.Map // opaque ID -> savedResult
}

func (*OutputStore) Name() string   { return "read_result" }
func (*OutputStore) ReadOnly() bool { return true }
func (*OutputStore) Description() string {
	return "Read a saved tool result from this review. Start at byte offset 0. Returns JSON with body and next_offset (byte offset or null at EOF)."
}
func (*OutputStore) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string"},"offset":{"type":"integer","minimum":0}}}`)
}

func (s *OutputStore) Close() { s.CloseKeeping(nil) }

func (s *OutputStore) CloseKeeping(retained map[string]ResultSource) {
	s.files.Range(func(key, value any) bool {
		s.files.Delete(key)
		if _, keep := retained[key.(string)]; !keep && value.(savedResult).name != "" {
			os.Remove(value.(savedResult).name)
		}
		return true
	})
}

func deterministicResultID(head string, call *llm.ToolUse, text string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, head)
	_, _ = h.Write([]byte{0})
	if call != nil {
		_, _ = io.WriteString(h, call.Name)
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(call.Args)
	}
	_, _ = h.Write([]byte{0})
	_, _ = io.WriteString(h, text)
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(h.Sum(nil)[:20])
}

func (s *OutputStore) save(ctx context.Context, call *llm.ToolUse, text string) string {
	if s.Dir == "" || ctx.Err() != nil {
		return ""
	}
	windows := sourceWindows(call, text)
	id := deterministicResultID(s.Head, call, text)
	if existing, ok := s.files.Load(id); ok {
		if saved := existing.(savedResult); saved.name != "" {
			return id
		}
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	if ctx.Err() != nil {
		return ""
	}
	if existing, ok := s.files.Load(id); ok {
		if saved := existing.(savedResult); saved.name != "" {
			return id
		}
	}
	if s.checkpoint == "" {
		f, err := os.CreateTemp(s.Dir, "result-*")
		if err != nil {
			return ""
		}
		targetPath := f.Name()
		_, err = f.WriteString(text)
		if closeErr := f.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
			os.Remove(targetPath)
			return ""
		}
		s.files.Store(id, savedResult{name: targetPath, head: s.Head, windows: windows})
		return id
	}
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return ""
	}
	targetPath := s.resultPath(id)
	if info, err := os.Lstat(targetPath); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(text)) {
		s.files.Store(id, savedResult{name: targetPath, head: s.Head, windows: windows})
		return id
	}
	tmp, err := os.CreateTemp(s.Dir, s.checkpoint+".tmp-*")
	if err != nil {
		return ""
	}
	tmpPath := tmp.Name()
	_, err = tmp.WriteString(text)
	if closeErr := tmp.Close(); err != nil || closeErr != nil || ctx.Err() != nil {
		os.Remove(tmpPath)
		return ""
	}
	if err := os.Chmod(tmpPath, 0600); err != nil {
		_ = err
	}
	if linkErr := os.Link(tmpPath, targetPath); linkErr == nil {
		os.Remove(tmpPath)
	} else if errors.Is(linkErr, os.ErrExist) {
		os.Remove(tmpPath)
		info, statErr := os.Lstat(targetPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != int64(len(text)) {
			return ""
		}
	} else if renameErr := os.Rename(tmpPath, targetPath); renameErr != nil {
		os.Remove(tmpPath)
		info, statErr := os.Lstat(targetPath)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != int64(len(text)) {
			return ""
		}
	}
	s.files.Store(id, savedResult{name: targetPath, head: s.Head, windows: windows})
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
	if saved.name == "" {
		return "", unavailable
	}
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
	return modelOutputWithLimit(ctx, cfg, call, out, cfg.outputLimit())
}

func modelOutputWithLimit(ctx context.Context, cfg RunConfig, call *llm.ToolUse, out string, limit int) llm.Part {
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
	if limit <= 0 {
		limit = cfg.outputLimit()
	}
	if len(out) <= limit {
		return toolResultPart(*call, out, false)
	}
	if limit <= len(compactedSuffix) {
		return toolResultPart(*call, out[:trimIncompleteUTF8(out, limit)], false)
	}
	hint := compactedSuffix
	if store, ok := findTool(cfg.Tools, "read_result").(*OutputStore); ok && limit > 128 {
		id := store.save(ctx, call, full)
		if id != "" {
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

// ResultSource keeps host file paths out of checkpoint data. Only host-issued result IDs
// are resolved inside the checkpoint directory.
type ResultSource struct {
	CopyID      string       `json:"copy_id,omitempty"`     // Private payload for a v7 import without hard links.
	Unavailable bool         `json:"unavailable,omitempty"` // Evidence only, even if a file appears later.
	Head        string       `json:"head"`
	Windows     []ReadWindow `json:"windows,omitempty"`
}

func (src ResultSource) payloadID(id string) string {
	if src.CopyID != "" {
		return src.CopyID
	}
	return id
}

func (s *OutputStore) resultPath(id string) string {
	return filepath.Join(s.Dir, s.checkpoint+"."+id+".tmp")
}

func validResultID(id string) bool {
	return len(id) >= 26 && len(id) <= 64 && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

func ResumeOutputs(dir, key, head string, sources map[string]ResultSource) *OutputStore {
	s := &OutputStore{Dir: dir, Head: head, checkpoint: key}
	for id, src := range sources {
		if src.Head != head || !validResultID(id) || !validResultID(src.payloadID(id)) {
			continue
		}
		name := s.resultPath(src.payloadID(id))
		if info, err := os.Lstat(name); src.Unavailable || err != nil || !info.Mode().IsRegular() || info.Size() > maxToolResult {
			// History can still establish delivered evidence after the payload expires.
			name = ""
		}
		s.files.Store(id, savedResult{name: name, head: head, windows: src.Windows, copyID: src.CopyID})
	}
	return s
}

// ReferencesFoldedDiff recognizes the read_file/read_files and grep
// shorthands. Partial previews may lack a header, so an unknown path is
// unsafe when a smaller window has hidden parts of the diff.
func ReferencesFoldedDiff(text string, folded map[string]bool) bool {
	const read = "[Same as diff: head lines "
	const grep = "[Matches in diff at head lines "
	if len(folded) == 0 || !strings.Contains(text, read) && !strings.Contains(text, grep) {
		return false
	}
	var path string
	header := true
	compacted := strings.HasSuffix(text, compactedSuffix)
	for line := range strings.Lines(text) {
		// The gap in a head/tail preview can swallow a file boundary.
		// A fragment on either side cannot establish a new header.
		if compacted && strings.Contains(line, "…") {
			path, header = "", false
			if strings.Contains(line, read) || strings.Contains(line, grep) {
				return true
			}
			continue
		}
		switch {
		case strings.Contains(line, read), strings.Contains(line, grep):
			if path == "" || folded[path] {
				return true
			}
		case strings.HasPrefix(line, "File "):
			path, _ = strconv.Unquote(strings.TrimSpace(line[len("File "):]))
		case strings.HasPrefix(line, "=== ["):
			path, header = "", true
			continue
		case header && strings.HasPrefix(line, "[adjusted:"):
			continue
		case header:
			// A numbered source line can itself end in a fake read header.
			path, _, _, _, _ = parseReadHeader(line)
		}
		header = false
	}
	return false
}

// Check only validated, bounded payloads on a window reduction. The
// transcript's head/tail preview can omit a shorthand in the middle.
// Unavailable sources still attest to pages that were already delivered.
func (s *OutputStore) SourcesAfterFolding(folded map[string]bool) map[string]ResultSource {
	sources := s.Sources()
	for id, source := range sources {
		if source.Unavailable {
			continue
		}
		data, err := os.ReadFile(s.resultPath(source.payloadID(id)))
		if err != nil || ReferencesFoldedDiff(string(data), folded) {
			source.Unavailable = true
			sources[id] = source
		}
	}
	return sources
}

func (s *OutputStore) Sources() map[string]ResultSource {
	sources := make(map[string]ResultSource)
	s.files.Range(func(key, value any) bool {
		saved := value.(savedResult)
		sources[key.(string)] = ResultSource{Head: saved.head, Windows: saved.windows, CopyID: saved.copyID, Unavailable: saved.name == ""}
		return true
	})
	return sources
}

func DeleteResults(dir, key string, sources map[string]ResultSource) {
	s := OutputStore{Dir: dir, checkpoint: key}
	for id, src := range sources {
		if validResultID(id) && validResultID(src.payloadID(id)) {
			os.Remove(s.resultPath(src.payloadID(id)))
		}
	}
}

// Replay only the bytes actually returned in a completed turn, never the preview.
func (s *OutputStore) DeliveredPage(args json.RawMessage, content string) (ReadPage, bool) {
	id, offset, body, ok := decodeDeliveredPage(args, content)
	if !ok {
		return ReadPage{}, false
	}
	v, ok := s.files.Load(id)
	if !ok {
		return ReadPage{}, false
	}
	saved := v.(savedResult)
	return ReadPage{id, saved.head, offset, offset + len(body), saved.windows}, true
}

func decodeDeliveredPage(args json.RawMessage, content string) (string, int, string, bool) {
	var request struct {
		ID     string
		Offset int
	}
	var frame struct{ Body string }
	if json.Unmarshal(args, &request) != nil || json.Unmarshal([]byte(content), &frame) != nil || len(frame.Body) == 0 || request.Offset < 0 || request.Offset > maxToolResult-len(frame.Body) {
		return "", 0, "", false
	}
	return request.ID, request.Offset, frame.Body, true
}
