package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type postTestServer struct {
	locked             bool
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
	repoLabels         []string
	issueLabels        []string
	repoLabelRequests  int
	issueLabelRequests int
	removedLabels      []string
	addedLabels        []string
	failRepoLabels     bool
	failIssueLabels    bool
	failRemoveLabels   bool
	failAddLabels      bool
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
			ts.mu.Lock()
			locked := ts.locked
			ts.mu.Unlock()
			payload := map[string]any{
				"number":   7,
				"title":    "title",
				"body":     "body",
				"state":    state,
				"draft":    false,
				"locked":   locked,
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
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			ts.mu.Lock()
			ts.repoLabelRequests++
			fail := ts.failRepoLabels
			names := append([]string(nil), ts.repoLabels...)
			ts.mu.Unlock()
			if fail {
				http.Error(w, "repo labels failed", http.StatusInternalServerError)
				return
			}
			writeLabelNames(w, names)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
			ts.mu.Lock()
			ts.issueLabelRequests++
			fail := ts.failIssueLabels
			names := append([]string(nil), ts.issueLabels...)
			ts.mu.Unlock()
			if fail {
				http.Error(w, "issue labels failed", http.StatusInternalServerError)
				return
			}
			writeLabelNames(w, names)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/7/labels/"):
			name := strings.TrimPrefix(r.URL.Path, "/repos/o/r/issues/7/labels/")
			ts.mu.Lock()
			fail := ts.failRemoveLabels
			if !fail {
				ts.removedLabels = append(ts.removedLabels, name)
				kept := ts.issueLabels[:0]
				for _, item := range ts.issueLabels {
					if item != name {
						kept = append(kept, item)
					}
				}
				ts.issueLabels = kept
			}
			ts.mu.Unlock()
			if fail {
				http.Error(w, "remove failed", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
			var payload struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			ts.mu.Lock()
			fail := ts.failAddLabels
			if !fail {
				ts.addedLabels = append(ts.addedLabels, payload.Labels...)
				ts.issueLabels = append(ts.issueLabels, payload.Labels...)
			}
			ts.mu.Unlock()
			if fail {
				http.Error(w, "add failed", http.StatusInternalServerError)
				return
			}
			writeLabelNames(w, payload.Labels)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.server.Close)
	return ts
}

func writeLabelNames(w http.ResponseWriter, names []string) {
	w.Header().Set("Content-Type", "application/json")
	items := make([]map[string]string, 0, len(names))
	for _, name := range names {
		items = append(items, map[string]string{"name": name})
	}
	data, _ := json.Marshal(items)
	_, _ = w.Write(data)
}

func (ts *postTestServer) setLocked(locked bool) {
	ts.mu.Lock()
	ts.locked = locked
	ts.mu.Unlock()
}

func (ts *postTestServer) counts() (gets, posts int) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.gets, ts.posts
}

func (ts *postTestServer) labelCounts() (repoGets, issueGets int, removed, added []string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.repoLabelRequests, ts.issueLabelRequests, append([]string(nil), ts.removedLabels...), append([]string(nil), ts.addedLabels...)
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

func TestPostRebuttedFindingRecordsExplainedApproval(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	f := postTestFinding()
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	note := "The caller already checks the precondition at caller.go:12."
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Language: "en",
		Rechecks: []finding.Recheck{{ID: f.ID, Status: finding.RecheckRebutted, Severity: f.Severity, Title: f.Title, Path: f.Path, Note: note}},
	}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings %v", result.Warnings)
	}
	var payload struct{ Body string }
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Review: approved", "## Verified rebuttals", f.Title, note} {
		if !strings.Contains(payload.Body, want) {
			t.Errorf("review body missing %q:\n%s", want, payload.Body)
		}
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Status != store.PRFindingRebutted || rows[0].LastCheckedHead != head {
		t.Fatalf("unexpected finding rows: %#v", rows)
	}
	d.Rechecks = nil
	preview, err := PreviewDraft(db, d, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "Review: approved") {
		t.Fatalf("rebutted finding still blocks later drafts:\n%s", preview)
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

func TestPostZeroFindingsPostsBodyOnlyApprovedReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, nil)
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	var payload struct {
		Body     string `json:"body"`
		Comments []struct {
			Path string `json:"path"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Comments) != 0 {
		t.Fatalf("unexpected comments %#v", payload.Comments)
	}
	for _, part := range []string{"Review: approved", "Reviewer: [Margo](https://github.com/klarkxy/margo) (model) @ `aaaaaaa`", "0 findings"} {
		if !strings.Contains(payload.Body, part) {
			t.Fatalf("body missing %q:\n%s", part, payload.Body)
		}
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("draft status %q", loaded.Status)
	}
}

func TestPostDropOnlyFindingStillPostsBodyOnlyReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	_, err := Post(context.Background(), postDeps(db, ts), d.ID, []string{"f1"}, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Body     string `json:"body"`
		Comments []struct {
			Path string `json:"path"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Comments) != 0 || !strings.Contains(payload.Body, "Review: approved") {
		t.Fatalf("body-only approved review not posted:\n%s\ncomments %#v", payload.Body, payload.Comments)
	}
}

func TestPostSameHeadReviewUsesUnresolvedFindingsForVerdict(t *testing.T) {
	for _, tc := range []struct {
		name        string
		priorStatus string
		rechecks    []finding.Recheck
		verdict     string
	}{
		{name: "open", priorStatus: store.PRFindingOpen, verdict: "changes-requested"},
		{name: "unclear", priorStatus: store.PRFindingUnclear, verdict: "needs-decision"},
		{name: "dismissed", priorStatus: store.PRFindingDismissed, verdict: "approved"},
		{
			name: "explicitly resolved", priorStatus: store.PRFindingOpen, verdict: "approved",
			rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Severity: finding.SeverityHigh}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := openPostTestDB(t)
			first := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			ts := newPostTestServer(t, first.HeadSHA, "open")
			ts.repoLabels = allTestRepoLabels()
			deps := postDeps(db, ts)
			deps.Config.Labels = testLabelsConfig()
			if _, err := Post(ctx, deps, first.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			if tc.priorStatus != store.PRFindingOpen {
				if err := db.SetPRFindingStatus("o/r", 7, "f1", tc.priorStatus, first.HeadSHA); err != nil {
					t.Fatal(err)
				}
			}
			second := first
			second.ID = ""
			second.Findings = nil
			second.Rechecks = tc.rechecks
			if err := db.SaveDraft(&second); err != nil {
				t.Fatal(err)
			}
			wantLine := "\nReview: " + tc.verdict + "\n"
			preview, err := PreviewDraft(db, second, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(preview, wantLine) {
				t.Fatalf("preview missing %q:\n%s", wantLine, preview)
			}
			result, err := Post(ctx, deps, second.ID, nil, confirmYes)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Warnings) != 0 {
				t.Fatalf("warnings %v", result.Warnings)
			}
			var payload struct {
				Body     string             `json:"body"`
				Comments []gh.ReviewComment `json:"comments"`
			}
			if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(payload.Body, wantLine) || len(payload.Comments) != 0 {
				t.Fatalf("unexpected review payload: %+v", payload)
			}
			ts.mu.Lock()
			labels := slices.Clone(ts.issueLabels)
			replyPosts := ts.replyPosts
			ts.mu.Unlock()
			if tc.verdict != "approved" {
				want := "bug title (`x.go:10`) · [Original comment](https://example.test/o/r/pull/7#discussion_r501)"
				if !strings.Contains(preview, want) || !strings.Contains(payload.Body, want) || replyPosts != 0 {
					t.Fatalf("want %q in preview and posted body without thread replies; got %d replies\npreview:\n%s\nbody:\n%s", want, replyPosts, preview, payload.Body)
				}
			}
			slices.Sort(labels)
			if want := []string{"review/" + tc.verdict, "reviewed-by/other"}; !slices.Equal(labels, want) {
				t.Fatalf("labels %v, want %v", labels, want)
			}
		})
	}
}

