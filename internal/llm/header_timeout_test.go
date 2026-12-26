package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"
)

func timeoutTestClient(protocol string, transport roundTripFunc) *Client {
	return &Client{Provider: Provider{Protocol: protocol, BaseURL: "https://provider.invalid", APIKey: "test-key"},
		IdleTimeout: time.Minute, HTTPClient: &http.Client{Transport: transport}}
}

func TestModelHeaderSilenceObeysRequestTimeout(t *testing.T) {
	for _, protocol := range allProtocols {
		t.Run(protocol, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := timeoutTestClient(protocol, func(r *http.Request) (*http.Response, error) {
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(time.Hour):
						return nil, io.ErrUnexpectedEOF
					}
				})
				start := time.Now()
				_, err := completeOnce(t.Context(), c, Request{Model: "m", IdleTimeout: time.Second})
				var idle *StreamIdleError
				if !errors.As(err, &idle) || idle.Idle != time.Second || time.Since(start) != time.Second ||
					!IsTransientError(err) || !IsFailoverEligibleError(err) {
					t.Fatalf("header timeout after %s: %v", time.Since(start), err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				_, err = completeOnce(ctx, c, Request{Model: "m"})
				if !errors.Is(err, context.DeadlineExceeded) || IsTransientError(err) {
					t.Fatalf("overrode parent deadline: %v", err)
				}
			})
		})
	}
}

func TestModelTimeoutRetainsReceivedError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := timeoutTestClient(ProtocolOpenAIChat, func(req *http.Request) (*http.Response, error) {
			r, w := io.Pipe()
			go func() {
				select {
				case <-req.Context().Done():
				case <-time.After(time.Hour):
				}
				w.Close()
			}()
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"180"}}, Body: r}, nil
		})
		start := time.Now()
		_, err := completeOnce(t.Context(), c, Request{Model: "m"})
		var e *HTTPError
		if !errors.As(err, &e) || e.StatusCode != 429 || e.RetryAfter != 3*time.Minute ||
			!e.RetryAfterAt.Equal(start.Add(3*time.Minute)) || time.Since(start) != time.Minute {
			t.Fatalf("stalled 429 after %s: %+v", time.Since(start), e)
		}
	})
}

func TestModelHeaderTimeoutDoesNotCapActiveStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var transportCtx context.Context
		c := timeoutTestClient(ProtocolOpenAIChat, func(req *http.Request) (*http.Response, error) {
			transportCtx = req.Context()
			r, w := io.Pipe()
			go func() {
				defer w.Close()
				for range 5 {
					select {
					case <-transportCtx.Done():
						return
					case <-time.After(30 * time.Second):
						_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
					}
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}()
			return &http.Response{StatusCode: 200, Body: r}, nil
		})
		got, err := completeOnce(t.Context(), c, Request{Model: "m"})
		if err != nil || got.Text != "aaaaa" {
			t.Fatalf("active stream cut off: %q, %v", got.Text, err)
		}
		if transportCtx.Err() == nil || t.Context().Err() != nil {
			t.Fatal("request context must be released independently on stream close")
		}
	})
}
