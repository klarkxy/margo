package review

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/source"
)

// Keep the existing requirement excerpts intact. Short mentions return their
// unused share to longer ones, including the cost of each heading and marker.
func appendMentionBodies(bodies *strings.Builder, issues []source.LinkedIssue, rows []string) {
	type mention struct {
		index, size   int
		heading, body string
	}
	var mentions []mention
	for i, item := range issues {
		if item.Relation != "mention" || item.ReadError != "" {
			continue
		}
		body := gh.NormalizeText(item.Body)
		if strings.TrimSpace(body) == "" {
			rows[i] += " · empty body"
			continue
		}
		heading := fmt.Sprintf("\n\n### #%d [mention]\n\n", item.Number)
		mentions = append(mentions, mention{index: i, size: utf8.RuneCountInString(body) + len(heading), heading: heading, body: body})
	}
	sort.SliceStable(mentions, func(i, j int) bool { return mentions[i].size < mentions[j].size })
	remaining := issueBodyRunes - utf8.RuneCountInString(bodies.String())
	const marker = "\n[issue truncated]"
	for k, m := range mentions {
		share := remaining / (len(mentions) - k)
		limit := share - len(m.heading)
		if share < m.size && limit <= len(marker) {
			rows[m.index] += " · body omitted from catalog (use read_discussion kind=body)"
			continue
		}
		bodies.WriteString(m.heading)
		bodies.WriteString(excerpt(m.body, limit, marker))
		remaining -= min(share, m.size)
	}
}
