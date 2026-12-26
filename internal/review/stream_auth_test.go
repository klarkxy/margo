package review

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

func TestStreamAuthObservedBeforeCanceledFailureUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"usage":{"output_tokens":11},"error":{"code":"invalid_api_key","message":"rejected"}}}`+"\n\n")
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIResponses, BaseURL: server.URL}, HTTPClient: server.Client()}
	for _, cancelOnUsage := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		denials, usage := 0, 0
		ctx = WithEndpointAuth(ctx, func(name string, success bool) {
			if name != "p/model" || success {
				t.Errorf("unexpected auth signal %s success=%v", name, success)
			}
			denials++
		})
		cfg := agent.RunConfig{Model: "model", CheckpointModel: "p/model", MaxTurns: 2, OnLiveEvent: func(ev agent.LiveEvent) {
			if ev.Kind == agent.LiveEventFailedUsage {
				usage += ev.Usage.Output
				if denials != 1 {
					t.Error("authentication signal arrived after failure accounting")
				}
				if cancelOnUsage {
					cancel()
				}
			}
		}}
		_, err := runAgent(ctx, client, cfg, []llm.Part{{Kind: llm.PartText, Text: "test"}})
		cancel()
		var reported *ReportedAuthError
		if denials != 1 || usage != 11 || errors.Is(err, context.Canceled) != cancelOnUsage || errors.As(err, &reported) == cancelOnUsage {
			t.Fatalf("cancel=%v denials=%d usage=%d err=%v", cancelOnUsage, denials, usage, err)
		}
	}
}
