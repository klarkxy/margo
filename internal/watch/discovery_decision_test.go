package watch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestDiscovery_T26ChecksDoNotCrossIdentity(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/commits/sha/check-runs" {
			http.NotFound(w, r)
			return
		}
		close(started)
		<-release
		fmt.Fprint(w, `{"check_runs":[{"status":"completed","conclusion":"failure"}]}`)
	}))
	defer server.Close()
	w := New(Options{GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}})
	w.user = "first"
	errc := make(chan error, 1)
	go func() {
		_, err := w.HeadChecks(t.Context(), time.Minute, "o", "r", "sha")
		errc <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("no checks query")
	}
	w.mu.Lock()
	w.user = "second"
	w.mu.Unlock()
	close(release)
	if err := <-errc; !errors.Is(err, context.Canceled) || len(w.checksCache) != 0 {
		t.Fatalf("stale result: %v %+v", err, w.checksCache)
	}
}

func TestDiscovery_T26ReserveBetweenCheckReads(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/commits/sha/check-runs" {
			t.Errorf("spent reserved read: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "10")
		w.Header().Set("X-RateLimit-Reset", "1900000000")
		fmt.Fprint(w, `{"check_runs":[]}`)
	}))
	defer server.Close()
	w := New(Options{GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, Now: func() time.Time { return time.Unix(1899999000, 0) }})
	if _, err := w.HeadChecks(t.Context(), time.Minute, "o", "r", "sha"); !gh.IsLocalRateReserve(err) {
		t.Fatalf("reserve ignored: %v", err)
	}
}
