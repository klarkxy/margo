package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

type postTestServer struct {
	server             *httptest.Server
	mu                 sync.Mutex
	gets               int
	posts              int
	payload            []byte
	replyBody          string
	replyPosts         int
	reviewComments     int
	failReviewComments bool
	failReplies        bool
}

func newPostTestServer(t *testing.T, headSHA, state string) *postTestServer {
	t.Helper()
	ts := &postTestServer{}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			ts.mu.Lock()
			ts.gets++
			ts.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			payload := map[string]any{
				"number":   7,
				"title":    "title",
				"body":     "body",
				"state":    state,
				"draft":    false,
				"html_url": "https://example.test/o/r/pull/7",
				"user":     map[string]any{"login": "alice"},
				"head":     map[string]any{"sha": headSHA},
				"base":     map[string]any{"sha": strings.Repeat("c", 40), "ref": "main"},
			}
			data, _ := json.Marshal(payload)
			_, _ = w.Write(data)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			var payload bytes.Buffer
			_, _ = payload.ReadFrom(r.Body)
			ts.mu.Lock()
			ts.posts++
			ts.payload = append([]byte(nil), payload.Bytes()...)
			ts.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":123,"html_url":"https://example.test/review/123"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/123/comments":
			ts.mu.Lock()
			ts.reviewComments++
			fail := ts.failReviewComments
			ts.mu.Unlock()
			if fail {
				http.Error(w, "readback failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":501,"body":"<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->\nbody","user":{"login":"margo"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/"):
			ts.mu.Lock()
			fail := ts.failReplies
			ts.mu.Unlock()
			if fail {
				http.Error(w, "reply failed", http.StatusInternalServerError)
				return
			}
			var payload struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			ts.mu.Lock()
			ts.replyPosts++
			ts.replyBody = payload.Body
			ts.mu.Unlock()
			_, _ = w.Write([]byte(`{"id":88}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *postTestServer) counts() (gets, posts int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.gets, ts.posts
}

func (ts *postTestServer) requestPayload() []byte {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]byte(nil), ts.payload...)
}

func postTestFinding() finding.Finding {
	return finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh, Path: "x.go", StartLine: 10, EndLine: 12, Title: "bug title", Scenario: "bug scenario", Evidence: []finding.Ref{{Path: "x.go", StartLine: 10, EndLine: 12, Note: "note"}}, Inline: true}
}

func openPostTestDB(t *testing.T) *store.DB {
	t.Helper()
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func savePostTestDraft(t *testing.T, db *store.DB, findings []finding.Finding) store.Draft {
	t.Helper()
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Findings: findings,
	}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func postDeps(db *store.DB, ts *postTestServer) Deps {
	return Deps{DB: db, GitHub: &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client()}}
}

func confirmYes(store.Draft, string) bool { return true }

func TestPostHappyPathPostsExpectedReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	var confirmed store.Draft
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, func(draft store.Draft, preview string) bool {
		confirmed = draft
		return preview != ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if confirmed.ID != d.ID || confirmed.Owner != "o" || confirmed.Number != 7 {
		t.Fatalf("confirm did not receive claimed draft: %#v", confirmed)
	}
	if result.ReviewID != 123 || result.HTMLURL != "https://example.test/review/123" {
		t.Fatalf("result %#v", result)
	}
	gets, posts := ts.counts()
	if gets != 1 || posts != 1 {
		t.Fatalf("gets=%d posts=%d", gets, posts)
	}
	var payload struct {
		CommitID string `json:"commit_id"`
		Body     string `json:"body"`
		Event    string `json:"event"`
		Comments []struct {
			Path      string `json:"path"`
			Body      string `json:"body"`
			Line      int    `json:"line"`
			Side      string `json:"side"`
			StartLine int    `json:"start_line"`
			StartSide string `json:"start_side"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Event != "COMMENT" || payload.CommitID != head {
		t.Fatalf("bad review envelope: %#v", payload)
	}
	if !strings.Contains(payload.Body, `<!-- margo {"head":"`+head+`"} -->`) {
		t.Fatalf("body missing head metadata:\n%s", payload.Body)
	}
	if len(payload.Comments) != 1 {
		t.Fatalf("comments=%d", len(payload.Comments))
	}
	comment := payload.Comments[0]
	if comment.Path != "x.go" || comment.Line != 12 || comment.Side != "RIGHT" || comment.StartLine != 10 || comment.StartSide != "RIGHT" {
		t.Fatalf("bad comment fields: %#v", comment)
	}
	if !strings.Contains(comment.Body, `<!-- margo {"id":"f1","kind":"bug"} -->`) {
		t.Fatalf("comment missing finding metadata:\n%s", comment.Body)
	}
	reloaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != store.DraftPosted || reloaded.Posted == nil || reloaded.Posted.ReviewID != 123 {
		t.Fatalf("posted record not saved: %#v", reloaded)
	}
}

func TestPostRefusalsAndUsageErrors(t *testing.T) {
	tests := []struct {
		name     string
		head     string
		state    string
		drops    []string
		posted   bool
		confirm  func(store.Draft, string) bool
		wantErr  error
		wantText string
	}{
		{name: "stale head", head: strings.Repeat("b", 40), state: "open", confirm: confirmYes, wantErr: ErrRefused, wantText: "draft is stale; run margo pr again"},
		{name: "already posted", head: strings.Repeat("a", 40), state: "open", posted: true, confirm: confirmYes, wantErr: ErrRefused, wantText: "already been posted"},
		{name: "nothing to post", head: strings.Repeat("a", 40), state: "open", drops: []string{"f1"}, confirm: confirmYes, wantErr: ErrRefused, wantText: "nothing to post"},
		{name: "unknown drop id", head: strings.Repeat("a", 40), state: "open", drops: []string{"missing"}, confirm: confirmYes, wantErr: ErrUsage, wantText: "unknown drop ids: missing"},
		{name: "closed PR", head: strings.Repeat("a", 40), state: "closed", confirm: confirmYes, wantErr: ErrRefused, wantText: "only open PRs"},
		{name: "confirm false", head: strings.Repeat("a", 40), state: "open", confirm: func(store.Draft, string) bool { return false }, wantErr: ErrRefused, wantText: "post aborted"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ts := newPostTestServer(t, tc.head, tc.state)
			db := openPostTestDB(t)
			d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			if tc.posted {
				if err := db.MarkDraftPosted(d.ID, store.PostRecord{ReviewID: 1, HTMLURL: "https://example.test/review/1", PostedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			_, err := Post(context.Background(), postDeps(db, ts), d.ID, tc.drops, tc.confirm)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error %v, want %v", err, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("error %q does not contain %q", err, tc.wantText)
			}
			_, posts := ts.counts()
			if posts != 0 {
				t.Fatalf("unexpected post count %d", posts)
			}
			if tc.name == "stale head" || tc.name == "closed PR" {
				loaded, loadErr := db.LoadDraft(d.ID)
				if loadErr != nil {
					t.Fatal(loadErr)
				}
				if loaded.Status != store.DraftStale {
					t.Fatalf("refusal did not mark draft stale: %#v", loaded)
				}
			}
		})
	}
}

func TestPostConfirmFalseReleasesDraft(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	_, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, func(store.Draft, string) bool { return false })
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error %v", err)
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("draft was not released: %v", err)
	}
}

func TestPostWritesPRFindingsAndRepliesResolved(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	f := postTestFinding()
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7", HeadSHA: head, BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en", CreatedAt: time.Now(), Findings: []finding.Finding{f}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old", Path: "x.go", Note: "fixed"}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	old := postTestFinding()
	old.ID = "old"
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]store.PRFinding{}
	for _, row := range rows {
		byID[row.Finding.ID] = row
	}
	if byID["f1"].CommentID != 501 || byID["f1"].Status != store.PRFindingOpen || byID["f1"].PostedDraftID != d.ID {
		t.Fatalf("new row %#v", byID["f1"])
	}
	if byID["old"].Status != store.PRFindingResolved || byID["old"].LastCheckedHead != head {
		t.Fatalf("old row %#v", byID["old"])
	}
	ts.mu.Lock()
	reply := ts.replyBody
	replies := ts.replyPosts
	ts.mu.Unlock()
	if replies != 1 || !strings.HasPrefix(reply, `<!-- margo {"resolved":"old"} -->`) || !strings.Contains(reply, "aaaaaaa") {
		t.Fatalf("reply %d %q", replies, reply)
	}
}

func TestPostReadBackFailureDoesNotReuseOldCommentID(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.failReviewComments = true
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	f := postTestFinding()
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) == 0 {
		t.Fatal("expected readback warning")
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].CommentID != 0 {
		t.Fatalf("comment id fell back to old thread: %#v", rows)
	}
}

func TestPostResolvedWithoutCommentIDGoesInBody(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7", HeadSHA: head, BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en", CreatedAt: time.Now(), Findings: []finding.Finding{}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old title", Path: "x.go", Note: "fixed"}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Body, "## Resolved") || !strings.Contains(payload.Body, "old title") {
		t.Fatalf("resolved missing from body:\n%s", payload.Body)
	}
	ts.mu.Lock()
	replies := ts.replyPosts
	ts.mu.Unlock()
	if replies != 0 {
		t.Fatalf("unexpected replies %d", replies)
	}
}

func TestPostReplyFailureReturnsWarning(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.failReplies = true
	db := openPostTestDB(t)
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7", HeadSHA: head, BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en", CreatedAt: time.Now(), Findings: []finding.Finding{}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old", Path: "x.go", Note: "fixed"}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	old := postTestFinding()
	old.ID = "old"
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, " "), "could not reply") {
		t.Fatalf("warnings %#v", result.Warnings)
	}
}
