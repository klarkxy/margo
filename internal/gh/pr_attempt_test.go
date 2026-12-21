package gh

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbePRDenied(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("denied probe reached server")
	}))
	defer server.Close()
	ctx := WithReadAdmission(t.Context(), func(context.Context, string, string, string, string) (func(error), error) {
		return nil, ErrReadHeld
	})
	if _, err, attempted := testClient(server).ProbePR(ctx, "o", "r", 1); attempted || !errors.Is(err, ErrReadHeld) {
		t.Fatalf("attempted=%v err=%v", attempted, err)
	}
}

func TestProbePRInFlight(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantErr     error
		wantAttempt bool
	}{
		{"cancel", context.Canceled, false},
		{"timeout", context.DeadlineExceeded, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var received atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				received.Store(true)
				if tc.wantErr == context.Canceled {
					cancel()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			_, err, attempted := testClient(server).ProbePR(ctx, "o", "r", 1)
			if !received.Load() || attempted != tc.wantAttempt || !errors.Is(err, tc.wantErr) {
				t.Fatalf("received=%v attempted=%v err=%v", received.Load(), attempted, err)
			}
		})
	}
}

func TestProbePRFreshRead(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"number":1}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	client := testClient(server)
	if pr, err, attempted := client.ProbePR(t.Context(), "o", "r", 1); !attempted || err != nil || pr.Number != 1 {
		t.Fatalf("number=%d attempted=%v err=%v", pr.Number, attempted, err)
	}
	var api *APIError
	if _, err, attempted := client.ProbePR(t.Context(), "o", "r", 1); !attempted || !errors.As(err, &api) || api.Status != 503 {
		t.Fatalf("attempted=%v err=%v", attempted, err)
	}
}
