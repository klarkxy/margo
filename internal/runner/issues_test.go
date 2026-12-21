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

func TestLinkedIssuesSnapshot(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/graphql":
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":42,"repository":{"nameWithOwner":"o/r"}}]}}}}}`)
		case "/repos/o/r/issues/42":
			fmt.Fprint(w, `{"number":42,"title":"core","state":"open","body":"keep this requirement","comments":80}`)
		case "/repos/o/r/issues/42/comments", "/repos/o/r/issues/2":
			http.Error(w, "private error", 403)
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, `{"number":1,"title":"other change","pull_request":{},"body":"unrelated implementation"}`)
		case "/repos/o/r/issues/3":
			fmt.Fprint(w, `{"number":3,"title":"background","comments":0,"body":"omitted mention"}`)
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
	for _, want := range []string{"#42 [closing]", "keep this requirement", "80 comments", "discussion not loaded (permission denied)", "#1 [related PR]", "#2 [mention]", "metadata, body and discussion not loaded (permission denied)", "#3 [mention]"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, bad := range []string{"private error", "unrelated implementation", "omitted mention"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q", bad)
		}
	}
}
