package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestFinishResolutionRepliesBreaksOnRateLimit(t *testing.T) {
	oldDelay := resolutionReplyDelay
	resolutionReplyDelay = 0
	t.Cleanup(func() { resolutionReplyDelay = oldDelay })

	var mu sync.Mutex
	var replyCalls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/replies"):
			mu.Lock()
			replyCalls = append(replyCalls, r.URL.Path)
			n := len(replyCalls)
			mu.Unlock()
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 901})
				return
			}
			w.Header().Set("X-RateLimit-Remaining", "4700")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	sched := gh.NewReadScheduler()
	defer sched.Close()
	client := &gh.Client{BaseURL: ts.URL, Token: "tok", User: "reviewer", HTTP: ts.Client(), Scheduler: sched}
	draft := store.Draft{
		Owner: "acme", Repo: "app", Number: 12, HeadSHA: strings.Repeat("a", 40), Language: "en",
		Rechecks: []finding.Recheck{
			{ID: "f1", Status: finding.RecheckResolved, Note: "fixed 1"},
			{ID: "f2", Status: finding.RecheckResolved, Note: "fixed 2"},
			{ID: "f3", Status: finding.RecheckResolved, Note: "fixed 3"},
			{ID: "f4", Status: finding.RecheckResolved, Note: "fixed 4"},
		},
	}
	pending := map[string]int64{"f1": 101, "f2": 102, "f3": 103, "f4": 104}
	replies := map[int64]int64{}
	saves := 0
	var warnings []string
	err := finishResolutionReplies(t.Context(), client, draft, "pub-1", 0, pending, replies, func() error {
		saves++
		return nil
	}, permanentPublishEffectError, func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mu.Lock()
	calls := append([]string(nil), replyCalls...)
	mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("expected loop to stop immediately on rate limit after 2 calls, got %d (%v)", len(calls), calls)
	}
	if saves != 1 || replies[901] != 101 {
		t.Fatalf("expected first reply persisted, got saves=%d replies=%v", saves, replies)
	}
	if len(pending) != 3 || pending["f2"] != 102 || pending["f3"] != 103 || pending["f4"] != 104 {
		t.Fatalf("expected remaining 3 replies preserved in pending, got %v", pending)
	}
	// Verify the write secondary rate limit did NOT lock out GET reads on the shared ReadScheduler.
	if login, err := client.VerifyIdentity(t.Context()); err != nil || login != "reviewer" {
		t.Fatalf("write secondary rate limit unexpectedly froze GET read: login=%q err=%v", login, err)
	}
}

func TestResolutionEffectsGraceScalesWithPendingReplies(t *testing.T) {
	oldDelay := resolutionReplyDelay
	resolutionReplyDelay = time.Second
	t.Cleanup(func() { resolutionReplyDelay = oldDelay })

	if got := resolutionEffectsGrace(0); got != 15*time.Second {
		t.Fatalf("grace(0) = %v, want 15s", got)
	}
	if got := resolutionEffectsGrace(1); got != 15*time.Second {
		t.Fatalf("grace(1) = %v, want 15s", got)
	}
	if got := resolutionEffectsGrace(20); got != 34*time.Second {
		t.Fatalf("grace(20) = %v, want 34s", got)
	}
	if got := resolutionEffectsGrace(500); got != 2*time.Minute {
		t.Fatalf("grace(500) = %v, want capped 2m", got)
	}
}

func TestFinishResolutionRepliesPacesAndHonorsContextCancel(t *testing.T) {
	oldDelay := resolutionReplyDelay
	resolutionReplyDelay = 25 * time.Millisecond
	t.Cleanup(func() { resolutionReplyDelay = oldDelay })

	var mu sync.Mutex
	var times []time.Time
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"Resource not accessible by integration"}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/replies"):
			mu.Lock()
			times = append(times, time.Now())
			id := 900 + len(times)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client := &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client()}
	draft := store.Draft{
		Owner: "acme", Repo: "app", Number: 12, HeadSHA: strings.Repeat("b", 40), Language: "en",
		Rechecks: []finding.Recheck{
			{ID: "f1", Status: finding.RecheckResolved, Note: "fixed 1"},
			{ID: "f2", Status: finding.RecheckResolved, Note: "fixed 2"},
		},
	}
	pending := map[string]int64{"f1": 101, "f2": 102}
	replies := map[int64]int64{}
	err := finishResolutionReplies(t.Context(), client, draft, "pub-2", 0, pending, replies, func() error { return nil }, permanentPublishEffectError, func(string, ...any) {})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	mu.Lock()
	gotTimes := append([]time.Time(nil), times...)
	mu.Unlock()
	if len(gotTimes) != 2 || gotTimes[1].Sub(gotTimes[0]) < 15*time.Millisecond {
		t.Fatalf("expected paced replies >=15ms apart, got %v", gotTimes)
	}

	// Verify context cancellation aborts pacing before sending the second reply.
	resolutionReplyDelay = 5 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	pending2 := map[string]int64{"f1": 201, "f2": 202}
	replies2 := map[int64]int64{}
	err = finishResolutionReplies(ctx, client, draft, "pub-3", 0, pending2, replies2, func() error {
		cancel()
		return nil
	}, permanentPublishEffectError, func(string, ...any) {})
	if err != nil {
		t.Fatalf("unexpected error on cancel: %v", err)
	}
	if len(pending2) != 1 || pending2["f2"] != 202 {
		t.Fatalf("expected second reply left pending after cancel, got %v", pending2)
	}
}

func TestSyncReviewLabelsStopsOnRateLimit(t *testing.T) {
	var mu sync.Mutex
	var deletes, adds int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/labels":
			fmt.Fprint(w, `[{"name":"margo:approved"},{"name":"margo:changes-requested"},{"name":"margo:needs-decision"},{"name":"margo:re-review"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/issues/12/labels":
			fmt.Fprint(w, `[{"name":"margo:changes-requested"},{"name":"margo:needs-decision"},{"name":"margo:re-review"}]`)
		case r.Method == http.MethodDelete:
			mu.Lock()
			deletes++
			mu.Unlock()
			w.Header().Set("X-RateLimit-Remaining", "4700")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/issues/12/labels":
			mu.Lock()
			adds++
			mu.Unlock()
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	client := &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client()}
	labels := store.LabelsConfig{
		Approved:         "margo:approved",
		ChangesRequested: "margo:changes-requested",
		NeedsDecision:    "margo:needs-decision",
		ReReview:         "margo:re-review",
	}
	draft := store.Draft{Owner: "acme", Repo: "app", Number: 12}
	ok := syncReviewLabels(t.Context(), client, labels, draft, "approved", permanentPublishEffectError, func(string, ...any) {})
	if ok {
		t.Fatal("expected syncReviewLabels to return false on rate limit")
	}
	mu.Lock()
	d, a := deletes, adds
	mu.Unlock()
	if d != 1 || a != 0 {
		t.Fatalf("expected label sync to stop immediately on rate limit (deletes=%d adds=%d)", d, a)
	}
}
