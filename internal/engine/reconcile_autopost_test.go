package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

// A write whose result is unknown keeps its publish intent for reconciliation.
// A retry checks GitHub for the original review instead of sending another one.
func TestRunnerPublisherReconcilesUnknownWriteWithoutReposting(t *testing.T) {
	var reviews, reviewLists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"number":1,"state":"open","base":{"repo":{"full_name":"o/r"}},"head":{"sha":"aaa111"},"user":{"login":"author"},"author_association":"MEMBER","requested_reviewers":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			reviewLists.Add(1)
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me","id":7}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/1/reviews":
			reviews.Add(1)
			http.Error(w, "bad gateway", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	h := newHarness(t)
	draft := draftFor("o", "r", 1, "aaa111")
	if err := h.book.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "me"
	cfg.Watch.AutoPost = true
	pub := RunnerPublisher{
		GitHub:      &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()},
		Book:        h.book,
		LoadForPost: func() (store.Config, error) { return cfg, nil },
	}

	res := pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if res.Status != "failed" || !strings.Contains(strings.Join(res.Warnings, " "), "reconcile") {
		t.Fatalf("unknown write result = %+v, want a failed publication with a reconcile step", res)
	}
	if !res.Reconcile {
		t.Fatalf("unknown write result = %+v, want the publication marked for reconciliation", res)
	}
	if got := reviews.Load(); got != 1 {
		t.Fatalf("unknown write result sent %d reviews, want 1", got)
	}
	loaded, err := h.book.LoadDraft(draft.ID)
	if err != nil || loaded.PublishIntent == nil {
		t.Fatalf("unknown write result lost its publish intent: %+v err=%v", loaded.PublishIntent, err)
	}

	// The retry reconciles; it must not send a second review.
	res = pub.AutoPost(context.Background(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got := reviews.Load(); got != 1 {
		t.Fatalf("reconciliation sent %d reviews, want the original one only", got)
	}
	if got := reviewLists.Load(); got == 0 {
		t.Fatal("the retry never listed reviews on GitHub")
	}
}
