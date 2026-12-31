package agent

import "strings"

// A diff marker can split a read into multiple verbatim ranges. Only replace
// verified numbered lines within each range. Keep the real header, diff
// markers, source notes and any unread tail in their original positions.
func collapseFoldedSegments(tool, path, body string, windows, prior []contextReadWindow) (string, bool) {
	if len(prior) == 0 || strings.Contains(body, "\n"+dedupReceiptPrefix) {
		return body, false
	}
	rest := body
	var out strings.Builder
	for _, w := range windows {
		if w.folded {
			continue
		}
		compact, changed, _ := collapseOverlappingReadLines(tool, path, w, prior)
		if !changed {
			continue
		}
		// extractReadWindows builds a synthetic header and copies any source
		// notes. Those belong to the enclosing read and must not be emitted again.
		pre, _, footer, ok := parseNumberedWindowLines(w)
		if !ok || footer != "" || !strings.HasPrefix(compact, pre) {
			return body, false
		}
		lines := w.content[len(pre):]
		before, after, found := strings.Cut(rest, lines)
		if !found || before != "" && !strings.HasSuffix(before, "\n") {
			return body, false
		}
		out.WriteString(before)
		out.WriteString(compact[len(pre):])
		rest = after
	}
	if out.Len() == 0 {
		return body, false
	}
	out.WriteString(rest)
	return out.String(), true
}
