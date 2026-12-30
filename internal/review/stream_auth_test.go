package review

import (
	"context"
	"errors"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

type rejectedUsageStream struct{}

func (rejectedUsageStream) Stream(context.Context, llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		if yield(llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 11}}, nil) {
			yield(llm.Event{}, &llm.HTTPError{StatusCode: http.StatusUnauthorized})
		}
	}
}

type resultLogger func()

func (l resultLogger) Log(kind string, _ any) {
	if kind == "stream_result" {
		l()
	}
}

func TestStreamAuthSuccessPrecedesLogAndNewerDenial(t *testing.T) {
	var signals []bool
	ctx := WithEndpointAuth(t.Context(), func(endpoint string, success bool) {
		if endpoint != "p/model" {
			t.Errorf("unexpected endpoint %s", endpoint)
		}
		signals = append(signals, success)
	})
	task := []llm.Part{{Kind: llm.PartText, Text: "test"}}
	cfg := agent.RunConfig{Model: "model", CheckpointModel: "p/model"}
	// A second worker returns a rejection while the first writes its log.
	other := cfg
	cfg.Logger = resultLogger(func() {
		_, err := runAgent(ctx, rejectedUsageStream{}, other, task)
		var reported *ReportedAuthError
		if !errors.As(err, &reported) {
			t.Fatalf("unreported rejection: %v", err)
		}
	})
	client := &sequenceStreamer{responses: [][]llm.Event{terminalEvents("", "ok")}}
	res, err := runAgent(ctx, client, cfg, task)
	if err != nil || res.Text != "ok" || len(signals) != 2 || !signals[0] || signals[1] {
		t.Fatalf("auth events out of response order: %v, err=%v", signals, err)
	}
}

func TestStreamAuthObservedBeforeCanceledFailureUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"usage":{"output_tokens":11},"error":{"code":"invalid_api_key","message":"rejected"}}}`+"\n\n")
	}))
	defer server.Close()
	client := &llm.Client{Provider: llm.Provider{Protocol: llm.ProtocolOpenAIResponses, BaseURL: server.URL}, HTTPClient: server.Client()}
	for _, stream := range []agent.Streamer{client, rejectedUsageStream{}} {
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
			res, err := runAgent(ctx, stream, cfg, []llm.Part{{Kind: llm.PartText, Text: "test"}})
			cancel()
			var reported *ReportedAuthError
			if denials != 1 || usage != 11 || res.Usage.Output != 11 || errors.Is(err, context.Canceled) != cancelOnUsage || errors.As(err, &reported) == cancelOnUsage {
				t.Fatalf("stream=%T cancel=%v denials=%d usage=%d err=%v", stream, cancelOnUsage, denials, usage, err)
			}
		}
	}
}

type streamLimitRoundTrip func(*http.Request) (*http.Response, error)

func (f streamLimitRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestStreamLimitReportedOncePerPhysicalErrorAcrossHTTPAndSSE(t *testing.T) {
	t.Run("http 403 exhaustion reported live once and wrapped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}`)
		}))
		defer srv.Close()

		var observations []error
		ctx := WithEndpointLimit(t.Context(), func(endpoint string, err error) {
			if endpoint != "p/model" {
				t.Errorf("unexpected endpoint %q", endpoint)
			}
			observations = append(observations, err)
		})
		client := &llm.Client{
			Provider:   llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: srv.URL},
			HTTPClient: srv.Client(),
		}
		_, err := runAgent(ctx, client, agent.RunConfig{Model: "model", CheckpointModel: "p/model", MaxTurns: 2}, []llm.Part{{Kind: llm.PartText, Text: "test"}})
		var reported *ReportedLimitError
		var httpErr *llm.HTTPError
		if !errors.As(err, &reported) || !errors.As(err, &httpErr) || !httpErr.IsQuotaExhausted() {
			t.Fatalf("expected wrapped ReportedLimitError quota error, got %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("live limit observations = %d, want 1 (must deduplicate doModelRequest + ObserveStreamResult + runAgent)", len(observations))
		}
	})

	t.Run("sse permission_error exhaustion reported live once and wrapped", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"type":"response.failed","response":{"error":{"type":"permission_error","code":"billing_error","message":"Insufficient user balance"}}}`+"\n\n")
		}))
		defer srv.Close()

		var observations []error
		ctx := WithEndpointLimit(t.Context(), func(endpoint string, err error) {
			if endpoint != "p/model" {
				t.Errorf("unexpected endpoint %q", endpoint)
			}
			observations = append(observations, err)
		})
		client := &llm.Client{
			Provider:   llm.Provider{Protocol: llm.ProtocolOpenAIResponses, BaseURL: srv.URL},
			HTTPClient: srv.Client(),
		}
		_, err := runAgent(ctx, client, agent.RunConfig{Model: "model", CheckpointModel: "p/model", MaxTurns: 2}, []llm.Part{{Kind: llm.PartText, Text: "test"}})
		var reported *ReportedLimitError
		var httpErr *llm.HTTPError
		if !errors.As(err, &reported) || !errors.As(err, &httpErr) || !httpErr.IsQuotaExhausted() {
			t.Fatalf("expected wrapped ReportedLimitError SSE quota error, got %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("SSE live limit observations = %d, want 1", len(observations))
		}
	})

	t.Run("http 429 limit still reported when parent ctx cancels during body read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		r, w := io.Pipe()
		go func() {
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
			cancel()
			_ = w.Close()
		}()
		var observations []error
		ctx = WithEndpointLimit(ctx, func(endpoint string, err error) {
			if endpoint != "p/model" {
				t.Errorf("unexpected endpoint %q", endpoint)
			}
			observations = append(observations, err)
		})
		client := &llm.Client{
			Provider: llm.Provider{Protocol: llm.ProtocolOpenAIChat, BaseURL: "https://provider.invalid"},
			HTTPClient: &http.Client{Transport: streamLimitRoundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Header:     http.Header{"Retry-After": {"21600"}},
					Body:       r,
				}, nil
			})},
		}
		_, err := runAgent(ctx, client, agent.RunConfig{Model: "model", CheckpointModel: "p/model", MaxTurns: 2}, []llm.Part{{Kind: llm.PartText, Text: "test"}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if len(observations) != 1 {
			t.Fatalf("canceled 429 live limit observations = %d, want 1", len(observations))
		}
		var httpErr *llm.HTTPError
		if !errors.As(observations[0], &httpErr) || !httpErr.ExplicitReset || httpErr.RetryAfter != 6*time.Hour {
			t.Fatalf("observed limit lost 6h Retry-After: %+v", observations[0])
		}
	})
}
