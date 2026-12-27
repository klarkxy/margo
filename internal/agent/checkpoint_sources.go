package agent

import (
	"bytes"
	"cmp"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/llm"
)

// Legacy checkpoints computed line bounds before all dependency sources
// were distinguished from the reviewed head. Rebuild them once, using only
// host output handles attached to the originating tool result.
func (s *OutputStore) VerifiedLegacySources(survey []llm.Message, turns map[string]TurnCheckpoint) map[string]ResultSource {
	sources := s.Sources()
	if len(sources) == 0 {
		return sources
	}
	reads := make(map[string]*legacyRead, len(sources))
	for id := range sources {
		reads[id] = &legacyRead{}
	}
	collectLegacyReads(reads, survey)
	for _, turn := range turns {
		collectLegacyReads(reads, turn.Messages)
	}
	for id, src := range sources {
		src.Windows = nil
		r := reads[id]
		if !r.conflict && r.call != nil && (r.call.Name == "read_file" || r.call.Name == "read_files") {
			var path string
			if !src.Unavailable {
				path = s.resultPath(src.payloadID(id))
			}
			src.Windows = sourceWindows(r.call, r.verifiedText(path))
		}
		sources[id] = src
	}
	return sources
}

type legacyRead struct {
	call     *llm.ToolUse
	conflict bool
	pages    []legacyPage
}

type legacyPage struct {
	offset int
	body   string
}

func collectLegacyReads(reads map[string]*legacyRead, messages []llm.Message) {
	for i, msg := range messages {
		if i == 0 || msg.Role != "user" || messages[i-1].Role != "assistant" {
			continue
		}
		calls := make(map[string]*llm.ToolUse)
		for _, p := range messages[i-1].Parts {
			if p.Kind == llm.PartToolUse && p.ToolUse != nil && p.ToolUse.ID != "" {
				calls[p.ToolUse.ID] = p.ToolUse
			}
		}
		for _, p := range msg.Parts {
			result := p.ToolResult
			if p.Kind != llm.PartToolResult || result == nil || result.IsError {
				continue
			}
			call := calls[result.ToolUseID]
			if call == nil {
				continue
			}
			if call.Name == "read_result" {
				id, offset, body, ok := decodeDeliveredPage(call.Args, result.Content)
				if r := reads[id]; ok && r != nil {
					r.pages = append(r.pages, legacyPage{offset, body})
				}
				continue
			}
			text, ok := strings.CutSuffix(result.Content, " offset=0]"+compactedSuffix)
			const marker = "\n[read_result id="
			start := strings.LastIndex(text, marker)
			if !ok || start < 0 {
				continue
			}
			if r := reads[text[start+len(marker):]]; r != nil {
				// Shared survey history may repeat the same call in several turns.
				if prev := r.call; prev != nil && (prev.ID != call.ID || prev.Name != call.Name || !bytes.Equal(prev.Args, call.Args)) {
					r.conflict = true
				}
				r.call = call
			}
		}
	}
}

// Without a payload only a contiguous, consistent prefix starting at
// byte zero can establish the header and any dependency source notes.
// sourceWindows still requires complete numbered lines. The recheck
// tracker independently requires delivery of each cited byte range.
func (r *legacyRead) verifiedText(path string) string {
	var data []byte
	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return ""
		}
		defer f.Close()
		data, err = io.ReadAll(io.LimitReader(f, maxToolResult+1))
		if err != nil || len(data) > maxToolResult {
			return ""
		}
	}
	slices.SortFunc(r.pages, func(a, b legacyPage) int { return cmp.Compare(a.offset, b.offset) })
	for _, page := range r.pages {
		if page.offset > len(data) {
			if path != "" {
				return ""
			}
			break
		}
		overlap := min(len(data)-page.offset, len(page.body))
		if string(data[page.offset:page.offset+overlap]) != page.body[:overlap] {
			return ""
		}
		if overlap < len(page.body) {
			if path != "" {
				return ""
			}
			data = append(data, page.body[overlap:]...)
		}
	}
	return string(data)
}
