package gh

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundReviewReadsRejectChangedToken(t *testing.T) {
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reads.Add(1); http.NotFound(w, r) }))
	defer server.Close()
	c := &Client{BaseURL: server.URL, HTTP: server.Client(), Token: "fake-a"}
	pin := c.PinReads("alice")
	ctx, err := pin.Bind(t.Context(), c, "ALICE")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pin.Bind(t.Context(), c, "bob"); !errors.Is(err, ErrReadHeld) {
		t.Fatalf("different account accepted: %v", err)
	}
	c.setToken("fake-b")
	c.setToken("fake-a") // Restoring the original credential must not revive the old binding.
	if _, err = pin.Bind(t.Context(), c, "alice"); !errors.Is(err, ErrReadHeld) {
		t.Fatalf("rotated credential accepted: %v", err)
	}
	if _, err = c.GetPR(ctx, "o", "r", 1); !errors.Is(err, ErrReadHeld) || reads.Load() != 0 {
		t.Fatalf("unexpected read: %v, requests=%d", err, reads.Load())
	}
}

func TestReadAdmission(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	c := testClient(server)
	c.User, c.Token, c.Scheduler = "BOT", "secret", NewReadScheduler()
	defer c.Scheduler.Close()
	host, identity := c.ReadIdentity()
	if host != strings.TrimPrefix(server.URL, "http://") || identity != "login:bot" {
		t.Fatal("unexpected preflight identity")
	}
	denied := errors.New("denied")
	var records []error
	var admissions int
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = WithReadAdmission(ctx, func(_ context.Context, h, id, repo, op string) (func(error), error) {
		admissions++
		if h != host || id != identity || repo != "o/r" || op != "get_pr" {
			t.Fatalf("unexpected admission for %s %s %s", h, repo, op)
		}
		if admissions == 1 {
			return nil, denied
		}
		return func(err error) { records = append(records, err) }, nil
	})
	if _, err := c.GetPR(ctx, "O", "R", 1); !errors.Is(err, denied) || calls.Load() != 0 {
		t.Fatalf("denial: %v, calls=%d", err, calls.Load())
	}
	if _, err := c.GetPR(ctx, "O", "R", 1); err == nil || calls.Load() != 1 || len(records) != 1 {
		t.Fatalf("after denial: %v, calls=%d, records=%v", err, calls.Load(), records)
	}
	if f, ok := ReadFailureOf(records[0]); !ok || f.Kind != ReadServer {
		t.Fatalf("recorded %v", records[0])
	}
}

func TestReadAdmissionGraphQLAndWrites(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	c := testClient(server)
	host, identity := c.ReadIdentity()
	var admissions, records int
	ctx := WithReadAdmission(t.Context(), func(_ context.Context, h, id, repo, op string) (func(error), error) {
		admissions++
		if h != host || id != identity || repo != "o/r" || op != "graphql" {
			t.Fatalf("unexpected admission for %s %s %s", h, repo, op)
		}
		return func(err error) {
			records++
			if err != nil {
				t.Fatal(err)
			}
		}, nil
	})
	payload := map[string]any{"query": accessQuery, "variables": map[string]string{"owner": "O", "name": "R"}}
	if err := c.do(ctx, http.MethodPost, "/graphql", payload, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.DeletePendingReview(ctx, "O", "R", 1, 2); err != nil {
		t.Fatal(err)
	}
	if admissions != 1 || records != 1 || calls.Load() != 2 {
		t.Fatalf("admissions=%d records=%d calls=%d", admissions, records, calls.Load())
	}
}
