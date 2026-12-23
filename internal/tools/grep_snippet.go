package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxGrepSnippetBytes = 512
	grepEllipsis        = "..."
	grepSnippetNote     = "[note: long matching lines show a centered snippet around the match]\n"
)

// centerGrepSnippet bounds a long matching line to at most maxBytes bytes,
// centered around the 1-based byte column and match length on valid UTF-8
// rune boundaries. Short lines (<= maxBytes) are returned unchanged.
func centerGrepSnippet(text string, column, matchLen, maxBytes int) (string, int, bool) {
	if maxBytes <= 0 {
		return "", 0, text != ""
	}
	if len(text) <= maxBytes {
		return text, column, false
	}
	first := 0
	if column > 0 {
		first = min(column-1, len(text))
		for first > 0 && !utf8.RuneStart(text[first]) {
			first--
		}
	}
	width := max(0, matchLen)
	if first+width > len(text) {
		width = len(text) - first
	}
	if maxBytes <= len(grepEllipsis)*2 {
		start := first
		end := trimIncompleteUTF8(text, min(len(text), start+maxBytes))
		if end <= start && start > 0 {
			start = 0
			end = trimIncompleteUTF8(text, min(len(text), maxBytes))
		}
		newCol := 0
		if column > 0 && first >= start && first <= end {
			newCol = first - start + 1
		}
		return text[start:end], newCol, true
	}

	inner := maxBytes - len(grepEllipsis)*2
	span := min(width, inner)
	half := (inner - span) / 2
	start := first - half
	end := start + inner
	if start <= 0 {
		start = 0
		end = min(len(text), maxBytes-len(grepEllipsis))
	} else if end >= len(text) {
		end = len(text)
		start = max(0, len(text)-(maxBytes-len(grepEllipsis)))
	}
	for start < first && start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	if end < len(text) {
		end = trimIncompleteUTF8(text, end)
	}
	if end < start {
		end = start
	}
	prefix := ""
	if start > 0 {
		prefix = grepEllipsis
	}
	suffix := ""
	if end < len(text) {
		suffix = grepEllipsis
	}
	maxBody := maxBytes - len(prefix) - len(suffix)
	if end-start > maxBody {
		end = start + maxBody
		if end < len(text) {
			end = trimIncompleteUTF8(text, end)
		}
		if end < start {
			end = start
		}
	}
	out := prefix + text[start:end] + suffix
	newCol := 0
	if column > 0 && first >= start && first <= end {
		newCol = len(prefix) + (first - start) + 1
	}
	return out, newCol, true
}

func windowGrepPage(page []grepUnit) ([]grepUnit, []bool) {
	if len(page) == 0 {
		return page, nil
	}
	out := make([]grepUnit, len(page))
	excerpted := make([]bool, len(page))
	for i, u := range page {
		entries := make([]grepEntry, len(u.entries))
		copy(entries, u.entries)
		for j := range entries {
			e := &entries[j]
			if !e.match || e.binary || len(e.text) <= maxGrepSnippetBytes {
				continue
			}
			snippet, newCol, clipped := centerGrepSnippet(e.text, e.column, e.matchLen, maxGrepSnippetBytes)
			if clipped {
				e.text = snippet
				e.column = newCol
				if e.matchLen > len(snippet) {
					e.matchLen = len(snippet)
				}
				excerpted[i] = true
			}
		}
		u.entries = entries
		out[i] = u
	}
	return out, excerpted
}

func compileGrepRegex(pattern string, ignoreCase bool) *regexp.Regexp {
	if ignoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil
	}
	return re
}

func locateGrepMatch(re *regexp.Regexp, text string, col int) (int, int) {
	if re == nil {
		return col, 0
	}
	if col > 0 && col-1 <= len(text) {
		if loc := re.FindStringIndex(text[col-1:]); loc != nil && loc[0] == 0 {
			return col, loc[1] - loc[0]
		}
		return col, 0
	}
	if loc := re.FindStringIndex(text); loc != nil {
		return loc[0] + 1, loc[1] - loc[0]
	}
	return col, 0
}

func grepNoMatchHint(o grepOptions) string {
	var hints []string
	if !o.ignoreCase {
		hints = append(hints, "try ignore_case=true")
	}
	if o.glob != "" {
		hints = append(hints, "broaden or omit glob")
	}
	hints = append(hints, `escape regex metacharacters like \( or \[ for literal text`)
	return "No matches found. Tip: " + strings.Join(hints, "; ") + ".\n"
}

func formatGrepError(err error, pattern string) error {
	if err == nil {
		return nil
	}
	var ge *gitError
	if errors.As(err, &ge) && ge.ExitCode == 128 && isGrepRegexError(ge.Output) {
		return fmt.Errorf(`invalid regular expression %q: %w (grep uses extended regex; escape literal metacharacters such as \(, \[, \{, \., or \+)`, pattern, err)
	}
	return err
}

func isGrepRegexError(msg string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range []string{
		"-e option,",
		"regular expression",
		"unmatched",
		"invalid range",
		"trailing backslash",
		"repetition-operator",
		"invalid content of",
		"pcre2_compile failed",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func centeredJSONSlice(text string, matchOffset, matchLen, width int) string {
	if width <= 0 {
		return ""
	}
	if width >= len(text) {
		return text
	}
	first := min(max(0, matchOffset), len(text))
	for first > 0 && !utf8.RuneStart(text[first]) {
		first--
	}
	span := min(max(0, matchLen), width)
	start := first - (width-span)/2
	end := start + width
	if start < 0 {
		start = 0
		end = min(len(text), width)
	} else if end > len(text) {
		end = len(text)
		start = max(0, end-width)
	}
	for start < first && start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	if end < len(text) {
		end = trimIncompleteUTF8(text, end)
	}
	if end < start {
		end = start
	}
	return text[start:end]
}

func clipCenteredJSONText(item searchItem, text string, budget int) (string, []byte) {
	lo, hi := 0, min(len(text), max(0, budget))
	for lo < hi {
		mid := (lo + hi + 1) / 2
		candidate := centeredJSONSlice(text, item.matchOffset, item.matchLen, mid)
		*item.Text = candidate
		trial, _ := json.Marshal(item)
		if len(trial) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	final := centeredJSONSlice(text, item.matchOffset, item.matchLen, lo)
	*item.Text = final
	data, _ := json.Marshal(item)
	return final, data
}
