package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/store"
)

type capturedReviewRequest struct {
	CommitID string             `json:"commit_id"`
	Body     string             `json:"body"`
	Event    string             `json:"event"`
	Comments []gh.ReviewComment `json:"comments"`
}

type cliGitHubStub struct {
	posts       atomic.Int32
	listReviews atomic.Int32
	review      capturedReviewRequest
	comments500 bool
	reviews     []gh.PullReview
}

func (s *cliGitHubStub) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"bot"}`)
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","user":{"login":"alice"},"head":{"sha":"head"},"base":{"repo":{"full_name":"o/r"},"sha":"base","ref":"main"}}`)
		case r.Method == "POST" && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			s.posts.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&s.review); err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			fmt.Fprintf(w, `{"id":42,"html_url":"https://github.test/review/42","submitted_at":%q}`, time.Now().UTC().Format(time.RFC3339))
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/7/reviews/42/comments":
			if s.comments500 {
				http.Error(w, `{"message":"readback failed"}`, 500)
				return
			}
			comments := make([]map[string]any, 0, len(s.review.Comments))
			for i, comment := range s.review.Comments {
				comments = append(comments, map[string]any{"id": i + 1, "body": comment.Body, "path": comment.Path, "line": comment.Line, "created_at": time.Now().UTC().Format(time.RFC3339), "user": map[string]string{"login": "bot"}})
			}
			_ = json.NewEncoder(w).Encode(comments)
		case r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			s.listReviews.Add(1)
			_ = json.NewEncoder(w).Encode(s.reviews)
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/repos/o/r/pulls/7/reviews/"):
			w.WriteHeader(204)
		default:
			http.NotFound(w, r)
		}
	}
}

func seedPostDraft(t *testing.T, fixture *cliServiceFixture, mutate func(*store.Draft)) store.Draft {
	t.Helper()
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: "head", Title: "title", Status: store.DraftOpen,
		Findings: []finding.Finding{
			{ID: "high", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "high", Inline: true},
			{ID: "low", Kind: finding.KindBug, Path: "x.go", StartLine: 2, EndLine: 2, Title: "low", Inline: true},
		},
	}
	if mutate != nil {
		mutate(&d)
	}
	if err := fixture.harness.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	return d
}

func runPostCapture(args []string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := runPostIO(args, bytes.NewReader(nil), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPostNonTerminalWithoutYesDoesNotPublish(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, nil)
	code, _, stderr := runPostCapture([]string{d.ID})
	if code != 2 || ghStub.posts.Load() != 0 || !strings.Contains(stderr, "stdin is not a terminal") {
		t.Fatalf("exit=%d posts=%d stderr=%q", code, ghStub.posts.Load(), stderr)
	}
	loaded, err := fixture.harness.Book.LoadDraft(d.ID)
	if err != nil || loaded.PublishIntent != nil {
		t.Fatalf("non-terminal publish claimed draft: %+v err=%v", loaded.PublishIntent, err)
	}
}

func TestPostJSONWithoutYesIsUsageErrorAndDoesNotPublish(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, nil)
	code, _, stderr := runPostCapture([]string{d.ID, "--json"})
	if code != 2 || ghStub.posts.Load() != 0 || !strings.Contains(stderr, "--json requires --yes or --reconcile") {
		t.Fatalf("exit=%d posts=%d stderr=%q", code, ghStub.posts.Load(), stderr)
	}
}

func TestPostPrintsPreviewWarningsAndKnownReceiptOnReadbackError(t *testing.T) {
	ghStub := &cliGitHubStub{comments500: true}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, nil)
	code, out, stderr := runPostCapture([]string{d.ID, "--yes"})
	if code != 3 || ghStub.posts.Load() != 1 {
		t.Fatalf("exit=%d posts=%d out=%q stderr=%q", code, ghStub.posts.Load(), out, stderr)
	}
	if !strings.Contains(out, "Not posted:") && !strings.Contains(out, "Review") {
		t.Fatalf("preview was not printed with --yes: %q", out)
	}
	if !strings.Contains(out, "GitHub review 42") || !strings.Contains(stderr, "could not read posted review comments") {
		t.Fatalf("known receipt/warning missing: out=%q stderr=%q", out, stderr)
	}
}

