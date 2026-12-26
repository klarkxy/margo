package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestPendingDraftsAreFilteredBeforeHistoryLimit(t *testing.T) {
	f := newAPIFixture(t)
	book := f.harness.Book
	now := time.Date(2025, 1, 5, 12, 0, 0, 0, time.UTC)
	save := func(i int, at time.Time, status string, intent *store.PublishIntent) string {
		t.Helper()
		d := store.Draft{
			Owner: "o", Repo: "r", Number: i, HeadSHA: strings.Repeat("a", 40),
			CreatedAt: at, Status: status, PublishIntent: intent,
		}
		if err := book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	oldOpen := save(1, now, store.DraftOpen, nil)
	oldReceipt := save(2, now, store.DraftPosted, &store.PublishIntent{ID: "check-the-receipt"})
	for i := 3; i <= 202; i++ {
		save(i, now.Add(time.Duration(i)*time.Second), store.DraftDiscarded, nil)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	recent, err := client.Drafts(ctx)
	if err != nil || len(recent) != 200 {
		t.Fatalf("legacy history = %d drafts, err = %v", len(recent), err)
	}
	for _, d := range recent {
		if d.Status != store.DraftDiscarded {
			t.Fatalf("history unexpectedly contains old pending draft %q", d.ID)
		}
	}
	first, err := client.PendingDraftsPaged(ctx, 1, "")
	if err != nil || first.Total != 2 || len(first.Drafts) != 1 ||
		first.Drafts[0].ID != oldOpen || first.NextBefore == "" {
		t.Fatalf("first pending page = %+v, err = %v", first, err)
	}
	second, err := client.PendingDraftsPaged(ctx, 1, first.NextBefore)
	if err != nil || second.Total != 2 || len(second.Drafts) != 1 ||
		second.Drafts[0].ID != oldReceipt || !second.Drafts[0].HasPublishIntent || second.NextBefore != "" {
		t.Fatalf("second pending page = %+v, err = %v", second, err)
	}
	tray, err := client.DraftsForTray(ctx)
	if err != nil || len(tray) != 202 || tray[200].ID != oldOpen || tray[201].ID != oldReceipt {
		t.Fatalf("tray drafts count = %d, err = %v; expected both older items and 200 history entries", len(tray), err)
	}
}

func TestTrayDraftsLoadsAdditionalPendingPagesWithoutDuplicates(t *testing.T) {
	f := newAPIFixture(t)
	for i := 1; i <= 205; i++ {
		d := store.Draft{
			Owner: "o", Repo: "r", Number: i, HeadSHA: strings.Repeat("a", 40),
			CreatedAt: time.Date(2025, 1, 5, 12, 0, 0, 0, time.UTC),
		}
		if err := f.harness.Book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	drafts, err := client.DraftsForTray(context.Background())
	if err != nil || len(drafts) != 205 {
		t.Fatalf("tray received %d pending drafts, err = %v", len(drafts), err)
	}
	seen := make(map[string]bool)
	for _, d := range drafts {
		if seen[d.ID] {
			t.Fatalf("duplicate draft %q", d.ID)
		}
		seen[d.ID] = true
	}
}

func TestTrayDraftsFallsBackOnlyWhenPendingEndpointIsMissing(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/drafts":
					_, _ = fmt.Fprint(w, `{"drafts":[{"id":"from-legacy-history","status":"open"}]}`)
				case "/api/pending-drafts":
					w.WriteHeader(code)
				}
			}))
			defer s.Close()
			drafts, err := NewClient(s.URL, "").DraftsForTray(context.Background())
			if code == http.StatusNotFound {
				if err != nil || len(drafts) != 1 || drafts[0].ID != "from-legacy-history" {
					t.Fatalf("legacy fallback = %+v, %v", drafts, err)
				}
			} else if err == nil {
				t.Fatal("pending endpoint error was hidden by historical fallback")
			}
		})
	}
}

