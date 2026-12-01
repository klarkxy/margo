package structured

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kaptinlin/jsonrepair"
)

func Parse(text string, schema json.RawMessage) (raw json.RawMessage, repaired bool, err error) {
	trimmed := strings.TrimSpace(text)
	if json.Valid([]byte(trimmed)) {
		raw = json.RawMessage(trimmed)
	} else {
		candidate := extractCandidate(trimmed)
		if json.Valid([]byte(candidate)) {
			raw = json.RawMessage(candidate)
			repaired = true
		} else {
			fixed, repairErr := jsonrepair.Repair(candidate)
			if repairErr != nil {
				return nil, false, fmt.Errorf("final reply is not valid JSON: %v", repairErr)
			}
			if !json.Valid([]byte(strings.TrimSpace(fixed))) {
				return nil, false, fmt.Errorf("final reply is not valid JSON after repair")
			}
			raw = json.RawMessage(strings.TrimSpace(fixed))
			repaired = true
		}
	}
	if err := Validate(raw, schema); err != nil {
		return raw, repaired, err
	}
	return raw, repaired, nil
}

func extractCandidate(text string) string {
	if fenced := fencedBlock(text); fenced != "" {
		return fenced
	}
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start >= 0 && end > start {
		return text[start : end+1]
	}
	return text
}

func fencedBlock(text string) string {
	searchFrom := 0
	for {
		startRel := strings.Index(text[searchFrom:], "```")
		if startRel < 0 {
			return ""
		}
		start := searchFrom + startRel
		lineEndRel := strings.IndexByte(text[start:], '\n')
		if lineEndRel < 0 {
			return ""
		}
		lineEnd := start + lineEndRel
		lang := strings.TrimSpace(strings.TrimPrefix(text[start:lineEnd], "```"))
		if lang == "" || strings.EqualFold(lang, "json") {
			endRel := strings.Index(text[lineEnd+1:], "```")
			if endRel < 0 {
				return ""
			}
			return strings.TrimSpace(text[lineEnd+1 : lineEnd+1+endRel])
		}
		searchFrom = lineEnd + 1
	}
}
