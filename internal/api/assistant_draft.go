package api

import (
	"context"
	"net/http"

	"github.com/klarkxy/margo/internal/assistant"
)

// Keep these paths distinct from /messages. An older service must reject
// desktop composition rather than silently falling back to immediate writes.
func (h *Handler) registerAssistantDrafts() {
	h.mux.HandleFunc("POST /api/assistant/compose", func(w http.ResponseWriter, r *http.Request) {
		in := decodeWatch[assistant.ComposeRequest](w, r)
		if in == nil {
			return
		}
		snap, err := h.assistant.Compose(*in)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, snap)
	})
	h.mux.HandleFunc("POST /api/assistant/proposal", func(w http.ResponseWriter, r *http.Request) {
		in := decodeWatch[assistant.ProposalDecision](w, r)
		if in == nil {
			return
		}
		result, err := h.assistant.ResolveProposal(*in)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}

func (c *Client) ComposeAssistant(ctx context.Context, req assistant.ComposeRequest) (assistant.Snapshot, error) {
	var out assistant.Snapshot
	return out, c.do(ctx, http.MethodPost, "/api/assistant/compose", req, &out)
}

func (c *Client) ResolveAssistantProposal(ctx context.Context, req assistant.ProposalDecision) (assistant.ProposalResult, error) {
	var out assistant.ProposalResult
	return out, c.do(ctx, http.MethodPost, "/api/assistant/proposal", req, &out)
}