func TestPendingDraftETagTracksMembershipAndPosting(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{access: []gh.RepoAccess{}})
	book := f.harness.Book
	draft := store.Draft{Owner: "o", Repo: "r", Number: 1, HeadSHA: strings.Repeat("a", 40)}
	if err := book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	get := func(etag string, status, total int, posting bool) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://"+f.addr+"/api/pending-drafts?limit=1", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("GET status=%d, want %d: %s", w.Code, status, w.Body)
		}
		if status == http.StatusNotModified {
			if w.Body.Len() != 0 {
				t.Fatalf("cached pending page has a response body: %s", w.Body)
			}
			return etag
		}
		gotTag := w.Header().Get("ETag")
		if gotTag == "" || gotTag == etag {
			t.Fatalf("changed draft snapshot has missing or unchanged ETag %q", gotTag)
		}
		var page PendingDraftPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Total != total || len(page.Drafts) != total || (total != 0 && page.Drafts[0].Posting != posting) {
			t.Fatalf("unexpected page %+v", page)
		}
		return gotTag
	}
	etag := get("", http.StatusOK, 1, false)
	get(etag, http.StatusNotModified, 0, false)
	// Startup enables attempt enrichment. This deliberately invalidates the
	// tag even when no draft changed, so drive that transition explicitly.
	f.harness.Start()
	f.harness.Barrier()
	etag = get(etag, http.StatusOK, 1, false)
	get(etag, http.StatusNotModified, 0, false)
	_, token, err := book.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	etag = get(etag, http.StatusOK, 1, true)
	if err := book.ReleaseDraft(draft.ID, token); err != nil {
		t.Fatal(err)
	}
	etag = get(etag, http.StatusOK, 1, false)
	if err := book.DiscardDraft(draft.ID); err != nil {
		t.Fatal(err)
	}
	etag = get(etag, http.StatusOK, 0, false)
	get(etag, http.StatusNotModified, 0, false)
}

func TestPendingDraftsEnrichPublicationFromEngineAttempts(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{access: []gh.RepoAccess{}})
	book := f.harness.Book
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 9, HeadSHA: strings.Repeat("b", 40),
		CreatedAt: time.Date(2025, 1, 5, 12, 0, 0, 0, time.UTC), Status: store.DraftOpen,
	}
	if err := book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	id := "0000000000001e111"
	now := f.harness.Clock.Now()
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, ID: id, At: now.Add(-2 * time.Minute), PR: "o/r#9", Head: d.HeadSHA, Trigger: "watch"},
		{Ev: state.EvFinished, ID: id, At: now.Add(-time.Minute), Head: d.HeadSHA, Outcome: state.OutcomeSucceeded, DraftID: d.ID},
		{Ev: state.EvPublished, ID: id, At: now.Add(-time.Minute), DraftID: d.ID, Publish: &state.Publication{
			Status: "skipped", Reason: "account_unverified", Warnings: []string{"manual confirmation needed"},
		}},
	} {
		if err := f.harness.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	// Before the engine starts its event loop, /api/pending-drafts must return
	// immediately without blocking on the actor.
	beforeStart, err := client.PendingDraftsPaged(context.Background(), 10, "")
	if err != nil || len(beforeStart.Drafts) != 1 || beforeStart.Drafts[0].Trigger != "" {
		t.Fatalf("pending drafts before start = %+v, err = %v", beforeStart, err)
	}
	f.harness.Start()
	f.harness.Barrier()
	page, err := client.PendingDraftsPaged(context.Background(), 10, "")
	if err != nil || len(page.Drafts) != 1 {
		t.Fatalf("pending drafts = %+v, err = %v", page, err)
	}
	got := page.Drafts[0]
	if got.Trigger != "watch" || got.PublishStatus != "skipped" || got.PublishReason != "account_unverified" || len(got.PublishWarnings) != 1 {
		t.Fatalf("enriched DraftSummary = %+v, want watch/skipped/account_unverified", got)
	}
}
