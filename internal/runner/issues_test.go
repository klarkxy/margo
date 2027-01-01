package runner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
)

func linkedIssuesTimeoutClient(t *testing.T, timeoutPath string) *gh.Client {
	transport := postTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			defer r.Body.Close()
		}
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case timeoutPath:
			return nil, context.DeadlineExceeded
		case "/graphql":
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":42,"repository":{"nameWithOwner":"o/r"}}]}}}}}`)
		case "/repos/o/r/issues/2":
			fmt.Fprint(w, `{"number":2,"title":"sibling","comments":0,"body":"keep this requirement"}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			return nil, fmt.Errorf("unexpected request %s", r.URL)
		}
		return w.Result(), nil
	})
	return &gh.Client{BaseURL: "https://github.invalid", HTTP: &http.Client{Transport: transport}}
}

func TestLinkedIssuesDiscoveryTimeoutKeepsBodyRefs(t *testing.T) {
	client := linkedIssuesTimeoutClient(t, "/graphql")
	pr := source.PRRef{Owner: "o", Repo: "r", Number: 7, Body: "Fixes #2"}
	issues, note := linkedIssues(context.Background(), client, pr)
	if note != "GitHub closing issue discovery incomplete (unavailable)" {
		t.Errorf("discovery note = %q", note)
	}
	if len(issues) != 1 || issues[0].Number != 2 || issues[0].Source != "body" || issues[0].Relation != "requirement" || issues[0].Body != "keep this requirement" || issues[0].ReadError != "" {
		t.Fatalf("body reference after discovery timeout: %+v", issues)
	}
}

func TestLinkedIssuesIssueTimeoutPreservesSibling(t *testing.T) {
	client := linkedIssuesTimeoutClient(t, "/repos/o/r/issues/42")
	pr := source.PRRef{Owner: "o", Repo: "r", Number: 7, Body: "Fixes #2"}
	issues, note := linkedIssues(context.Background(), client, pr)
	if note != "" || len(issues) != 2 {
		t.Fatalf("issues = %+v, discovery note = %q", issues, note)
	}
	if failed := issues[0]; failed.Number != 42 || failed.Relation != "closing" || failed.ReadError != "unavailable" {
		t.Errorf("timed out issue: %+v", failed)
	}
	if sibling := issues[1]; sibling.Number != 2 || sibling.Body != "keep this requirement" || sibling.ReadError != "" {
		t.Errorf("sibling issue: %+v", sibling)
	}
}

func TestLinkedIssuesSnapshot(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":42,"repository":{"nameWithOwner":"o/r"}}]}}}}}`)
		case "/repos/o/r/issues/42":
			fmt.Fprint(w, `{"number":42,"title":"core","state":"open","body":"keep this requirement","comments":80}`)
		case "/repos/o/r/issues/42/comments", "/repos/o/r/issues/2":
			http.Error(w, "private error", http.StatusForbidden)
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, `{"number":1,"title":"other change","pull_request":{},"body":"unrelated implementation"}`)
		case "/repos/o/r/issues/3":
			fmt.Fprint(w, `{"number":3,"title":"background","comments":0,"body":"background details"}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	pr := &source.PRRef{Owner: "o", Repo: "r", Number: 7, Body: "#1 #2 #3 other/r#4 #7"}
	pr.Issues, pr.DiscoveryNote = linkedIssues(context.Background(), &gh.Client{BaseURL: s.URL, HTTP: s.Client()}, *pr)
	s.Close()
	if len(pr.Issues) != 4 || pr.Issues[0].Number != 42 {
		t.Fatalf("snapshot %+v", pr)
	}
	input := &source.ReviewInput{Mode: source.ModePR, PR: pr, Diff: &diff.Set{}}
	got := review.BuildCommon(input, "en").Change
	for _, want := range []string{"#42 [closing]", "keep this requirement", "80 comments", "discussion not loaded (permission denied)", "#1 [related PR]", "body omitted from catalog (use read_discussion kind=body)", "#2 [mention]", "metadata, body and discussion not loaded (permission denied)", "### #3 [mention]\n\nbackground details"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, bad := range []string{"private error", "unrelated implementation"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
}
