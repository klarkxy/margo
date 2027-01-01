package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	server              *httptest.Server
	mu                  sync.Mutex
	gets                int
	posts               int
	payload             []byte
	loseReviewResponse  bool
	rejectReviewStatus  int
	rateLimitReview     bool
	abuseLimitReview    bool
	truncateReviewBody  bool
	oversizeReviewBody  bool
	leavePendingReview  bool
	pendingReview       []byte
	pendingWithoutHead  bool
	listedReviewCommit  string
	omitPendingListItem bool
	reviewListError     bool
	reviewDeleteError   bool
	submittedAt         time.Time
	hideSubmittedReview bool
	installationAuth    bool
	currentLogin        string
	rateLimitIdentity   bool
	reviewLookups       int
	overlapReviewPages  bool
	replyBody           string
	replyPosts          int
	replyPath           string
	loseReplyResponse   bool
	reviewComments      int
	failReviewComments  bool
	emptyReviewComments bool
	failCommentPage2    bool
	secondComment       bool
	replyErrorStatus    int
	replyListStatus     int
	threadStatus        int
	threadError         string
	repoLabels          []string
	issueLabels         []string
	repoLabelRequests   int
	issueLabelRequests  int
	removedLabels       []string
	addedLabels         []string
	repoLabelsStatus    int
	failIssueLabels     bool
	failRemoveLabels    bool
	labelAddErrorStatus int
	rateLimitLabelAdd   bool
	locked              bool
	failReplies         bool
	failRepoLabels      bool
	failAddLabels       bool
}

