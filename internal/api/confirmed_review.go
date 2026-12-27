package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

// Bind the review shown by the workbench to the rendered GitHub content, not
// to the local Markdown summary. This is a freshness check, not authorization.
func reviewDigest(d store.Draft, r runner.ReviewPlan) string {
	if r.Comments == nil {
		r.Comments = []gh.ReviewComment{}
	}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode([]any{d.ID, d.Owner, d.Repo, d.Number, r, d.Coverage,
		d.IncompleteDirections, d.Excluded, d.Warnings, d.Rechecks, d.PendingRechecks}); err != nil {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Older clients may omit the digest. A guarded post never silently changes
// into recovery of a previous attempt.
func reviewGuard(head, digest string) func(store.Draft, runner.ReviewPlan) bool {
	return func(d store.Draft, r runner.ReviewPlan) bool {
		return strings.EqualFold(head, d.HeadSHA) && (digest == "" || reviewDigest(d, r) == digest)
	}
}

func (c *Client) PostDraftConfirmed(ctx context.Context, id string, drop []string, login, head, digest string) (runner.PostResult, error) {
	if login == "" || head == "" || digest == "" {
		return runner.PostResult{}, errors.New("missing publication confirmation")
	}
	return c.publishDraft(ctx, "/api/drafts/"+url.PathEscape(id)+"/post", map[string]any{
		"drop": drop, "confirm": true, "expected_login": login, "expected_head": head, "expected_review": digest,
	})
}

func (c *Client) ReconcileDraftAs(ctx context.Context, id, intentID, login string) (runner.PostResult, error) {
	if strings.TrimSpace(login) == "" {
		return runner.PostResult{}, errors.New("missing reconciliation identity")
	}
	return c.publishDraft(ctx, "/api/drafts/"+url.PathEscape(id)+"/reconcile", map[string]any{
		"intent_id": intentID, "expected_login": login,
	})
}

// Verify the captured client that will perform the write, even when a
// receipt already exists and the runner can skip its remote author lookup.
func checkPublicationLogin(w http.ResponseWriter, ctx context.Context, client *gh.Client, expected string) (context.Context, bool) {
	if client != nil && strings.TrimSpace(expected) != "" {
		ctx = client.BindPublication(ctx)
		if login, err := client.VerifyIdentity(ctx); err == nil && strings.EqualFold(login, expected) && client.CheckPublicationCredential(ctx) == nil {
			return ctx, true
		}
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": "publication identity changed, preview the draft again"})
	return ctx, false
}

type takeoverRequest struct {
	Head  string `json:"expected_head"`
	Login string `json:"expected_login"`
}

func (c *Client) TakeOverDraft(ctx context.Context, id, head, login string) error {
	return c.do(ctx, http.MethodPost, "/api/drafts/"+url.PathEscape(id)+"/manual", takeoverRequest{Head: head, Login: login}, nil)
}

func (h *Handler) takeOverDraft(w http.ResponseWriter, r *http.Request) {
	var req takeoverRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.engine.TakeOverDraft(r.Context(), r.PathValue("id"), req.Head, req.Login); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
