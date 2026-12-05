package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

func saveCLIClaimableDraft(t *testing.T) (*store.DB, store.Draft) {
	t.Helper()
	restore := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restore)
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("c", 40),
		CreatedAt: time.Now(), Findings: []finding.Finding{{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug"}},
	}
	if err := db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	return db, d
}

func TestPostNonTerminalWithoutYesDoesNotClaimDraft(t *testing.T) {
	db, d := saveCLIClaimableDraft(t)
	var stdout, stderr bytes.Buffer
	code := runPostIO([]string{d.ID}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "stdin is not a terminal; pass --yes to post") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("draft was claimed: %v", err)
	}
}

func TestPostJSONWithoutYesIsUsageErrorAndDoesNotClaimDraft(t *testing.T) {
	db, d := saveCLIClaimableDraft(t)
	var stdout, stderr bytes.Buffer
	code := runPostIO([]string{d.ID, "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--json requires --yes") {
		t.Fatalf("stderr=%q", stderr.String())
	}
	if _, _, err := db.ClaimDraft(d.ID); err != nil {
		t.Fatalf("draft was claimed: %v", err)
	}
}

func TestExitCodeMapping(t *testing.T) {
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("x: %w", runner.ErrUsage), 2},
		{fmt.Errorf("x: %w", runner.ErrRefused), 3},
		{store.ErrDraftPosted, 3},
		{store.ErrDraftBusy, 3},
		{store.ErrDraftNotOpen, 3},
		{context.Canceled, 3},
		{store.ErrSchemaTooNew, 1},
		{io.EOF, 1},
	}
	for _, tc := range tests {
		if got := exitCode(tc.err); got != tc.want {
			t.Fatalf("exitCode(%v)=%d want %d", tc.err, got, tc.want)
		}
	}
	if !errors.Is(fmt.Errorf("x: %w", runner.ErrUsage), runner.ErrUsage) {
		t.Fatal("test error wrapping broken")
	}
}

func TestPRInvalidRunOptionsDoNotStartDirectJob(t *testing.T) {
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(restoreCache)
	if err := store.SaveConfig(store.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"owner/repo#1", "--timeout", "not-a-duration"},
		{"owner/repo#1", "--plan", "missing"},
	} {
		if code := runPR(args); code != 2 {
			t.Fatalf("runPR(%q) exit %d", args, code)
		}
	}
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	jobs, err := db.ListJobs(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 0 {
		t.Fatalf("validation failure started jobs: %#v", jobs)
	}
}

func ExampleparseDropIDs() {
	fmt.Println(parseDropIDs("f1, f2,,f1"))
	// Output: [f1 f2]
}

func TestPostCommandPrintsAndReturnsWarnings(t *testing.T) {
	head := strings.Repeat("a", 40)
	labelAdds := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"title":"title","body":"body","state":"open","html_url":"https://example.test/o/r/pull/7","user":{"login":"alice"},"head":{"sha":%q},"base":{"sha":"cccc"}}`, head)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			_, _ = w.Write([]byte(`{"id":123,"html_url":"https://example.test/review/123","submitted_at":"2026-01-03T03:04:05Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/123/comments":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels":
			_, _ = w.Write([]byte(`[{"name":"reviewed-by/other"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
			var payload struct {
				Labels []string `json:"labels"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			for _, name := range payload.Labels {
				labelAdds <- name
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[]}}}}}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/comments/"):
			http.Error(w, "reply failed", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldNewClient := newGitHubClient
	var clientUsers []string
	newGitHubClient = func(_ context.Context, user string) (*gh.Client, error) {
		clientUsers = append(clientUsers, user)
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
	}
	defer func() { newGitHubClient = oldNewClient }()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	defer restoreConfig()
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "margorita114514"
	cfg.Labels.Reviewer = "reviewed-by/other"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for _, jsonMode := range []bool{false, true} {
		func() {
			restore := store.SetCacheDirForTest(t.TempDir())
			defer restore()
			db, err := store.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: head, BaseSHA: "cccc", CreatedAt: time.Now(), Findings: []finding.Finding{}, Rechecks: []finding.Recheck{{ID: "old", Status: finding.RecheckResolved, Title: "old", Path: "x.go"}}}
			if err := db.SaveDraft(&d); err != nil {
				t.Fatal(err)
			}
			old := finding.Finding{ID: "old", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "old"}
			if err := db.UpsertPRFindings([]store.PRFinding{{Repo: "o/r", Number: 7, Finding: old, Status: store.PRFindingOpen, CommentID: 42}}); err != nil {
				t.Fatal(err)
			}
			args := []string{d.ID, "--yes"}
			if jsonMode {
				args = append(args, "--json")
			}
			var stdout, stderr bytes.Buffer
			code := runPostIO(args, strings.NewReader(""), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("json=%v exit %d stderr %q", jsonMode, code, stderr.String())
			}
			select {
			case name := <-labelAdds:
				if name != "reviewed-by/other" {
					t.Fatalf("added label %q", name)
				}
			default:
				t.Fatal("reviewer label was not added")
			}
			if !strings.Contains(stderr.String(), "warning: could not reply") {
				t.Fatalf("json=%v stderr %q", jsonMode, stderr.String())
			}
			if jsonMode && !strings.Contains(stdout.String(), `"warnings":["could not reply`) {
				t.Fatalf("json stdout %q", stdout.String())
			}
		}()
	}
	if len(clientUsers) != 2 || clientUsers[0] != "margorita114514" || clientUsers[1] != "margorita114514" {
		t.Fatalf("client users %v", clientUsers)
	}
}
