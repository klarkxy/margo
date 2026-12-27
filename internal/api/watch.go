package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

const acceptInvitationServerTimeout = 20 * time.Second

var errInvitationAccountChanged = errors.New("GitHub account changed; refresh the invitation")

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
	acceptInvitation := func(w http.ResponseWriter, r *http.Request) {
		body := decodeWatch[struct {
			Repo          string `json:"repo"`
			ExpectedLogin string `json:"expected_login"`
		}](w, r)
		if body == nil {
			return
		}
		repo := strings.TrimSpace(body.Repo)
		if !store.ValidRepoName(repo) {
			invalidWatchInput(w, "repo", "invalid_repo", "expected owner/repo")
			return
		}
		expected := strings.TrimSpace(body.ExpectedLogin)
		if r.URL.Path == acceptInvitationAsPath && expected == "" {
			invalidWatchInput(w, "expected_login", "missing_login", "a verified GitHub login is required")
			return
		}
		ghClient := h.currentGitHub()
		if ghClient == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"code":  "github_unavailable",
				"error": "no active GitHub client is available; check GitHub credentials or restart the service",
			})
			return
		}
		acceptCtx, cancel := context.WithTimeout(r.Context(), acceptInvitationServerTimeout)
		defer cancel()
		var guard func() (func(), error)
		if expected != "" {
			// Pin the credential as well as the client: a default account may
			// rotate its token during the paginated invitation lookup.
			token := ghClient.CurrentToken()
			acceptCtx = ghClient.BindWrite(acceptCtx)
			login, err := ghClient.VerifyIdentity(acceptCtx)
			if err != nil {
				writeAcceptInvitationError(w, err)
				return
			}
			current := func() bool { return h.currentGitHub() == ghClient && ghClient.CurrentToken() == token }
			if !current() || !strings.EqualFold(login, expected) {
				writeAcceptInvitationError(w, errInvitationAccountChanged)
				return
			}
			// Serialize only the final check and PATCH with account changes.
			guard = func() (func(), error) {
				h.authOpMu.Lock()
				if err := acceptCtx.Err(); err != nil {
					h.authOpMu.Unlock()
					return nil, err
				}
				if !current() {
					h.authOpMu.Unlock()
					return nil, errInvitationAccountChanged
				}
				return h.authOpMu.Unlock, nil
			}
		}
		accepted, err := ghClient.AcceptRepositoryInvitationGuarded(acceptCtx, repo, guard)
		if err != nil {
			writeAcceptInvitationError(w, err)
			return
		}
		out := AcceptInvitationResult{Repo: accepted}
		if h.engine != nil {
			if refresh, err := h.engine.ForceRefreshWatch(r.Context()); err == nil {
				out.Refresh = &refresh
			}
		}
		writeJSON(w, http.StatusOK, out)
	}
	h.mux.HandleFunc("POST /api/watch/invitations/accept", acceptInvitation)
	h.mux.HandleFunc("POST "+acceptInvitationAsPath, acceptInvitation)
}

func writeAcceptInvitationError(w http.ResponseWriter, err error) {
	msg := llm.SanitizeErrorText(err.Error())
	if errors.Is(err, errInvitationAccountChanged) {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "account_changed", "error": msg})
		return
	}
	if errors.Is(err, gh.ErrInvitationNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"code": "invitation_not_found", "error": msg})
		return
	}
	var ghErr *gh.APIError
	if errors.As(err, &ghErr) {
		if ghErr.RateLimited || ghErr.Status == http.StatusTooManyRequests {
			retrySecs := retryAfterSeconds(ghErr.RetryAfter, ghErr.ResetAt)
			if retrySecs > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retrySecs))
			}
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": "rate_limited", "error": msg, "retry_after": retrySecs})
			return
		}
		if ghErr.Status == http.StatusConflict || ghErr.Status == http.StatusUnprocessableEntity {
			writeJSON(w, http.StatusConflict, map[string]string{"code": "invitation_conflict", "error": msg})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"code": "github_error", "error": msg})
		return
	}
	if f, ok := gh.ReadFailureOf(err); ok {
		if f.Kind == gh.ReadRateLimit {
			retrySecs := retryAfterSeconds(0, f.RetryAt)
			if retrySecs > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(retrySecs))
			}
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"code": "rate_limited", "error": msg, "retry_after": retrySecs})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]string{"code": "github_error", "error": msg})
		return
	}
	writeError(w, err)
}

func retryAfterSeconds(delay time.Duration, until time.Time) int {
	if delay <= 0 && !until.IsZero() {
		delay = time.Until(until)
	}
	if delay <= 0 {
		return 0
	}
	return int(math.Ceil(delay.Seconds()))
}
