package runner

import (
	"errors"
	"net/http"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreparePRReviewReusesPreflight(t *testing.T) {
	base, head := setupMaxLinesRepo(t)
	ledger := openBookLedger(t)
	defer ledger.Close()
	transport := postTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		return nil, errors.New("unexpected GitHub request")
	})
	deps := Deps{
		Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}},
		Ledger: ledger,
		GitHub: &gh.Client{BaseURL: "https://github.invalid", HTTP: &http.Client{Transport: transport}},
	}
	pr := gh.PR{BaseRepo: "o/r", Number: 7, State: "open", HeadSHA: head, BaseSHA: base, BaseRef: "main"}
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, Preflight: &pr, ExpectedHead: head, MaxLines: 1}
	if _, err := PreparePRReview(t.Context(), deps, req); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("matching preflight should reach the size check, got %v", err)
	}
	req.ExpectedHead = base
	res, err := PreparePRReview(t.Context(), deps, req)
	if !errors.Is(err, ErrRefused) || res.Pull == nil || res.Pull.HeadSHA != head {
		t.Fatalf("changed head: pull=%+v err=%v", res.Pull, err)
	}
	pr.BaseRepo = "other/r"
	res, err = PreparePRReview(t.Context(), deps, req)
	if !errors.Is(err, ErrRefused) || !res.PRUnverified || res.Pull != nil {
		t.Fatalf("wrong repository: unverified=%v pull=%+v err=%v", res.PRUnverified, res.Pull, err)
	}
}
