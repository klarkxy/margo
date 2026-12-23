package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestManualPostWaitsForPendingRecheck(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{Config: func(cfg *store.Config) {
		cfg.Watch.AutoPost = false
	}}, stubRepoInfo{})
	book := f.harness.Book
	pr := state.NewPRKey("o", "r", 7)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	bug := finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Title: "lost update", Path: "x.go", StartLine: 1, EndLine: 1}
	original := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: "H1", CreatedAt: at, Findings: []finding.Finding{bug},
		Status: store.DraftPosted, Posted: &store.PostRecord{ReviewID: 11, PostedAt: at},
	}
	if err := book.SaveDraft(&original); err != nil {
		t.Fatal(err)
	}
	if err := book.UpsertPRFindings([]store.PRFinding{{
		Repo: "o/r", Number: 7, Finding: bug, Status: store.PRFindingOpen,
		CommentID: 1, PostedDraftID: original.ID, LastCheckedHead: original.HeadSHA,
	}}); err != nil {
		t.Fatal(err)
	}
	finish := func(id, head string) state.AttemptEvent {
		return state.AttemptEvent{Ev: state.EvFinished, ID: id, At: at, Outcome: state.OutcomeSucceeded, PR: pr.String(), Head: head}
	}
	const stale, latest = "previously resolved", "still loses updates"
	group := state.RecheckKey{FindingID: bug.ID, DraftID: original.ID, Head: "H1", RootID: 1, GroupID: 10}
	members := []state.RecheckTrigger{{CommentID: 3, UpdatedAt: at}, {CommentID: 4, UpdatedAt: at}}
	first, unread := group.WithTriggers(members[:1]), group.WithTriggers(members)
	row, ok := book.RecheckTarget(pr, first)
	if !ok {
		t.Fatal("missing original finding")
	}
	result := finding.Recheck{ID: bug.ID, Kind: bug.Kind, Severity: bug.Severity, Title: bug.Title, Status: finding.RecheckResolved, Note: stale}
	if applied, err := book.ApplyRecheck(pr, first, row, result, finish("close", "H1")); !applied || err != nil {
		t.Fatalf("close group: %v, %v", applied, err)
	}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "H2"}
	if err := book.SaveDraftWithRecheckHandoff(&draft, finish("push", "H2"), nil, []state.RecheckKey{unread}); err != nil {
		t.Fatal(err)
	}
	row, ok = book.RecheckTarget(pr, unread)
	if !ok || !row.ClosedByRecheck() || row.RecheckHead(unread) != "H2" || !reflect.DeepEqual(draft.PendingRechecks, []string{bug.ID}) {
		t.Fatalf("missing H2 handoff: %+v, pending %v", row, draft.PendingRechecks)
	}

	var calls, posts atomic.Int32
	var ready atomic.Bool
	release := make(chan struct{})
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if !ready.Load() {
			http.Error(w, "recheck pending", http.StatusBadRequest)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"base":{"repo":{"full_name":"o/r"}},"state":"open","head":{"sha":"H2"}}`)
		case "POST /repos/o/r/pulls/7/reviews":
			posts.Add(1)
			var review struct {
				CommitID string `json:"commit_id"`
				Body     string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&review); err != nil || review.CommitID != "H2" || !strings.Contains(review.Body, latest) || strings.Contains(review.Body, stale) {
				t.Errorf("unexpected review: %+v, %v", review, err)
			}
			<-release
			fmt.Fprint(w, `{"id":123,"html_url":"https://example.test/review/123","submitted_at":"2026-01-03T03:04:05Z"}`)
		default:
			t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer github.Close()
	backend := f.backend
	backend.GitHub = &gh.Client{BaseURL: github.URL, HTTP: github.Client()}
	server := httptest.NewServer(NewServer(backend).mux)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	snapshot := func() state.PRDoc {
		t.Helper()
		doc, found, err := f.harness.Store.LoadPR(pr)
		if err != nil || !found {
			t.Fatalf("load PR: found=%v, %v", found, err)
		}
		return doc
	}
	before := snapshot()
	_, err := client.PostDraft(ctx, draft.ID, nil)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || calls.Load() != 0 {
		t.Fatalf("pending post: %v, GitHub calls=%d", err, calls.Load())
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("pending post changed PR: before=%+v after=%+v", before, after)
	}
	result.Status, result.Note = finding.RecheckOpen, latest
	if applied, err := book.ApplyRecheck(pr, unread, row, result, finish("reopen", "H2")); !applied || err != nil {
		t.Fatalf("apply H2 recheck: %v, %v", applied, err)
	}

	// Hold the winning POST until the other caller receives its refusal.
	ready.Store(true)
	done := make(chan error, 2)
	for range 2 {
		go func() {
			posted, err := client.PostDraft(ctx, draft.ID, nil)
			if err == nil && posted.ReviewID != 123 {
				err = fmt.Errorf("unexpected review ID %d", posted.ReviewID)
			}
			done <- err
		}()
	}
	refused := <-done
	close(release)
	published := <-done
	if !errors.As(refused, &apiErr) || apiErr.Status != http.StatusConflict || published != nil || posts.Load() != 1 {
		t.Fatalf("concurrent posts: first=%v second=%v review POSTs=%d", refused, published, posts.Load())
	}
}