func TestPostedReviewKeepsVerdictAfterPriorFindingIsResolved(t *testing.T) {
	ctx := context.Background()
	db := openPostTestDB(t)
	first := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	ts := newPostTestServer(t, first.HeadSHA, "open")
	deps := postDeps(db, ts)
	if _, err := Post(ctx, deps, first.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
	second := savePostTestDraft(t, db, nil)
	if _, err := Post(ctx, deps, second.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
		t.Fatal(err)
	}
	want := "\nReview: changes-requested\n"
	if !strings.Contains(payload.Body, want) {
		t.Fatalf("published body missing %q:\n%s", want, payload.Body)
	}
	wantBlocker := "- 🟠 **Open:** bug title (`x.go:10`) · [Original comment](https://example.test/o/r/pull/7#discussion_r501)"
	if !strings.Contains(payload.Body, wantBlocker) {
		t.Fatalf("published body missing %q:\n%s", wantBlocker, payload.Body)
	}
	resolution := store.Draft{
		Owner: first.Owner, Repo: first.Repo, Number: first.Number, HeadSHA: first.HeadSHA,
		Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Severity: finding.SeverityHigh}},
	}
	if err := db.SaveDraft(&resolution); err != nil {
		t.Fatal(err)
	}
	if _, err := Post(ctx, deps, resolution.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
	historical, err := db.LoadDraft(second.ID)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := PreviewDraft(db, historical, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, want) {
		t.Fatalf("posted preview missing original verdict %q:\n%s", want, preview)
	}
	if !strings.Contains(preview, payload.Body) {
		t.Fatalf("posted preview missing original body:\n%s\npreview:\n%s", payload.Body, preview)
	}
}

