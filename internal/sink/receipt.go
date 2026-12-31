package sink

import (
	"strings"

	"github.com/klarkxy/margo/internal/gh"
)

func PublishMarker(id string) string { return "<!-- margo-publish:" + id + " -->" }

func PublishPartMarker(id string) string { return "<!-- margo-publish:" + id + ":part -->" }

// ParseReviewVerdict reads only the fixed header of an already verified
// primary review. Older reviews put the head marker before the verdict.
// Text in findings, translations and quoted comments is never authoritative.
func ParseReviewVerdict(body, head string) (string, bool) {
	line, rest, _ := strings.Cut(body, "\n")
	marker := "<!-- margo " + headMetadata(head) + " -->"
	if strings.HasPrefix(line, "Review: ") {
		reviewer, tail, _ := strings.Cut(rest, "\n")
		third, _, _ := strings.Cut(tail, "\n")
		if strings.HasPrefix(reviewer, "Reviewer: ") && strings.HasPrefix(third, "<!-- margo ") && strings.TrimSuffix(third, "\r") != marker {
			return "", false
		}
	} else if strings.TrimSuffix(line, "\r") == marker {
		line, rest, _ = strings.Cut(rest, "\n")
		if strings.TrimSuffix(line, "\r") == "<!--" {
			line, rest, _ = strings.Cut(rest, "\n")
			end, _, _ := strings.Cut(rest, "\n")
			if strings.TrimSuffix(end, "\r") != "-->" {
				return "", false
			}
		}
	}
	verdict, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "Review: ")
	if !ok {
		return "", false
	}
	switch verdict {
	case VerdictApproved, VerdictNeedsDecision, VerdictChangesRequested:
		return verdict, true
	}
	return "", false
}

// MatchResolution returns (0, true) for uncertain delivery. Retrying a POST in
// that state could duplicate a reply, while picking an ID could claim a copy.
func MatchResolution(comments []gh.PullComment, root, publisher int64, body, publishID string) (int64, bool) {
	normalize := func(text string) string { return strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")) }
	plain := normalize(body)
	marked := normalize(body + "\n\n" + PublishMarker(publishID))
	var id int64
	for _, c := range comments {
		if c.InReplyToID != root || (publisher > 0 && c.AuthorID > 0 && publisher != c.AuthorID) {
			continue
		}
		text := normalize(c.Body)
		if text != plain && (publishID == "" || text != marked) {
			continue
		}
		if c.ID <= 0 || (id != 0 && id != c.ID) || (publisher > 0 && c.AuthorID == 0) || (publisher == 0 && (publishID == "" || text != marked)) {
			return 0, true
		}
		id = c.ID
	}
	return id, id != 0
}
