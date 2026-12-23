package sink

import (
	"strings"

	"github.com/klarkxy/margo/internal/gh"
)

func PublishMarker(id string) string { return "<!-- margo-publish:" + id + " -->" }

func PublishPartMarker(id string) string { return "<!-- margo-publish:" + id + ":part -->" }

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
