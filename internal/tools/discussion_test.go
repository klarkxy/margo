package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestDiscussionRequestBudget(t *testing.T) {
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "unavailable", 403)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx := context.Background()
	if _, err := d.comments(ctx, 7, 1); err == nil {
		t.Fatal("expected failure")
	}
	for page := 1; page < 20; page++ {
		if _, err := d.comments(ctx, 7, page); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.comments(ctx, 7, 20); err == nil {
		t.Fatal("exceeded review request budget")
	}
	if _, err := d.comments(ctx, 7, 1); err != nil || calls.Load() != 20 {
		t.Fatalf("cached page unavailable or refetched: calls=%d err=%v", calls.Load(), err)
	}
}

func TestDiscussionCanceledWait(t *testing.T) {
	started := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-r.Context().Done() }))
	defer s.Close()
	d := NewDiscussions(&gh.Client{BaseURL: s.URL, HTTP: s.Client()}, "o", "r", 7, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := d.comments(ctx, 7, 1); done <- err }()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("caller still waiting")
	}
}
