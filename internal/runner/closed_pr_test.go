package runner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreparePRReviewMarksClosedAndMissingPRsRefused(t *testing.T) {
	restoreCache := store.SetCacheDirForTest(t.TempDir())
	defer restoreCache()
	store.IsolateUserDirsForTest(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/221":
			fmt.Fprint(w, `{"number":221,"title":"merged pr","state":"closed","html_url":"https://github.com/o/r/pull/221","user":{"login":"me"},"author_association":"OWNER","head":{"sha":"deadbeef"},"base":{"sha":"000000","ref":"master"}}`)
		case "/repos/o/r/pulls/401", "/repos/o/r/pulls/403", "/repos/o/r/pulls/410", "/repos/o/r/pulls/429", "/repos/o/r/pulls/503":
			var status int
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/o/r/pulls/%d", &status)
			w.WriteHeader(status)
		case "/repos/o/r/pulls/4003":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusForbidden)
		case "/repos/o/r/pulls/404":
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	origin := makeBareCloneSource(t)
	var cloneCalls atomic.Int32
	stubRepoCloneURL(t, origin, &cloneCalls)

	ledger := openBookLedger(t)
	defer ledger.Close()
	cfg := store.Config{
		Model: "openai/gpt-5",
		Providers: []store.ProviderConfig{
			{Name: "openai", BaseURL: "https://api.openai.com/v1", Protocol: "openai-responses"},
		},
		Repos: []store.RepoConfig{{Name: "o/r"}},
	}
	deps := Deps{
		Config: cfg,
		Ledger: ledger,
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
	}

	for _, num := range []int{401, 403, 410, 429, 503, 4003} {
		res, err := PreparePRReview(t.Context(), deps, PRRequest{Owner: "o", Repo: "r", Number: num})
		if num == 503 {
			var api *gh.APIError
			failure, ok := gh.ReadFailureOf(err)
			if !ok || failure.Kind != gh.ReadServer || failure.Operation != "get_pr" || !errors.As(err, &api) || api.Status != 503 {
				t.Fatalf("prepare lost GitHub failure: %+v, %v", failure, err)
			}
		}
		ambiguous := num == 401 || num == 403 || num == 410
		if err == nil || res.PRUnverified != ambiguous || res.ClosedPR != nil || gh.IsTransient(err) == ambiguous {
			t.Errorf("case %d: unverified=%v closed=%v err=%v", num, res.PRUnverified, res.ClosedPR, err)
		}
	}
	for _, num := range []int{221, 404} {
		res, err := PreparePRReview(context.Background(), deps, PRRequest{Owner: "o", Repo: "r", Number: num})
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("PR #%d err = %v, want errors.Is(ErrRefused)", num, err)
		}
		if (res.ClosedPR != nil) != (num == 221) || res.PRUnverified != (num == 404) {
			t.Fatalf("unexpected closure evidence for PR #%d", num)
		}
	}
}