func TestPostLabelsUnconfiguredMakesNoLabelRequests(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	if _, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes); err != nil {
		t.Fatal(err)
	}
	repoGets, issueGets, removed, added := ts.labelCounts()
	if repoGets != 0 || issueGets != 0 || len(removed) != 0 || len(added) != 0 {
		t.Fatalf("label requests repo=%d issue=%d removed=%v added=%v", repoGets, issueGets, removed, added)
	}
}

func testLabelsConfig() store.LabelsConfig {
	return store.LabelsConfig{
		Approved:         "review/approved",
		ChangesRequested: "review/changes-requested",
		NeedsDecision:    "review/needs-decision",
		ReReview:         "review/re-review",
		Reviewer:         "reviewed-by/other",
	}
}

func allTestRepoLabels() []string {
	return []string{"review/approved", "review/changes-requested", "review/needs-decision", "review/re-review", "reviewed-by/other", "unrelated"}
}

func TestPostConfiguredLabelsRemovesStaleAndAddsTargetAndReviewer(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.repoLabels = allTestRepoLabels()
	ts.issueLabels = []string{"review/re-review", "review/approved", "unrelated"}
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.Config.Labels = testLabelsConfig()
	result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	repoGets, issueGets, removed, added := ts.labelCounts()
	if repoGets != 1 || issueGets != 1 {
		t.Fatalf("label fetches repo=%d issue=%d", repoGets, issueGets)
	}
	if strings.Join(removed, ",") != "review/approved,review/re-review" {
		t.Fatalf("removed %v", removed)
	}
	if strings.Join(added, ",") != "review/changes-requested,reviewed-by/other" {
		t.Fatalf("added %v", added)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("draft status %q", loaded.Status)
	}
}

func TestPostSkipsConfiguredLabelMissingFromRepoWithWarning(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.repoLabels = []string{"review/approved", "review/needs-decision", "review/re-review", "reviewed-by/other"}
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.Config.Labels = testLabelsConfig()
	result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(result.Warnings, "\n")
	if !strings.Contains(joined, `label "review/changes-requested" does not exist in o/r; skipped`) {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	_, _, _, added := ts.labelCounts()
	if strings.Join(added, ",") != "reviewed-by/other" {
		t.Fatalf("added %v", added)
	}
}

func TestPostLabelAPIErrorIsWarningAndDraftStillPosted(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.failRepoLabels = true
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.Config.Labels = testLabelsConfig()
	result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, "\n"), "could not list repository labels") {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("draft status %q", loaded.Status)
	}
}
