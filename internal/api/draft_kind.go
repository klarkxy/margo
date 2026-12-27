package api

import (
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// IsReviewDraft is shared by workbench selection, notifications and history.
// Only an omitted kind permits the legacy ID fallback. Unknown future kinds
// must not gain whole-review actions.
func IsReviewDraft(id string, kind store.DraftKind) bool {
	if id == "" {
		return false
	}
	if kind != "" {
		return kind == store.DraftKindReview
	}
	// Ordinary IDs start with a repository name, which can itself be "reply"
	// or "reply-...". Only the exact two positive IDs from state.ReplyID
	// identify a thread reply on older services.
	id = strings.TrimSpace(id)
	prefix, tail, ok := strings.Cut(id, "-")
	if !ok || !strings.EqualFold(prefix, "reply") {
		return true
	}
	root, request, ok := strings.Cut(tail, "-")
	if !ok {
		return true
	}
	r, err := strconv.ParseInt(root, 10, 64)
	if err != nil || r <= 0 {
		return true
	}
	q, err := strconv.ParseInt(request, 10, 64)
	return err != nil || q <= 0 || !strings.EqualFold(id, state.ReplyID(r, q))
}
