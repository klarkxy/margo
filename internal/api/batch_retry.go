package api

import (
	"context"
	"net/http"
	"net/url"

	"github.com/klarkxy/margo/internal/engine"
)

const batchRetryPath = "/api/batch-retry/"

func (h *Handler) registerBatchRetry() {
	h.mux.HandleFunc("POST "+batchRetryPath+"preview", func(w http.ResponseWriter, r *http.Request) {
		var filter engine.BatchFilter
		if !decode(w, r, &filter) {
			return
		}
		out, err := h.engine.PreviewBatchRetry(r.Context(), filter)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	h.mux.HandleFunc("POST "+batchRetryPath+"commit", func(w http.ResponseWriter, r *http.Request) {
		var commit engine.BatchCommit
		if !decode(w, r, &commit) {
			return
		}
		out, err := h.engine.CommitBatchRetry(r.Context(), commit)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	h.mux.HandleFunc("GET "+batchRetryPath+"active", func(w http.ResponseWriter, r *http.Request) {
		out, err := h.engine.ActiveBatchRetries(r.Context())
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	h.mux.HandleFunc("GET "+batchRetryPath+"progress", func(w http.ResponseWriter, r *http.Request) {
		out, err := h.engine.BatchRetryProgress(r.Context(), r.URL.Query().Get("batch_id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	h.mux.HandleFunc("POST "+batchRetryPath+"stop", func(w http.ResponseWriter, r *http.Request) {
		out, err := h.engine.StopBatchRetry(r.Context(), r.URL.Query().Get("batch_id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

func (c *Client) PreviewBatchRetry(ctx context.Context, f engine.BatchFilter) (engine.BatchPreview, error) {
	var out engine.BatchPreview
	return out, c.do(ctx, "POST", batchRetryPath+"preview", f, &out)
}
func (c *Client) CommitBatchRetry(ctx context.Context, commit engine.BatchCommit) (engine.BatchProgress, error) {
	var out engine.BatchProgress
	return out, c.do(ctx, "POST", batchRetryPath+"commit", commit, &out)
}
func (c *Client) ActiveBatchRetries(ctx context.Context) (engine.BatchIndex, error) {
	var out engine.BatchIndex
	return out, c.do(ctx, "GET", batchRetryPath+"active", nil, &out)
}
func (c *Client) BatchRetryProgress(ctx context.Context, id string) (engine.BatchProgress, error) {
	var out engine.BatchProgress
	return out, c.do(ctx, "GET", batchRetryPath+"progress?batch_id="+url.QueryEscape(id), nil, &out)
}
func (c *Client) StopBatchRetry(ctx context.Context, id string) (engine.BatchProgress, error) {
	var out engine.BatchProgress
	return out, c.do(ctx, "POST", batchRetryPath+"stop?batch_id="+url.QueryEscape(id), nil, &out)
}
