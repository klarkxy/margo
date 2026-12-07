package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestDraftPreviewMatchesPost(t *testing.T) {
	db, draft := saveCLIClaimableDraft(t)
	draft.HTMLURL = "https://github.com/o/r/pull/7"
	draft.Findings[0].Inline = true
	draft.Findings = append(draft.Findings,
		finding.Finding{ID: "keep", Kind: finding.KindBug, Path: "y.go", StartLine: 2, EndLine: 4, Inline: true, Title: "kept finding"},
		finding.Finding{ID: "investigate", Kind: finding.KindInvestigate, Path: "z.go", StartLine: 1, EndLine: 1, Inline: true, Title: "unverified finding"},
	)
	draft.Rechecks = []finding.Recheck{{
		ID: "unclear", Status: finding.RecheckUnclear, Severity: finding.SeverityCritical,
		Title: "Unverified fallback", Path: "fallback.go", StartLine: 3, Note: "The fallback still needs verification.",
	}}
	if err := db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertPRFindings([]store.PRFinding{{
		Repo: "o/r", Number: 7, Status: store.PRFindingOpen, CommentID: 42,
		Finding: finding.Finding{ID: "prior", Kind: finding.KindBug, Severity: finding.SeverityHigh, Title: "prior finding", Path: "prior.go", StartLine: 8},
	}}); err != nil {
		t.Fatal(err)
	}
	oldNewClient := newGitHubClient
	t.Cleanup(func() { newGitHubClient = oldNewClient })
	newGitHubClient = func(context.Context, string) (*gh.Client, error) {
		t.Fatal("preview must not create a GitHub client")
		return nil, nil
	}
	before, err := db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	args := []string{draft.ID, "--drop", " f1,,f1 "}
	if code := runDraftsPreview(append(args, "--json"), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("preview exit=%d stderr=%q", code, stderr.String())
	}
	var preview struct {
		Owner    string
		Repo     string
		Number   int
		HeadSHA  string `json:"head_sha"`
		Body     string
		Comments []gh.ReviewComment
	}
	if err := json.Unmarshal(stdout.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Owner != draft.Owner || preview.Repo != draft.Repo || preview.Number != draft.Number || preview.HeadSHA != draft.HeadSHA {
		t.Fatalf("unexpected preview target: %#v", preview)
	}
	if !strings.Contains(preview.Body, "Review: changes-requested") {
		t.Fatalf("preview did not account for the prior finding: %q", preview.Body)
	}
	for _, want := range []string{
		"## Open / unclear rechecks",
		"🟠 **Open:** prior finding (`prior.go:8`) · [Original comment](https://github.com/o/r/pull/7#discussion_r42)",
		"🔴 **Unclear:** Unverified fallback (`fallback.go:3`) — The fallback still needs verification.",
	} {
		if !strings.Contains(preview.Body, want) {
			t.Errorf("preview body missing %q: %q", want, preview.Body)
		}
	}
	if len(preview.Comments) != 1 || preview.Comments[0].Path != "y.go" || preview.Comments[0].StartLine != 2 || preview.Comments[0].Line != 4 {
		t.Fatalf("unexpected preview comments: %#v", preview.Comments)
	}

	stdout.Reset()
	if code := runDraftsPreview(args, &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("text preview exit=%d stderr=%q", code, stderr.String())
	}
	text := stdout.String()
	for _, want := range []string{
		fmt.Sprintf("Target: o/r#7 (head %s)", draft.HeadSHA),
		preview.Body,
		"y.go:2-4\n" + preview.Comments[0].Body,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text preview missing %q: %q", want, text)
		}
	}
	if strings.Contains(text, "x.go") || strings.Contains(text, "z.go") {
		t.Fatalf("text preview contains a dropped or non-postable comment: %q", text)
	}
	after, err := db.LoadDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("preview changed the draft: before=%#v after=%#v", before, after)
	}

	type reviewPayload struct {
		CommitID string `json:"commit_id"`
		Body     string
		Comments []gh.ReviewComment
	}
	published := make(chan reviewPayload, 1)
	var probes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			fmt.Fprintln(w, `{"login":"reviewer"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			probes.Add(1)
			fmt.Fprintln(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"READ"}}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"state":"open","head":{"sha":%q}}`, draft.HeadSHA)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			var payload reviewPayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode published review: %v", err)
				http.Error(w, "invalid review", http.StatusBadRequest)
				return
			}
			select {
			case published <- payload:
			default:
				t.Error("review posted more than once")
			}
			fmt.Fprintln(w, `{"id":123,"html_url":"https://example.test/review/123","submitted_at":"2026-01-03T03:04:05Z"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7/reviews/123/comments":
			_ = json.NewEncoder(w).Encode([]gh.PullComment{{ID: 501, Body: preview.Comments[0].Body}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	newGitHubClient = func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client()}, nil
	}
	stdout.Reset()
	if code := runPostIO(append(args, "--yes", "--json"), strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("post exit=%d stderr=%q", code, stderr.String())
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("standalone post sent %d access probes, want 1", got)
	}
	posted, err := db.LoadDraft(draft.ID)
	if err != nil || posted.Posted == nil || posted.Posted.PublishID == "" {
		t.Fatalf("missing saved publication receipt: %#v, %v", posted.Posted, err)
	}
	want := reviewPayload{CommitID: preview.HeadSHA, Body: strings.TrimSpace(preview.Body), Comments: preview.Comments}
	select {
	case got := <-published:
		body, ok := strings.CutSuffix(got.Body, "\n\n<!-- margo-publish:"+posted.Posted.PublishID+" -->")
		if !ok {
			t.Fatalf("publication missing saved marker: %q", got.Body)
		}
		got.Body = body
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("publication differs from preview: got=%#v want=%#v", got, want)
		}
	default:
		t.Fatal("no published review request")
	}
}

func TestDraftPreviewRejectsUnknownDropIDs(t *testing.T) {
	_, draft := saveCLIClaimableDraft(t)
	var stdout, stderr bytes.Buffer
	code := runDraftsPreview([]string{draft.ID, "--json", "--drop=unknown,f1,other"}, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || stderr.String() != "unknown drop ids: unknown, other\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDraftPreviewUsesSavedPublicationInputs(t *testing.T) {
	db, draft := saveCLIClaimableDraft(t)
	draft.Findings[0].Inline = true
	if err := db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	_, token, err := db.ClaimDraft(draft.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := db.BeginPublish(draft.ID, token, store.PublishIntent{Dropped: []string{"f1"}, Verdict: "needs-decision"})
	if err != nil {
		t.Fatal(err)
	}
	preview := func(args ...string) (string, int) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if code := runDraftsPreview(append([]string{draft.ID, "--json"}, args...), &stdout, &stderr); code != 0 {
			t.Fatalf("preview exit=%d stderr=%q", code, stderr.String())
		}
		var result struct {
			Body     string
			Comments []gh.ReviewComment
		}
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Body, len(result.Comments)
	}
	if body, comments := preview("--drop="); !strings.Contains(body, "Review: needs-decision") || comments != 0 {
		t.Fatalf("pending preview ignored saved verdict or exclusions: %d comments, %q", comments, body)
	}
	if err := db.MarkPublishRejectedWithoutReview(draft.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.CancelPublish(draft.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if _, comments := preview(); comments != 0 {
		t.Fatalf("retry preview ignored saved exclusions: %d comments", comments)
	}
	if _, comments := preview("--drop="); comments != 1 {
		t.Fatalf("retry preview ignored explicit empty exclusions: %d comments", comments)
	}
}
