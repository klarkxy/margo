package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/sink"
	"github.com/klarkxy/margo/internal/store"
)

func TestRunnerPublisherReconcileRefusesDraftPRPartialRecovery(t *testing.T) {
	head := strings.Repeat("a", 40)

	h := newHarness(t)
	book := h.book
	draft := store.Draft{
		ID:      "r-7-aaaaaaa-1",
		Owner:   "o",
		Repo:    "r",
		Number:  7,
		HeadSHA: head,
		Status:  store.DraftOpen,
		Findings: []finding.Finding{
			{ID: "f001", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "b1", Scenario: "s1", Inline: true},
			{ID: "f002", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 2, EndLine: 2, Title: "b2", Scenario: "s2", Inline: true},
		},
	}
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	claimed, tok, err := book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(claimed.ID, tok, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(claimed.ID, tok); err != nil {
		t.Fatal(err)
	}
	intentID := intent.ID

	var mu sync.Mutex
	postCount := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "draft PR",
				"state":    "open",
				"draft":    true,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":           100,
				"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-100",
				"body":         sink.PublishPartMarker(intentID),
				"commit_id":    head,
				"state":        "COMMENTED",
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				"user":         map[string]any{"login": "Margo"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":                     1000,
				"pull_request_review_id": 100,
				"body":                   "<!-- margo {\"id\":\"f001\"} -->\ncomment",
				"user":                   map[string]any{"id": 77, "login": "Margo"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			mu.Lock()
			postCount++
			mu.Unlock()
			http.Error(w, "should not post to draft PR", http.StatusInternalServerError)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	pub := RunnerPublisher{
		Book:   book,
		GitHub: &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client(), User: "Margo"},
		LoadForPost: func() (store.Config, error) {
			return store.Config{
				GitHub: store.GitHubConfig{User: "Margo"},
				Watch:  store.WatchConfig{AutoPost: true},
			}, nil
		},
	}

	err = pub.Reconcile(context.Background(), draft.ID, intentID)
	if !errors.Is(err, runner.ErrDraftPR) || !errors.Is(err, runner.ErrPartialAbandon) {
		t.Fatalf("startup Reconcile on PR converted to draft = %v, want ErrDraftPR + ErrPartialAbandon", err)
	}
	mu.Lock()
	posts := postCount
	mu.Unlock()
	if posts != 0 {
		t.Fatalf("startup Reconcile sent %d review POST(s) to draft PR, want 0", posts)
	}
	loaded, lerr := book.LoadDraft(draft.ID)
	if lerr != nil || loaded.PublishIntent != nil || loaded.Posted == nil || !loaded.Posted.Partial || len(loaded.Posted.ReviewIDs) != 1 || loaded.Posted.ReviewIDs[0] != 100 {
		t.Fatalf("draft PR partial recovery should record landed parts and clear PublishIntent, got %#v err=%v", loaded, lerr)
	}
}

func TestRunnerPublisherReconcileRecoversLandedPartsEvenWhenAutoPostDisabled(t *testing.T) {
	head := strings.Repeat("a", 40)

	h := newHarness(t)
	book := h.book
	draft := store.Draft{
		ID:      "r-7-aaaaaaa-3",
		Owner:   "o",
		Repo:    "r",
		Number:  7,
		HeadSHA: head,
		Status:  store.DraftOpen,
		Findings: []finding.Finding{
			{ID: "f001", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 1, EndLine: 1, Title: "b1", Scenario: "s1", Inline: true},
			{ID: "f002", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "a.go", StartLine: 2, EndLine: 2, Title: "b2", Scenario: "s2", Inline: true},
		},
	}
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	claimed, tok, err := book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(claimed.ID, tok, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(claimed.ID, tok); err != nil {
		t.Fatal(err)
	}
	intentID := intent.ID

	var mu sync.Mutex
	postCount := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "manual PR",
				"state":    "open",
				"draft":    false,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":           100,
				"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-100",
				"body":         sink.PublishPartMarker(intentID),
				"commit_id":    head,
				"state":        "COMMENTED",
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				"user":         map[string]any{"login": "Margo"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":                     1000,
				"pull_request_review_id": 100,
				"body":                   "<!-- margo {\"id\":\"f001\"} -->\npart",
				"user":                   map[string]any{"id": 77, "login": "Margo"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/101/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":                     1001,
				"pull_request_review_id": 101,
				"body":                   "<!-- margo {\"id\":\"f002\"} -->\nprimary",
				"user":                   map[string]any{"id": 77, "login": "Margo"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			mu.Lock()
			postCount++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           101,
				"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-101",
				"submitted_at": time.Date(2026, 1, 2, 3, 4, 6, 0, time.UTC),
			})
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	pub := RunnerPublisher{
		Book:   book,
		GitHub: &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client(), User: "Margo"},
		LoadForPost: func() (store.Config, error) {
			return store.Config{
				GitHub: store.GitHubConfig{User: "Margo"},
				Watch:  store.WatchConfig{AutoPost: false},
			}, nil
		},
	}

	if err := pub.Reconcile(context.Background(), draft.ID, intentID); err != nil {
		t.Fatalf("startup Reconcile with AutoPost=false should still complete already-landed partial publish, got %v", err)
	}
	mu.Lock()
	posts := postCount
	mu.Unlock()
	if posts != 1 {
		t.Fatalf("expected 1 primary resume POST, got %d", posts)
	}
	loaded, lerr := book.LoadDraft(draft.ID)
	if lerr != nil || loaded.PublishIntent != nil || loaded.Posted == nil || loaded.Posted.Partial || loaded.Posted.ReviewID != 101 {
		t.Fatalf("expected completed non-partial receipt after resume, got %#v err=%v", loaded, lerr)
	}
}

func TestRunnerPublisherAutoPostPreservesReviewIDOnPartialAbandon(t *testing.T) {
	head := strings.Repeat("a", 40)
	var mu sync.Mutex
	attempts := 0
	var postedComments []gh.PullComment
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			_ = json.NewEncoder(w).Encode(map[string]string{"login": "Margo"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number":   7,
				"title":    "big PR",
				"state":    "open",
				"draft":    false,
				"html_url": "https://github.com/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": head},
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id":                     1000,
				"pull_request_review_id": 100,
				"body":                   "<!-- margo {\"id\":\"f001\"} -->\ncomment",
				"user":                   map[string]any{"id": 77, "login": "Margo"},
			}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			var req struct {
				Comments []gh.ReviewComment `json:"comments"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			attempts++
			a := attempts
			mu.Unlock()
			if a == 1 {
				for i, c := range req.Comments {
					postedComments = append(postedComments, gh.PullComment{
						ID: int64(1000 + i), ReviewID: 100, Body: c.Body, AuthorID: 77,
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":           100,
					"html_url":     "https://github.com/o/r/pull/7#pullrequestreview-100",
					"submitted_at": time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
				})
				return
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Pull request is closed"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/100/comments":
			out := make([]map[string]any, 0, len(postedComments))
			for _, c := range postedComments {
				out = append(out, map[string]any{
					"id": c.ID, "pull_request_review_id": c.ReviewID, "body": c.Body,
					"user": map[string]any{"id": c.AuthorID, "login": "Margo"},
				})
			}
			_ = json.NewEncoder(w).Encode(out)
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer ts.Close()

	h := newHarness(t)
	book := h.book
	findings := make([]finding.Finding, 55)
	for i := range findings {
		findings[i] = finding.Finding{
			ID: fmt.Sprintf("f%03d", i+1), Kind: finding.KindBug, Severity: finding.SeverityError,
			Path: "a.go", StartLine: i + 1, EndLine: i + 1, Title: fmt.Sprintf("b%d", i+1), Scenario: "s", Inline: true,
		}
	}
	draft := store.Draft{
		ID: "r-7-aaaaaaa-2", Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Status: store.DraftOpen, Findings: findings,
	}
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	pub := RunnerPublisher{
		Book:   book,
		GitHub: &gh.Client{BaseURL: ts.URL, Token: "tok", HTTP: ts.Client(), User: "Margo"},
		LoadForPost: func() (store.Config, error) {
			return store.Config{GitHub: store.GitHubConfig{User: "Margo"}, Watch: store.WatchConfig{AutoPost: true}}, nil
		},
	}

	got := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got.Status != "failed" || got.ReviewID != 100 || got.HTMLURL == "" {
		t.Fatalf("AutoPost partial abandon should preserve landed ReviewID/HTMLURL instead of skipped/closed: %+v", got)
	}
}