func newPostTestServer(t *testing.T, headSHA, state string) *postTestServer {
	t.Helper()
	ts := &postTestServer{}
	ts.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			if ts.installationAuth {
				http.Error(w, "Resource not accessible by integration", http.StatusForbidden)
				return
			}
			ts.mu.Lock()
			login := ts.currentLogin
			rateLimited := ts.rateLimitIdentity
			ts.mu.Unlock()
			if rateLimited {
				http.Error(w, "identity rate limited", http.StatusTooManyRequests)
				return
			}
			if login == "" {
				login = "Margo"
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"login": login})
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
				"base":     map[string]any{"repo": map[string]any{"full_name": "o/r"}, "sha": strings.Repeat("c", 40), "ref": "main"},
			}
			data, _ := json.Marshal(payload)
			_, _ = w.Write(data)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			var payload bytes.Buffer
			_, _ = payload.ReadFrom(r.Body)
			ts.mu.Lock()
			ts.posts++
			rejected := ts.rejectReviewStatus
			rateLimited, abuseLimited := ts.rateLimitReview, ts.abuseLimitReview
			truncated := ts.truncateReviewBody
			oversized := ts.oversizeReviewBody
			if rejected == 0 || rateLimited {
				ts.payload = append([]byte(nil), payload.Bytes()...)
			} else if ts.leavePendingReview {
				ts.pendingReview = append([]byte(nil), payload.Bytes()...)
			}
			lost := ts.loseReviewResponse
			submittedAt := ts.submittedAt
			ts.mu.Unlock()
			if abuseLimited {
				w.Header().Set("X-RateLimit-Remaining", "4999")
				w.WriteHeader(rejected)
				fmt.Fprint(w, `{"message":"You have triggered an abuse detection mechanism. Please wait a few minutes before you try again."}`)
				return
			}
			if rateLimited {
				w.Header().Set("Retry-After", "60")
			}
			if oversized {
				w.WriteHeader(rejected)
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			if truncated {
				w.Header().Set("Content-Length", "50")
				if rejected == http.StatusMovedPermanently {
					w.Header().Set("Location", "/renamed")
				}
				if rejected != 0 {
					w.WriteHeader(rejected)
				}
				_, _ = w.Write([]byte("{"))
				return
			}
			if rejected != 0 {
				http.Error(w, "review rejected", rejected)
				return
			}
			if lost {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Content-Type", "application/json")
			if submittedAt.IsZero() {
				submittedAt = time.Now()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 123, "html_url": "https://example.test/review/123", "submitted_at": submittedAt})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			ts.mu.Lock()
			ts.reviewLookups++
			payload := append([]byte(nil), ts.payload...)
			pending := append([]byte(nil), ts.pendingReview...)
			pendingWithoutHead := ts.pendingWithoutHead
			listedReviewCommit := ts.listedReviewCommit
			omitPendingListItem := ts.omitPendingListItem
			fail := ts.reviewListError
			hide := ts.hideSubmittedReview
			overlap := ts.overlapReviewPages
			rateLimited := ts.rateLimitReview
			submittedAt := ts.submittedAt
			ts.mu.Unlock()
			if fail {
				http.Error(w, "review listing failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("page") != "2" {
				next := r.URL.Query()
				next.Set("page", "2")
				w.Header().Set("Link", "<"+r.URL.Path+"?"+next.Encode()+`>; rel="next"`)
				if !overlap {
					_, _ = w.Write([]byte("[]"))
					return
				}
			}
			var request struct {
				Body     string `json:"body"`
				CommitID string `json:"commit_id"`
			}
			if len(pending) != 0 {
				_ = json.Unmarshal(pending, &request)
				if listedReviewCommit != "" {
					request.CommitID = listedReviewCommit
				}
				var commitID any = request.CommitID
				if pendingWithoutHead {
					commitID = nil
				}
				otherBody := request.Body
				if rateLimited {
					otherBody = "another review"
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 124, "body": otherBody, "commit_id": commitID, "state": "PENDING", "user": map[string]string{"login": "other"}},
					{"id": 125, "body": request.Body, "commit_id": commitID, "state": "PENDING", "user": map[string]string{"login": "margo"}},
				})
				return
			}
			if hide || len(payload) == 0 {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.Unmarshal(payload, &request)
			if listedReviewCommit != "" {
				request.CommitID = listedReviewCommit
			}
			if submittedAt.IsZero() {
				submittedAt = time.Now()
			}
			otherBody := request.Body
			if rateLimited {
				otherBody = "another review"
			}
			reviews := []map[string]any{
				{"id": 124, "node_id": "other-review", "body": request.Body, "commit_id": request.CommitID, "state": "COMMENTED", "submitted_at": submittedAt, "user": map[string]string{"login": "other"}},
				{"id": 123, "node_id": "margo-review", "body": request.Body, "commit_id": request.CommitID, "state": "COMMENTED", "submitted_at": submittedAt, "user": map[string]string{"login": "margo"}, "html_url": "https://example.test/review/123"},
			}
			if !omitPendingListItem {
				reviews = append([]map[string]any{{"id": 122, "body": otherBody, "commit_id": request.CommitID, "state": "PENDING", "user": map[string]string{"login": "margo"}}}, reviews...)
			}
			_ = json.NewEncoder(w).Encode(reviews)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/o/r/pulls/7/reviews/122":
			ts.mu.Lock()
			ts.omitPendingListItem = true
			ts.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/o/r/pulls/7/reviews/125":
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.reviewDeleteError {
				http.Error(w, "review deletion failed", http.StatusInternalServerError)
				return
			}
			ts.pendingReview = nil
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/123/comments":
			ts.mu.Lock()
			ts.reviewComments++
			fail := ts.failReviewComments
			empty := ts.emptyReviewComments
			failLaterPage := ts.failCommentPage2
			second := ts.secondComment
			ts.mu.Unlock()
			if fail {
				http.Error(w, "readback failed", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if empty {
				_, _ = w.Write([]byte("[]"))
				return
			}
			if failLaterPage {
				if r.URL.Query().Get("page") == "2" {
					http.Error(w, "second page readback failed", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Link", "<"+r.URL.Path+`?page=2>; rel="next"`)
			}
			first := `{"id":501,"body":"<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->\nbody","user":null}`
			if second {
				first += `,{"id":502,"body":"<!-- margo {\"id\":\"f2\",\"kind\":\"bug\"} -->\nbody","user":null}`
			}
			fmt.Fprint(w, "["+first+"]")
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			w.Header().Set("Content-Type", "application/json")
			if ts.threadStatus != 0 {
				w.WriteHeader(ts.threadStatus)
				return
			}
			if ts.threadError != "" {
				fmt.Fprint(w, ts.threadError)
				return
			}
			if ts.installationAuth {
				var query struct {
					Query     string
					Variables struct{ ID string }
				}
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil || !strings.Contains(query.Query, "viewerDidAuthor") {
					http.Error(w, "expected authorship query", http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]bool{"viewerDidAuthor": query.Variables.ID == "margo-review"}}})
				return
			}
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/comments":
			ts.mu.Lock()
			body, path := ts.replyBody, ts.replyPath
			status := ts.replyListStatus
			ts.mu.Unlock()
			if status != 0 {
				http.Error(w, "listing replies failed", status)
				return
			}
			if body == "" {
				fmt.Fprint(w, "[]")
				return
			}
			var threadID int64
			_, _ = fmt.Sscanf(path, "/repos/o/r/pulls/7/comments/%d/replies", &threadID)
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 88, "in_reply_to_id": threadID, "body": body}})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/"):
			ts.mu.Lock()
			status := ts.replyErrorStatus
			ts.mu.Unlock()
			if status != 0 {
				http.Error(w, "reply failed", status)
				return
			}
			var payload struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			ts.mu.Lock()
			ts.replyPosts++
			ts.replyBody = payload.Body
			ts.replyPath = r.URL.Path
			lost := ts.loseReplyResponse
			ts.mu.Unlock()
			if lost {
				http.Error(w, "reply response lost", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(`{"id":88}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			ts.mu.Lock()
			ts.repoLabelRequests++
			status := ts.repoLabelsStatus
			names := append([]string(nil), ts.repoLabels...)
			ts.mu.Unlock()
			if status != 0 {
				http.Error(w, "repo labels failed", status)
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
			status, limited := ts.labelAddErrorStatus, ts.rateLimitLabelAdd
			if status == 0 {
				ts.addedLabels = append(ts.addedLabels, payload.Labels...)
				ts.issueLabels = append(ts.issueLabels, payload.Labels...)
			}
			ts.mu.Unlock()
			if status != 0 {
				if limited {
					w.WriteHeader(status)
					fmt.Fprint(w, `{"message":"You have exceeded a secondary rate limit."}`)
					return
				}
				http.Error(w, "add failed", status)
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
	return finding.Finding{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", StartLine: 10, EndLine: 12, Title: "bug title", Scenario: "bug scenario", Evidence: []finding.Ref{{Path: "x.go", StartLine: 10, EndLine: 12, Note: "note"}}, Inline: true}
}

func openPostTestDB(t *testing.T) testLedger {
	t.Helper()
	return openBookLedger(t)
}

func savePostTestDraft(t *testing.T, db testLedger, findings []finding.Finding) store.Draft {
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

func postDeps(db testLedger, ts *postTestServer) Deps {
	return Deps{Ledger: db, GitHub: &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client()}}
}

func confirmYes(store.Draft, string) bool { return true }

func TestPostHappyPathPostsExpectedReview(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostHappyPathPostsExpectedReviewBody(t, lf)
		})
	}
}

func testPostHappyPathPostsExpectedReviewBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRefusalsAndUsageErrorsBody(t, lf)
		})
	}
}

func testPostRefusalsAndUsageErrorsBody(t *testing.T, lf ledgerFactory) {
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
			db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostConfirmFalseReleasesDraftBody(t, lf)
		})
	}
}

func testPostConfirmFalseReleasesDraftBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostWritesPRFindingsAndRepliesResolvedBody(t, lf)
		})
	}
}

func testPostWritesPRFindingsAndRepliesResolvedBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	loaded, err := db.LoadDraft(d.ID)
	if err != nil || loaded.Posted == nil || loaded.Posted.ReplyIDs[88] != 42 {
		t.Fatalf("missing local reply receipt: %#v, %v", loaded.Posted, err)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRebuttedFindingRecordsExplainedApprovalBody(t, lf)
		})
	}
}

func testPostRebuttedFindingRecordsExplainedApprovalBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, want := range []string{"Review: approved", "<summary>Verified rebuttals (", f.Title, note} {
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name+"/transport failure", func(t *testing.T) { testPostReadBackFailure(t, lf, true) })
		t.Run(lf.name+"/incomplete successful response", func(t *testing.T) { testPostReadBackFailure(t, lf, false) })
	}
}

func testPostReadBackFailure(t *testing.T, lf ledgerFactory, fail bool) {
	t.Helper()
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.failReviewComments = fail
	ts.emptyReviewComments = !fail
	ts.repoLabels = allTestRepoLabels()
	db := lf.open(t)
	f := postTestFinding()
	old := postTestFinding()
	old.ID = "old"
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Language: "en", Findings: []finding.Finding{f},
		Rechecks: []finding.Recheck{{ID: old.ID, Status: finding.RecheckResolved}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 43}}); err != nil {
		t.Fatal(err)
	}
	deps := postDeps(db, ts)
	deps.Config.Labels = testLabelsConfig()
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: f, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("expected visible pending error, got %v", err)
	}
	if len(result.Warnings) == 0 {
		t.Fatal("expected readback warning")
	}
	rows, err := db.PRFindings("o/r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Finding.ID != f.ID || rows[0].CommentID != 0 {
		t.Fatalf("comment id fell back to old thread: %#v", rows)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil || loaded.Posted == nil || loaded.PublishIntent == nil {
		t.Fatalf("receipt with pending comment repair: %#v, %v", loaded, err)
	}
	ts.mu.Lock()
	repliesBeforeRepair := ts.replyPosts
	ts.failReviewComments = false
	ts.emptyReviewComments = false
	ts.mu.Unlock()
	if repoGets, _, _, _ := ts.labelCounts(); repoGets != 1 || repliesBeforeRepair != 1 {
		t.Fatalf("expected one label sync and one known-thread reply despite pending comment repair, got %d and %d", repoGets, repliesBeforeRepair)
	}
	if result, err := Post(context.Background(), deps, d.ID, nil, nil); err != nil || result.ReviewID != 123 {
		t.Fatalf("repair result %#v, %v", result, err)
	}
	rows, err = db.PRFindings("o/r", 7)
	if err != nil || len(rows) != 2 || rows[0].Finding.ID != f.ID || rows[0].CommentID != 501 {
		t.Fatalf("comment repair: %#v, %v", rows, err)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("posts %d", posts)
	}
	if _, err := Post(context.Background(), deps, d.ID, nil, confirmYes); !errors.Is(err, ErrRefused) {
		t.Fatalf("completed recovery must refuse another post: %v", err)
	}
	ts.mu.Lock()
	replies := ts.replyPosts
	ts.mu.Unlock()
	if repoGets, _, _, added := ts.labelCounts(); repoGets != 1 || len(added) == 0 || replies != 1 {
		t.Fatalf("expected one label sync and one reply, got %d label syncs (%v added) and %d replies", repoGets, added, replies)
	}
}

func TestPostReconciliationKeepsAvailableIDsAndClearsIntent(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostReconciliationKeepsAvailableIDsAndClearsIntentBody(t, lf)
		})
	}
}

func testPostReconciliationKeepsAvailableIDsAndClearsIntentBody(t *testing.T, lf ledgerFactory) {
	for _, failLaterPage := range []bool{false, true} {
		t.Run(fmt.Sprint("later page fails=", failLaterPage), func(t *testing.T) {
			ctx := context.Background()
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.emptyReviewComments = true
			db := lf.open(t)
			f1 := postTestFinding()
			f2 := postTestFinding()
			f2.ID, f2.Path = "f2", "y.go"
			draft := savePostTestDraft(t, db, []finding.Finding{f1, f2})
			deps := postDeps(db, ts)
			if _, err := Post(ctx, deps, draft.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
				t.Fatalf("initial incomplete readback: %v", err)
			}
			loaded, err := db.LoadDraft(draft.ID)
			if err != nil || loaded.Posted == nil || loaded.PublishIntent == nil {
				t.Fatalf("initial partial receipt: %#v, %v", loaded, err)
			}
			ts.mu.Lock()
			ts.emptyReviewComments = false
			ts.failCommentPage2 = failLaterPage
			ts.mu.Unlock()
			result, err := Reconcile(ctx, deps, draft.ID, loaded.PublishIntent.ID)
			if !errors.Is(err, store.ErrPublishPending) || result.ReviewID != 123 || result.Reconciled || len(result.Warnings) == 0 {
				t.Fatalf("incomplete readback must remain retryable: %#v, %v", result, err)
			}
			rows, err := db.PRFindings("o/r", 7)
			if err != nil || len(rows) != 2 || rows[0].CommentID != 501 || rows[1].CommentID != 0 {
				t.Fatalf("available IDs must be persisted even when retryable: %#v, %v", rows, err)
			}
			ts.mu.Lock()
			ts.failCommentPage2 = false
			ts.secondComment = true
			ts.mu.Unlock()
			result, err = Reconcile(ctx, deps, draft.ID, loaded.PublishIntent.ID)
			if err != nil || !result.Reconciled || result.ReviewID != 123 {
				t.Fatalf("complete recovery: %#v, %v", result, err)
			}
			loaded, err = db.LoadDraft(draft.ID)
			if err != nil || loaded.Posted == nil || loaded.PublishIntent != nil {
				t.Fatalf("completed receipt: %#v, %v", loaded, err)
			}
			rows, err = db.PRFindings("o/r", 7)
			if err != nil || len(rows) != 2 || rows[0].CommentID != 501 || rows[1].CommentID != 502 {
				t.Fatalf("repaired ledger: %#v, %v", rows, err)
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("review POSTs: %d", posts)
			}
		})
	}
}

func TestPostResolvedWithoutCommentIDGoesInBody(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostResolvedWithoutCommentIDGoesInBodyBody(t, lf)
		})
	}
}

func testPostResolvedWithoutCommentIDGoesInBodyBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	if !strings.Contains(payload.Body, "<summary>Resolved (") || !strings.Contains(payload.Body, "old title") {
		t.Fatalf("resolved missing from body:\n%s", payload.Body)
	}
	ts.mu.Lock()
	replies := ts.replyPosts
	ts.mu.Unlock()
	if replies != 0 {
		t.Fatalf("unexpected replies %d", replies)
	}
}

func TestPostRepairUsesOriginalResolutionThread(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRepairUsesOriginalResolutionThreadBody(t, lf)
		})
	}
}

func testPostRepairUsesOriginalResolutionThreadBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.failReviewComments = true
	db := lf.open(t)
	old := postTestFinding()
	old.ID = "old"
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, Language: "en",
		Findings: []finding.Finding{postTestFinding()},
		Rechecks: []finding.Recheck{{ID: old.ID, Status: finding.RecheckResolved}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	entry := store.PRFinding{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}
	if err := db.UpsertPRFindings([]store.PRFinding{entry}); err != nil {
		t.Fatal(err)
	}
	deps := postDeps(db, ts)
	if _, err := Post(ctx, deps, d.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatalf("expected pending comment repair: %v", err)
	}
	ts.mu.Lock()
	if ts.replyPosts != 1 || ts.replyPath != "/repos/o/r/pulls/7/comments/42/replies" {
		t.Errorf("saved receipt sent %d replies, last to %s", ts.replyPosts, ts.replyPath)
	}
	ts.mu.Unlock()
	entry.CommentID = 99
	entry.LastCheckedHead = strings.Repeat("b", 40)
	if err := db.UpsertPRFindings([]store.PRFinding{entry}); err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.failReviewComments = false
	ts.emptyReviewComments = true
	ts.mu.Unlock()
	if result, err := Post(ctx, deps, d.ID, nil, nil); !errors.Is(err, store.ErrPublishPending) || result.Reconciled || len(result.Warnings) == 0 {
		t.Fatalf("missing comments should remain repairable: %#v, %v", result, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.replyPosts != 1 || ts.replyPath != "/repos/o/r/pulls/7/comments/42/replies" {
		t.Fatalf("repair sent %d replies, last to %s", ts.replyPosts, ts.replyPath)
	}
}

func TestPostReplyFailureReturnsWarning(t *testing.T) {
	for _, lf := range ledgerFactories {
		testPostReplyFailureFactories(t, lf)
	}
}

func testPostReplyFailureFactories(t *testing.T, lf ledgerFactory) {
	for _, loseResponse := range []bool{false, true} {
		t.Run(lf.name+"/"+fmt.Sprintf("lost response=%v", loseResponse), func(t *testing.T) {
			testPostReplyFailure(t, lf, http.StatusInternalServerError, loseResponse, true)
		})
	}
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity} {
		t.Run(lf.name+"/"+http.StatusText(status), func(t *testing.T) {
			testPostReplyFailure(t, lf, status, false, false)
		})
	}
}

func testPostReplyFailure(t *testing.T, lf ledgerFactory, status int, loseResponse, retry bool) {
	t.Helper()
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	if !loseResponse {
		ts.replyErrorStatus = status
	}
	ts.loseReplyResponse = loseResponse
	db := lf.open(t)
	note := "fixed"
	if loseResponse {
		note = "fixed\r\nregression covered"
	}
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, Title: "title", HTMLURL: "https://example.test/o/r/pull/7", HeadSHA: head, BaseSHA: strings.Repeat("c", 40), Model: "model", Language: "en", CreatedAt: time.Now(), Findings: []finding.Finding{}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old", Path: "x.go", Note: note}}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	old := postTestFinding()
	old.ID = "old"
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if (retry && !errors.Is(err, store.ErrPublishPending)) || (!retry && err != nil) || result.ReviewID != 123 {
		t.Fatalf("reply failure retry=%v: %#v, %v", retry, result, err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, " "), "could not reply") {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	loaded, err := db.LoadDraft(d.ID)
	if !retry {
		if err != nil || loaded.Posted == nil || loaded.PublishIntent != nil {
			t.Fatalf("permanently rejected reply left a pending receipt: %#v, %v", loaded, err)
		}
		if _, posts := ts.counts(); posts != 1 {
			t.Fatalf("review POSTs: %d", posts)
		}
		return
	}
	if err != nil || loaded.PublishIntent == nil || loaded.PublishIntent.ResolutionCommentIDs[old.ID] != 42 {
		t.Fatalf("pending reply not saved: %#v, %v", loaded.PublishIntent, err)
	}
	ts.mu.Lock()
	ts.replyErrorStatus, ts.loseReplyResponse = 0, false
	ts.replyListStatus = http.StatusForbidden
	if loseResponse {
		ts.replyBody = strings.ReplaceAll(strings.ReplaceAll(ts.replyBody, "\r\n", "\n"), "\n", "\r\n") + "\r\n"
	}
	ts.mu.Unlock()
	if result, err := Reconcile(context.Background(), postDeps(db, ts), d.ID, loaded.PublishIntent.ID); !errors.Is(err, store.ErrPublishPending) || len(result.Warnings) != 1 {
		t.Fatalf("reply list denial did not preserve pending: %#v, %v", result, err)
	}
	ts.mu.Lock()
	ts.replyListStatus = 0
	ts.mu.Unlock()
	if result, err := Reconcile(context.Background(), postDeps(db, ts), d.ID, loaded.PublishIntent.ID); err != nil || !result.Reconciled {
		t.Fatalf("reply recovery: %#v, %v", result, err)
	}
	loaded, err = db.LoadDraft(d.ID)
	if err != nil || loaded.PublishIntent != nil || loaded.Posted == nil || loaded.Posted.ReplyIDs[88] != 42 {
		t.Fatalf("missing recovered reply: %#v, %v", loaded.Posted, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.replyPosts != 1 || ts.posts != 1 {
		t.Fatalf("got %d review posts and %d submitted replies", ts.posts, ts.replyPosts)
	}
}

func TestPostRepliesWhenThreadStatusIsInaccessible(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostRepliesWhenThreadStatusIsInaccessibleBody(t, lf)
		})
	}
}

func testPostRepliesWhenThreadStatusIsInaccessibleBody(t *testing.T, lf ledgerFactory) {
	for _, tc := range []struct {
		name          string
		graphQLErrors string
	}{
		{"integration", `{"errors":[{"message":"Resource not accessible by integration"}]}`},
		{"personal access token", `{"errors":[{"message":"Resource not accessible by personal access token"}]}`},
		{"extensions type", `{"errors":[{"message":"other error"},{"message":"denied","extensions":{"type":"FORBIDDEN"}}]}`},
		{"extensions code", `{"errors":[{"message":"denied","extensions":{"code":"FORBIDDEN"}}]}`},
		{"HTTP denial", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			if tc.graphQLErrors == "" {
				ts.threadStatus = http.StatusForbidden
			} else {
				ts.threadError = tc.graphQLErrors
			}
			db := lf.open(t)
			d := savePostTestDraft(t, db, nil)
			old := postTestFinding()
			d.Rechecks = []finding.Recheck{{ID: old.ID, Status: finding.RecheckResolved}}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
				t.Fatal(err)
			}
			result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
			if err != nil || result.ReviewID != 123 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "thread resolution state") {
				t.Fatalf("inaccessible thread status blocked reply: %#v, %v", result, err)
			}
			ts.mu.Lock()
			defer ts.mu.Unlock()
			if ts.replyPosts != 1 || ts.replyPath != "/repos/o/r/pulls/7/comments/42/replies" {
				t.Fatalf("replies: %d to %q", ts.replyPosts, ts.replyPath)
			}
		})
	}
}

func TestPostCommentReadTimeoutStillRepliesToKnownThread(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostCommentReadTimeoutStillRepliesToKnownThreadBody(t, lf)
		})
	}
}

func testPostCommentReadTimeoutStillRepliesToKnownThreadBody(t *testing.T, lf ledgerFactory) {
	ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	old := postTestFinding()
	old.ID = "old"
	d.Rechecks = []finding.Recheck{{ID: old.ID, Status: finding.RecheckResolved}}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
		t.Fatal(err)
	}
	parent, expire := context.WithCancelCause(context.Background())
	defer expire(nil)
	ctx := readbackDeadlineContext{Context: parent}
	deps := postDeps(db, ts)
	transport := deps.GitHub.HTTP.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	deps.GitHub.HTTP.Transport = postTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/reviews/123/comments") && ctx.Err() == nil {
			expire(context.DeadlineExceeded)
			return nil, context.DeadlineExceeded
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return transport.RoundTrip(r)
	})
	if result, err := Post(ctx, deps, d.ID, nil, confirmYes); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, store.ErrPublishPending) || result.ReviewID != 123 {
		t.Fatalf("comment read deadline did not leave the saved receipt pending: %#v, %v", result, err)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil || loaded.PublishIntent == nil {
		t.Fatalf("pending intent: %#v, %v", loaded.PublishIntent, err)
	}
	if result, err := Reconcile(context.Background(), deps, d.ID, loaded.PublishIntent.ID); err != nil || !result.Reconciled {
		t.Fatalf("repair: %#v, %v", result, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.replyPosts != 1 || ts.replyPath != "/repos/o/r/pulls/7/comments/42/replies" || ts.posts != 1 {
		t.Fatalf("got %d review posts and %d replies, last to %s", ts.posts, ts.replyPosts, ts.replyPath)
	}
}

type readbackDeadlineContext struct {
	context.Context
}

func (ctx readbackDeadlineContext) Err() error { return context.Cause(ctx.Context) }

func TestPostOnlyShortensPublicModelAttribution(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			d := store.Draft{
				Owner: "o", Repo: "r", Number: 7, Language: "en",
				HeadSHA: "6fc2327" + strings.Repeat("a", 33), BaseSHA: strings.Repeat("c", 40),
				Model: "gateway/group/deepseek-v4.1-flash", Effort: "medium",
			}
			db := lf.open(t)
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			ts := newPostTestServer(t, d.HeadSHA, "open")
			if _, err := Post(t.Context(), postDeps(db, ts), d.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			var payload struct{ Body string }
			if err := json.Unmarshal(ts.requestPayload(), &payload); err != nil {
				t.Fatal(err)
			}
			want := "Reviewer: [Margo](https://github.com/klarkxy/margo) (deepseek-v4.1-flash medium) @ `6fc2327`"
			if !strings.Contains(payload.Body, want) || strings.Contains(payload.Body, "gateway") {
				t.Fatalf("unexpected public review:\n%s", payload.Body)
			}
			saved, err := db.LoadDraft(d.ID)
			if err != nil || saved.Model != d.Model || saved.Effort != d.Effort {
				t.Fatalf("stored model = %q, effort = %q, error = %v", saved.Model, saved.Effort, err)
			}
		})
	}
}

func TestPostZeroFindingsPostsBodyOnlyApprovedReview(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostZeroFindingsPostsBodyOnlyApprovedReviewBody(t, lf)
		})
	}
}

func testPostZeroFindingsPostsBodyOnlyApprovedReviewBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, part := range []string{"Review: approved", "Reviewer: [Margo](https://github.com/klarkxy/margo) (model) @ `aaaaaaa`", "> [!NOTE]"} {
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostDropOnlyFindingStillPostsBodyOnlyReviewBody(t, lf)
		})
	}
}

func testPostDropOnlyFindingStillPostsBodyOnlyReviewBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostSameHeadReviewUsesUnresolvedFindingsForVerdictBody(t, lf)
		})
	}
}

func testPostSameHeadReviewUsesUnresolvedFindingsForVerdictBody(t *testing.T, lf ledgerFactory) {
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
			rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Severity: finding.SeverityError}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := lf.open(t)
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
			wantLine := "Review: " + tc.verdict + "\nReviewer: "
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
			if !strings.HasPrefix(payload.Body, wantLine) || len(payload.Comments) != 0 {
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostedReviewKeepsVerdictAfterPriorFindingIsResolvedBody(t, lf)
		})
	}
}

func testPostedReviewKeepsVerdictAfterPriorFindingIsResolvedBody(t *testing.T, lf ledgerFactory) {
	ctx := context.Background()
	db := lf.open(t)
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
	want := "Review: changes-requested\nReviewer: "
	if !strings.HasPrefix(payload.Body, want) {
		t.Fatalf("published body missing %q:\n%s", want, payload.Body)
	}
	wantBlocker := "- 🟠 **Open:** bug title (`x.go:10`) · [Original comment](https://example.test/o/r/pull/7#discussion_r501)"
	if !strings.Contains(payload.Body, wantBlocker) {
		t.Fatalf("published body missing %q:\n%s", wantBlocker, payload.Body)
	}
	resolution := store.Draft{
		Owner: first.Owner, Repo: first.Repo, Number: first.Number, HeadSHA: first.HeadSHA,
		Rechecks: []finding.Recheck{{ID: "f1", Status: finding.RecheckResolved, Severity: finding.SeverityError}},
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
	body, marked := strings.CutSuffix(payload.Body, "\n\n"+publishMarker(historical.Posted.PublishID))
	if !marked || !strings.Contains(preview, body) {
		t.Fatalf("posted preview missing original body:\n%s\npreview:\n%s", payload.Body, preview)
	}
}

func TestPostLabelsUnconfiguredMakesNoLabelRequests(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostLabelsUnconfiguredMakesNoLabelRequestsBody(t, lf)
		})
	}
}

func testPostLabelsUnconfiguredMakesNoLabelRequestsBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostConfiguredLabelsRemovesStaleAndAddsTargetAndReviewerBody(t, lf)
		})
	}
}

func testPostConfiguredLabelsRemovesStaleAndAddsTargetAndReviewerBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.repoLabels = allTestRepoLabels()
	ts.issueLabels = []string{"review/re-review", "review/approved", "unrelated"}
	db := lf.open(t)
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
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostSkipsConfiguredLabelMissingFromRepoWithWarningBody(t, lf)
		})
	}
}

func testPostSkipsConfiguredLabelMissingFromRepoWithWarningBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.repoLabels = []string{"review/approved", "review/needs-decision", "review/re-review", "reviewed-by/other"}
	db := lf.open(t)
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

func TestPostLabelDenialOnlyRetriesIfRateLimited(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostLabelDenialOnlyRetriesIfRateLimitedBody(t, lf)
		})
	}
}

func testPostLabelDenialOnlyRetriesIfRateLimitedBody(t *testing.T, lf ledgerFactory) {
	for _, rateLimited := range []bool{false, true} {
		t.Run(fmt.Sprintf("rate limited=%v", rateLimited), func(t *testing.T) {
			ctx := context.Background()
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			ts.repoLabels = allTestRepoLabels()
			ts.labelAddErrorStatus = http.StatusForbidden
			ts.rateLimitLabelAdd = rateLimited
			db := lf.open(t)
			d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			deps.Config.Labels = testLabelsConfig()
			result, err := Post(ctx, deps, d.ID, nil, confirmYes)
			if (rateLimited && !errors.Is(err, store.ErrPublishPending)) || (!rateLimited && err != nil) || result.ReviewID != 123 {
				t.Fatalf("label denial: %#v, %v", result, err)
			}
			if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "could not add labels") {
				t.Fatalf("label denial warnings: %v", result.Warnings)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil || loaded.Posted == nil || (loaded.PublishIntent != nil) != rateLimited {
				t.Fatalf("label denial receipt: %#v, %v", loaded, err)
			}
			if rateLimited {
				ts.mu.Lock()
				ts.labelAddErrorStatus = 0
				ts.mu.Unlock()
				if result, err := Reconcile(ctx, deps, d.ID, loaded.PublishIntent.ID); err != nil || !result.Reconciled {
					t.Fatalf("label denial recovery: %#v, %v", result, err)
				}
				if _, _, _, added := ts.labelCounts(); len(added) == 0 {
					t.Fatal("label retry did not apply any labels")
				}
			}
			if _, posts := ts.counts(); posts != 1 {
				t.Fatalf("review POSTs: %d", posts)
			}
		})
	}
}

func TestPostLabelAPIErrorIsWarningAndDraftStillPosted(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			testPostLabelAPIErrorIsWarningAndDraftStillPostedBody(t, lf)
		})
	}
}

func testPostLabelAPIErrorIsWarningAndDraftStillPostedBody(t *testing.T, lf ledgerFactory) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	ts.repoLabelsStatus = http.StatusForbidden
	db := lf.open(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	deps := postDeps(db, ts)
	deps.Config.Labels = testLabelsConfig()
	result, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
	if !errors.Is(err, store.ErrPublishPending) || result.ReviewID != 123 {
		t.Fatalf("label failure did not keep the receipt pending: %#v, %v", result, err)
	}
	if len(result.Warnings) == 0 || !strings.Contains(strings.Join(result.Warnings, "\n"), "could not list repository labels") {
		t.Fatalf("warnings %#v", result.Warnings)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted || loaded.PublishIntent == nil || loaded.PublishIntent.LabelsSynced {
		t.Fatalf("draft status %q, intent %#v", loaded.Status, loaded.PublishIntent)
	}
	ts.mu.Lock()
	ts.repoLabelsStatus = 0
	ts.repoLabels = allTestRepoLabels()
	ts.mu.Unlock()
	if result, err := Reconcile(context.Background(), deps, d.ID, loaded.PublishIntent.ID); err != nil || !result.Reconciled {
		t.Fatalf("label recovery: %#v, %v", result, err)
	}
	if repoGets, _, _, added := ts.labelCounts(); repoGets != 2 || len(added) == 0 {
		t.Fatalf("labels were not repaired: %d listing attempts, added %v", repoGets, added)
	}
	if _, posts := ts.counts(); posts != 1 {
		t.Fatalf("review POSTs: %d", posts)
	}
}

func TestPostAndReconcileNilLedgerReturnErrorWithoutPanic(t *testing.T) {
	if _, err := Post(context.Background(), Deps{}, "draft-1", nil, confirmYes); err == nil {
		t.Fatal("Post with nil Ledger succeeded, want error")
	}
	if _, err := Reconcile(context.Background(), Deps{}, "draft-1", "intent-1"); err == nil {
		t.Fatal("Reconcile with nil Ledger succeeded, want error")
	}
}

func TestPostMarksDraftStaleWhenRepositoryMoved301(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			db := lf.open(t)
			d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/repos/o/renamed/pulls/7", http.StatusMovedPermanently)
			}))
			defer srv.Close()
			httpClient := srv.Client()
			httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			deps := Deps{
				Ledger: db,
				GitHub: &gh.Client{BaseURL: srv.URL, Token: "tok", HTTP: httpClient},
			}
			_, err := Post(context.Background(), deps, d.ID, nil, confirmYes)
			if !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "moved or renamed") {
				t.Fatalf("Post 301 err = %v, want ErrRefused with moved or renamed", err)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Status != store.DraftStale {
				t.Fatalf("draft status after 301 = %q, want %q", loaded.Status, store.DraftStale)
			}
		})
	}
}
