package watch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

func TestProbePRsClassifiesClosedMissingOpenAndSkipsTransientErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"number":1,"title":"closed pr","state":"closed","html_url":"https://github.com/o/r/pull/1","user":{"login":"alice"},"author_association":"OWNER","head":{"sha":"aaa111"},"base":{"sha":"000000","ref":"master"}}`)
		case "/repos/o/r/pulls/2":
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		case "/repos/o/r/pulls/3":
			fmt.Fprint(w, `{"number":3,"title":"open pr","state":"open","html_url":"https://github.com/o/r/pull/3","user":{"login":"bob"},"author_association":"MEMBER","head":{"sha":"newhead333"},"base":{"sha":"000000","ref":"master"}}`)
		case "/repos/o/r/pulls/4":
			http.Error(w, `{"message":"Server Error"}`, http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	w := New(Options{
		GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()},
		Pulls:  NewMemoryPullsCache(),
	})

	k1 := state.NewPRKey("o", "r", 1)
	k2 := state.NewPRKey("o", "r", 2)
	k3 := state.NewPRKey("o", "r", 3)
	k4 := state.NewPRKey("o", "r", 4)
	probed := w.ProbePRs(context.Background(), []state.PRKey{k1, k2, k3, k4, k1})

	if p1, ok := probed[k1]; !ok || !p1.Closed || p1.Missing {
		t.Fatalf("k1 = %+v, ok=%v; want Closed=true Missing=false", p1, ok)
	}
	if p2, ok := probed[k2]; !ok || !p2.Closed || !p2.Missing {
		t.Fatalf("k2 = %+v, ok=%v; want Closed=true Missing=true", p2, ok)
	}
	if p3, ok := probed[k3]; !ok || p3.Closed || p3.Pull.State != "open" || p3.Pull.HeadSHA != "newhead333" {
		t.Fatalf("k3 = %+v, ok=%v; want open with head newhead333", p3, ok)
	}
	if p4, ok := probed[k4]; ok {
		t.Fatalf("k4 transient 500 should not be recorded as probed, got %+v", p4)
	}
}