func TestPostRefusesBlockedRepoWithoutWriting(t *testing.T) {
	ghStub := &cliGitHubStub{}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	fixture.repoInfo.err = errors.New("review account is not a collaborator")
	d := seedPostDraft(t, fixture, nil)
	code, _, stderr := runPostCapture([]string{d.ID, "--yes"})
	if code != 1 || ghStub.posts.Load() != 0 || !strings.Contains(stderr, "not a collaborator") {
		t.Fatalf("exit=%d posts=%d stderr=%q", code, ghStub.posts.Load(), stderr)
	}
	loaded, err := fixture.harness.Book.LoadDraft(d.ID)
	if err != nil || loaded.PublishIntent != nil {
		t.Fatalf("blocked repo claimed draft: %+v err=%v", loaded.PublishIntent, err)
	}
}

func TestPostReconcileUsesServiceAndDoesNotRepublish(t *testing.T) {
	intentID := "intent-1"
	ghStub := &cliGitHubStub{reviews: []gh.PullReview{{
		ID: 42, HTMLURL: "https://github.test/review/42", Body: "review\n\n<!-- margo-publish:" + intentID + " -->",
		CommitID: "head", State: "COMMENTED", SubmittedAt: time.Now(),
	}}}
	ghStub.reviews[0].User.Login = "bot"
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, func(d *store.Draft) {
		d.Findings = nil
		d.PublishIntent = &store.PublishIntent{ID: intentID}
	})
	code, out, stderr := runPostCapture([]string{d.ID, "--reconcile"})
	if code != 0 || ghStub.posts.Load() != 0 || ghStub.listReviews.Load() == 0 || !strings.Contains(out, "Reconciled review") {
		t.Fatalf("exit=%d posts=%d lists=%d out=%q stderr=%q", code, ghStub.posts.Load(), ghStub.listReviews.Load(), out, stderr)
	}
}

func TestPostRejectedIntentCleanupDoesNotAuthorizeFreshPublish(t *testing.T) {
	intentID := "intent-1"
	ghStub := &cliGitHubStub{reviews: []gh.PullReview{}}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, func(d *store.Draft) {
		d.PublishIntent = &store.PublishIntent{ID: intentID, RejectedWithoutReview: true}
	})
	code, out, stderr := runPostCapture([]string{d.ID, "--yes"})
	if code != 3 || ghStub.posts.Load() != 0 || !strings.Contains(stderr+out, "rejected publish intent cleared") {
		t.Fatalf("exit=%d posts=%d out=%q stderr=%q", code, ghStub.posts.Load(), out, stderr)
	}
	loaded, err := fixture.harness.Book.LoadDraft(d.ID)
	if err != nil || loaded.PublishIntent != nil || loaded.Posted != nil {
		t.Fatalf("cleanup did not clear/refrain from posting: %+v err=%v", loaded, err)
	}
}

func TestPostJSONOutputIncludesWarnings(t *testing.T) {
	ghStub := &cliGitHubStub{comments500: true}
	fixture := newCLIServiceFixture(t, ghStub.handler(), nil)
	d := seedPostDraft(t, fixture, nil)
	code, out, _ := runPostCapture([]string{d.ID, "--yes", "--json"})
	var result struct {
		ReviewID int64    `json:"review_id"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || code != 3 || result.ReviewID != 42 || len(result.Warnings) == 0 {
		t.Fatalf("exit=%d json=%q parsed=%+v err=%v", code, out, result, err)
	}
}

func TestExitCodeMapping(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{&api.Error{Status: 400}, 2},
		{&api.Error{Status: 409}, 3},
		{&api.Error{Status: 422}, 3},
		{runner.ErrUsage, 2},
		{runner.ErrRefused, 3},
		{errors.New("other"), 1},
	} {
		if got := exitCode(tc.err); got != tc.want {
			t.Errorf("exitCode(%v)=%d want %d", tc.err, got, tc.want)
		}
	}
}
