package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

// Both legacy endpoints must return the original receipt with the conflict.
// Resolving the account later should repair the same intent without reposting.
func TestReconcileOwnerConflictReturnsSavedReceipt(t *testing.T) {
	f := newAPIFixture(t)
	book := f.harness.Book
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.PostRecord{ReviewID: 123, PublisherID: 11, PublishID: intent.ID, HTMLURL: "https://example.test/review/123", PostedAt: time.Now()}
	if err := book.FinishPublish(d.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	var viewer atomic.Int64
	viewer.Store(22)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/user" {
			id := viewer.Load()
			fmt.Fprintf(w, `{"login":"viewer%d","id":%d}`, id, id)
			return
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer remote.Close()
	backend := f.backend
	backend.GitHub = &gh.Client{BaseURL: remote.URL, HTTP: remote.Client()}
	server := httptest.NewServer(NewServer(backend).mux)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	for _, implicit := range []bool{false, true} {
		var result runner.PostResult
		if implicit {
			result, err = client.PostDraft(t.Context(), d.ID, nil)
		} else {
			result, err = client.ReconcileDraft(t.Context(), d.ID, intent.ID)
		}
		var conflict *Error
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict || !strings.Contains(err.Error(), "original publishing account") ||
			result.Reconciled || result.ReviewID != rec.ReviewID || result.HTMLURL != rec.HTMLURL || len(result.Warnings) == 0 {
			t.Fatalf("implicit=%t result=%+v err=%v", implicit, result, err)
		}
	}
	viewer.Store(11)
	result, err := client.ReconcileDraft(t.Context(), d.ID, intent.ID)
	saved, loadErr := book.LoadDraft(d.ID)
	if err != nil || !result.Reconciled || result.ReviewID != rec.ReviewID || loadErr != nil || saved.PublishIntent != nil || saved.Posting {
		t.Fatalf("retry: %+v err=%v load=%v", result, err, loadErr)
	}
}
