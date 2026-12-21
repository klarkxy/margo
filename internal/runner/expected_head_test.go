package runner

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestPreparePRReviewChecksSelectedHeadBeforeReview(t *testing.T) {
	base, head := setupMaxLinesRepo(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"number":7,"state":"open","user":{"login":"alice"},"head":{"sha":%q},"base":{"repo":{"full_name":"o/r"},"sha":%q,"ref":"main"}}`, head, base)
	}))
	defer server.Close()
	ledger := openBookLedger(t)
	defer ledger.Close()
	deps := Deps{
		Config: store.Config{Model: "fake", Repos: []store.RepoConfig{{Name: "o/r"}}},
		Ledger: ledger,
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
	}
	req := PRRequest{Owner: "o", Repo: "r", Number: 7, ExpectedHead: base, MaxLines: 1}
	res, err := PreparePRReview(t.Context(), deps, req)
	if !errors.Is(err, ErrRefused) || res.Pull == nil || res.Pull.HeadSHA != head || res.Draft.ID != "" {
		t.Fatalf("stale selection: pull=%+v draft=%q err=%v", res.Pull, res.Draft.ID, err)
	}
	req.ExpectedHead = head
	if _, err := PreparePRReview(t.Context(), deps, req); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("matching selection should reach the size check, got %v", err)
	}
}
