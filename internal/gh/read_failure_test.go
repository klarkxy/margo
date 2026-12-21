package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitHubReadFailureClassification(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	date := func(d time.Duration) string { return now.Add(d).Format(http.TimeFormat) }
	reset := fmt.Sprint(now.Unix() + 60)
	for _, tc := range []struct {
		name                             string
		status                           int
		retry, remaining, reset, message string
		kind                             ReadFailureKind
		wait                             time.Duration
	}{
		{"unavailable", 503, "", "42", reset, "", ReadServer, 0},
		{"busy", 503, "7", "42", reset, "", ReadServer, 7 * time.Second},
		{"gateway", 502, date(time.Minute), "", "", "", ReadServer, time.Minute},
		{"quota", 429, "7", "0", reset, "", ReadRateLimit, time.Minute},
		{"longer delay", 403, "90", "0", reset, "", ReadRateLimit, 90 * time.Second},
		{"secondary", 403, "", "42", reset, "secondary rate limit", ReadRateLimit, 0},
		{"secondary date", 403, date(time.Minute), "42", reset, "", ReadRateLimit, time.Minute},
		{"forbidden", 403, "", "42", reset, "permission denied", ReadPermission, 0},
		{"unauthorized", 401, "", "", "", "", ReadPermission, 0},
		{"missing", 404, "", "", "", "", ReadOther, 0},
		{"negative", 403, "-1", "", "", "", ReadPermission, 0},
		{"overflow", 429, "9223372037", "0", "9223372036854775807", "", ReadRateLimit, 0},
		{"expired", 429, date(-time.Minute), "0", "1", "", ReadRateLimit, 0},
		{"invalid", 429, "bad", "0", "bad", "", ReadRateLimit, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				for key, value := range map[string]string{"Retry-After": tc.retry, "X-RateLimit-Remaining": tc.remaining, "X-RateLimit-Reset": tc.reset} {
					if value != "" {
						w.Header().Set(key, value)
					}
				}
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"message":%q,"private":"body-marker"}`, tc.message+" old-secret")
			}))
			defer server.Close()
			c := testClient(server)
			c.Token = "old-secret"
			c.TokenFunc = func(context.Context) (string, error) { return "new-secret", nil }
			ctx := WithReadLimits(t.Context(), time.Second, func() time.Time { return now })
			_, err := c.GetPR(ctx, "o", "r", 7)
			err = fmt.Errorf("outer: %w", fmt.Errorf("inner: %w", err))
			var api *APIError
			got, ok := ReadFailureOf(err)
			if !ok || got.Kind != tc.kind || got.Operation != "get_pr" || !errors.As(err, &api) || api.Status != tc.status || calls.Load() != 1 {
				t.Fatalf("failure=%+v calls=%d err=%v", got, calls.Load(), err)
			}
			if api.RateLimited != (tc.kind == ReadRateLimit) || IsTransient(err) != (tc.kind == ReadServer || tc.kind == ReadRateLimit) {
				t.Fatalf("bad retry classification: %+v", api)
			}
			var want time.Time
			if tc.wait > 0 {
				want = now.Add(tc.wait)
			}
			if !got.RetryAt.Equal(want) || !api.RetryNotBefore(now.Add(time.Second)).Equal(want) {
				t.Fatalf("retry=%v want %v", got.RetryAt, want)
			}
			for _, marker := range []string{"old-secret", "new-secret", "Authorization", "body-marker"} {
				if strings.Contains(fmt.Sprintf("%v %+v", err, got), marker) {
					t.Fatal("unsafe diagnostic")
				}
			}
		})
	}
}

func TestReadFailureDuringBody(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  ReadFailureKind
		cause error
	}{
		{"truncated", ReadTransport, io.ErrUnexpectedEOF},
		{"child", ReadTimeout, context.DeadlineExceeded},
		{"parent", ReadCanceled, context.DeadlineExceeded},
		{"cancel", ReadCanceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parentLimit, childLimit := 5*time.Second, 5*time.Second
			if tc.name == "parent" {
				parentLimit = 250 * time.Millisecond
			}
			if tc.name == "child" {
				childLimit = 250 * time.Millisecond
			}
			parent, cancel := context.WithTimeout(t.Context(), parentLimit)
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Length", "100")
				fmt.Fprint(w, "[")
				w.(http.Flusher).Flush()
				if tc.name == "truncated" {
					return
				}
				if tc.name == "cancel" {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			_, _, err := testClient(server).ListOpenPulls(WithReadLimits(parent, childLimit, time.Now), "o", "r", PullsCache{})
			f, ok := ReadFailureOf(err)
			if !ok || f.Kind != tc.kind || f.Operation != "list_pulls" || !errors.Is(err, tc.cause) || IsTransient(err) != (tc.kind != ReadCanceled) || calls.Load() != 1 {
				t.Fatalf("failure=%+v calls=%d err=%v", f, calls.Load(), err)
			}
		})
	}
}
