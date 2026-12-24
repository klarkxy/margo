package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreparePRReviewReusesPreflight(t *testing.T) {
	base, head := setupMaxLinesRepo(t)
	ledger := openBookLedger(t)
	defer ledger.Close()
	var detailGETs, issueQueries int
	transport := postTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7" {
			detailGETs++
		}
		if r.Method == http.MethodPost && r.URL.RequestURI() == "/graphql" {
			var op struct {
				Query     string
				Variables struct {
					Owner, Name string
					Number      int
				}
			}
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(&op); err != nil {
				t.Errorf("decode linked issue query: %v", err)
				return nil, err
			}
			v := op.Variables
			const wantQuery = `query($owner:String!, $name:String!, $number:Int!) { repository(owner:$owner, name:$name) { pullRequest(number:$number) { closingIssuesReferences(first:100, userLinkedOnly:false) { nodes { number repository { nameWithOwner } } pageInfo { hasNextPage } } } } }`
			if strings.Join(strings.Fields(op.Query), " ") == wantQuery &&
				v.Owner == "o" && v.Name == "r" && v.Number == 7 {
				issueQueries++
				const body = `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			}
		}
		t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		return nil, errors.New("unexpected GitHub request")
	})
	deps := Deps{
		Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}},
		Ledger: ledger,
		GitHub: &gh.Client{BaseURL: "https://github.invalid", HTTP: &http.Client{Transport: transport}},
	}
	pr := gh.PR{BaseRepo: "o/r", Number: 7, State: "open", HeadSHA: head, BaseSHA: base, BaseRef: "main"}
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, ExpectedHead: head, MaxLines: 1}
	host, id := deps.GitHub.ReadIdentity()
	ctx := WithPreparePR(t.Context(), host, id, pr, time.Now())
	_, err := PreparePRReview(ctx, deps, req)
	if detailGETs != 0 || issueQueries != 1 {
		t.Errorf("PR detail GETs=%d, linked issue queries=%d, want 0 and 1", detailGETs, issueQueries)
	}
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("matching preflight should reach the size check, got %v", err)
	}
}

func TestPreparePRReviewPriorityPropagatesReadClassAndWorkerOptions(t *testing.T) {
	base, head := setupMaxLinesRepo(t)
	orig := executeReview
	t.Cleanup(func() { executeReview = orig })

	for _, priority := range []bool{false, true} {
		name := "background"
		if priority {
			name = "priority"
		}
		t.Run(name, func(t *testing.T) {
			ledger := openBookLedger(t)
			defer ledger.Close()
			var gotPriority bool
			executeReview = func(ctx context.Context, _ store.Config, opts ReviewOptions, _ *source.ReviewInput) (review.Result, error) {
				gotPriority = opts.Priority
				return review.Result{Model: "fake"}, nil
			}
			wantClass := gh.ReadPrepare
			if priority {
				wantClass = gh.ReadInteractive
			}
			var checkedRequests int
			transport := postTestTransport(func(r *http.Request) (*http.Response, error) {
				checkedRequests++
				if got := gh.ReadClassOf(r.Context()); got != wantClass {
					t.Errorf("%s %s read class = %v, want %v", r.Method, r.URL.Path, got, wantClass)
				}
				if r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7" {
					body := `{"number":7,"state":"open","head":{"sha":"` + head + `"},"base":{"ref":"main","sha":"` + base + `","repo":{"full_name":"o/r"}},"user":{"login":"me"},"author_association":"MEMBER"}`
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				if r.Method == http.MethodPost && r.URL.RequestURI() == "/graphql" {
					const body = `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
			})
			deps := Deps{
				Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}},
				Ledger: ledger,
				GitHub: &gh.Client{BaseURL: "https://github.invalid", HTTP: &http.Client{Transport: transport}},
			}
			req := PRRequest{Owner: "o", Repo: "r", Number: 7, ExpectedHead: head, Priority: priority}
			if _, err := PreparePRReview(t.Context(), deps, req); err != nil {
				t.Fatalf("PreparePRReview: %v", err)
			}
			if gotPriority != priority {
				t.Fatalf("ReviewOptions.Priority = %v, want %v", gotPriority, priority)
			}
			if checkedRequests == 0 {
				t.Fatal("expected at least one GitHub read request")
			}
		})
	}
}
