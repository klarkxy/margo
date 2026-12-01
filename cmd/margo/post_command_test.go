package main

import (
	"bytes"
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

type postTestServer struct {
	server  *httptest.Server
	mu      sync.Mutex
	gets    int
	posts   int
	payload []byte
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

func savePostTestDraft(t *testing.T, findings []finding.Finding) store.Draft {
	t.Helper()
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	d := store.Draft{
		Owner:     "o",
		Repo:      "r",
		Number:    7,
		Title:     "title",
		HTMLURL:   "https://example.test/o/r/pull/7",
		HeadSHA:   strings.Repeat("a", 40),
		BaseSHA:   strings.Repeat("c", 40),
		Model:     "model",
		Verify:    "independent",
		Language:  "en",
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Findings:  findings,
	}
	if err := store.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func postTestFinding() finding.Finding {
	return finding.Finding{
		ID:        "f1",
		Kind:      finding.KindBug,
		Severity:  finding.SeverityHigh,
		Path:      "x.go",
		StartLine: 10,
		EndLine:   12,
		Title:     "bug title",
		Scenario:  "bug scenario",
		Evidence:  []finding.Ref{{Path: "x.go", StartLine: 10, EndLine: 12, Note: "note"}},
		Inline:    true,
	}
}

func postTestClient(ts *postTestServer) *gh.Client {
	return &gh.Client{BaseURL: ts.server.URL, HTTP: ts.server.Client()}
}

func TestPostDraftHappyPathPostsExpectedReview(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, nil, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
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
	if !strings.Contains(stdout.String(), "Posted review: https://example.test/review/123") {
		t.Fatalf("missing posted URL in output:\n%s", stdout.String())
	}
	reloaded, err := store.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Posted == nil || reloaded.Posted.ReviewID != 123 || reloaded.Posted.HTMLURL != "https://example.test/review/123" {
		t.Fatalf("posted record not saved: %#v", reloaded.Posted)
	}
}

func TestPostDraftRefusesStaleHeadWithoutPosting(t *testing.T) {
	ts := newPostTestServer(t, strings.Repeat("b", 40), "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, nil, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "draft is stale; run margo pr again") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	_, posts := ts.counts()
	if posts != 0 {
		t.Fatalf("stale draft made %d posts", posts)
	}
}

func TestPostDraftRefusesAlreadyPosted(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	d.Posted = &store.PostRecord{ReviewID: 1, HTMLURL: "https://example.test/review/1", PostedAt: time.Now()}
	if err := store.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, nil, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "already been posted") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	gets, posts := ts.counts()
	if gets != 0 || posts != 0 {
		t.Fatalf("already-posted draft made network requests: gets=%d posts=%d", gets, posts)
	}
}

func TestPostDraftRefusesNothingToPost(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, []string{"f1"}, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "nothing to post") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	gets, posts := ts.counts()
	if gets != 0 || posts != 0 {
		t.Fatalf("empty review made network requests: gets=%d posts=%d", gets, posts)
	}
}

func TestPostDraftRejectsUnknownDropID(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, []string{"missing"}, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "unknown drop ids: missing") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	gets, posts := ts.counts()
	if gets != 0 || posts != 0 {
		t.Fatalf("unknown drop made network requests: gets=%d posts=%d", gets, posts)
	}
}

func TestPostDraftNonTerminalRequiresYes(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, nil, false, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "pass --yes to post") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Target: o/r#7") || !strings.Contains(stdout.String(), "Review body:") {
		t.Fatalf("preview missing before confirmation error:\n%s", stdout.String())
	}
	gets, posts := ts.counts()
	if gets != 1 || posts != 0 {
		t.Fatalf("gets=%d posts=%d", gets, posts)
	}
}

func ExampleparseDropIDs() {
	fmt.Println(parseDropIDs("f1, f2,,f1"))
	// Output: [f1 f2]
}

func TestPostDraftRefusesClosedPR(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "closed")
	d := savePostTestDraft(t, []finding.Finding{postTestFinding()})
	var stdout, stderr bytes.Buffer
	code := postDraft(context.Background(), postTestClient(ts), d.ID, nil, true, bytes.NewBuffer(nil), &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "only open PRs") {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	_, posts := ts.counts()
	if posts != 0 {
		t.Fatalf("closed PR made %d posts", posts)
	}
}
