package api

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

type AcceptInvitationResult struct {
	Repo    string        `json:"repo"`
	Refresh *WatchRefresh `json:"refresh,omitempty"`
}

func writeConfigIssues(w http.ResponseWriter, issues []store.ConfigIssue) {
	for i := range issues {
		issues[i].Message = llm.SanitizeErrorText(issues[i].Message)
	}
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": issues[0].Message, "issues": issues})
}

func invalidWatchInput(w http.ResponseWriter, path, code, message string) {
	writeConfigIssues(w, []store.ConfigIssue{{Field: path, Code: code, Message: message}})
}

// Accept exactly one object. Do not reflect input values (including tokens)
// into diagnostics for malformed requests.
func decodeWatch[T any](w http.ResponseWriter, r *http.Request) *T {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	var body *T
	if decoder.Decode(&body) != nil || body == nil || decoder.Decode(new(any)) != io.EOF {
		invalidWatchInput(w, "", "invalid_json", "expected one JSON object with known fields")
		return nil
	}
	return body
}

func (h *Handler) registerWatch() {
	h.mux.HandleFunc("GET /api/watch/repos", func(w http.ResponseWriter, r *http.Request) {
		inventory := h.engine.Snapshot().Watch
		// The generation alone does not include refresh progress or next_poll_at.
		data, err := json.Marshal(inventory)
		if err != nil {
			writeError(w, err)
			return
		}
		if checkETagMatch(w, r, fmt.Sprintf(`"watch-%x"`, sha256.Sum256(data))) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	h.mux.HandleFunc("POST /api/watch/preview", func(w http.ResponseWriter, r *http.Request) {
		update := decodeWatch[configUpdate](w, r)
		if update == nil {
			return
		}
		if update.Config == nil {
			invalidWatchInput(w, "config", "missing_config", "config is required")
			return
		}
		if strings.TrimSpace(update.Revision) == "" {
			invalidWatchInput(w, "revision", "missing_revision", "revision is required")
			return
		}
		next := *update.Config
		for i := range next.Repos {
			next.Repos[i].Name = strings.TrimSpace(next.Repos[i].Name)
		}
		if issues := store.ValidateConfigDraft(next); len(issues) > 0 {
			writeConfigIssues(w, issues)
			return
		}
		snap := h.engine.Snapshot()
		if snap.Readiness != "ready" || snap.Watch.ConfigRevision == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "discovery is unavailable"})
			return
		}
		preview, err := snap.PreviewWatch(next, update.Revision)
		if err == store.ErrConfigConflict {
			writeError(w, err)
			return
		}
		if err != nil {
			invalidWatchInput(w, "model", "invalid_transition", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, preview)
	})
	h.mux.HandleFunc("POST /api/watch/refresh", func(w http.ResponseWriter, r *http.Request) {
		if decodeWatch[struct{}](w, r) == nil {
			return
		}
		refresh, err := h.engine.RefreshWatch(r.Context())
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "discovery is unavailable"})
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"refresh_id": refresh.RefreshID, "coalesced": refresh.Coalesced, "mode": refresh.Mode, "state": refresh.State})
	})
	h.mux.HandleFunc("POST /api/watch/invitations/accept", func(w http.ResponseWriter, r *http.Request) {
		body := decodeWatch[struct {
			Repo string `json:"repo"`
		}](w, r)
		if body == nil {
			return
		}
		repo := strings.TrimSpace(body.Repo)
		if !store.ValidRepoName(repo) {
			invalidWatchInput(w, "repo", "invalid_repo", "expected owner/repo")
			return
		}
		ghClient := h.currentGitHub()
		if ghClient == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "GitHub credentials are not configured"})
			return
		}
		accepted, err := ghClient.AcceptRepositoryInvitation(r.Context(), repo)
		if err != nil {
			if errors.Is(err, gh.ErrInvitationNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": llm.SanitizeErrorText(err.Error())})
				return
			}
			writeError(w, err)
			return
		}
		out := AcceptInvitationResult{Repo: accepted}
		if h.engine != nil {
			if refresh, err := h.engine.ForceRefreshWatch(r.Context()); err == nil {
				out.Refresh = &refresh
			}
		}
		writeJSON(w, http.StatusOK, out)
	})
}
