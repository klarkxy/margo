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

func TestProbePRsRequiresPositiveClosureEvidence(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"number":1,"title":"closed pr","state":"closed","html_url":"https://github.com/o/r/pull/1","user":{"login":"alice"},"author_association":"OWNER","head":{"sha":"aaa111"},"base":{"sha":"000000","ref":"master"}}`)
		case "/repos/o/r/pulls/2":
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		case "/repos/o/r/pulls/3":
			fmt.Fprint(w, `{"number":3,"title":"open pr","state":"open","html_url":"https://github.com/o/r/pull/3","user":{"login":"bob"},"author_association":"MEMBER","head":{"sha":"newhead333"},"base":{"sha":"000000","ref":"master"}}`)
		case "/repos/o/r/pulls/5":
			w.WriteHeader(http.StatusGone)
		case "/repos/o/r/pulls/6":
			w.WriteHeader(http.StatusForbidden)
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"number":7,"base":{"repo":{"full_name":"o/r"}}}`)
		case "/repos/o/r/pulls/8":
			fmt.Fprint(w, `{"number":8,"state":"closed","base":{"repo":{"full_name":"elsewhere/r"}}}`)
		case "/repos/o/r/pulls/9":
			fmt.Fprint(w, `{"number":10,"state":"closed","base":{"repo":{"full_name":"o/r"}}}`)
		case "/repos/o/r/pulls/10":
			w.WriteHeader(http.StatusTooManyRequests)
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
	keys := []state.PRKey{k1, k2, k3, k4, k1}
	for n := 5; n <= 10; n++ {
		keys = append(keys, state.NewPRKey("o", "r", n))
	}
	probed := w.ProbePRs(context.Background(), keys)
	for _, k := range keys[5:] {
		if p := probed[k]; p.State != ProbeUnknown || p.Reason == "" {
			t.Errorf("unverified %v: %+v", k, p)
		}
	}
	if p := ClassifyPR(k1, gh.PR{}, context.DeadlineExceeded); p.State != ProbeUnknown || p.Reason != "timeout" {
		t.Fatalf("timeout: %+v", p)
	}
	if p := ClassifyPR(k1, gh.PR{BaseRepo: "o/r", Number: 1, State: "open", HeadSHA: "abc def"}, nil); p.State != ProbeUnknown || p.Reason != "invalid_state" {
		t.Fatalf("whitespace head sha: %+v, want unknown invalid_state", p)
	}

	for key, want := range map[state.PRKey]ProbeState{k1: ProbeClosed, k2: ProbeUnknown, k3: ProbeOpen, k4: ProbeUnknown} {
		if p := probed[key]; p.State != want || p.Reason == "" {
			t.Errorf("%v = %+v, want %s", key, p, want)
		}
	}
	if probed[k3].Pull.HeadSHA != "newhead333" {
		t.Fatal("lost open head")
	}
}

func TestReconcileKeepsIncompleteCleanup(t *testing.T) {
	w := New(Options{})
	w.pendingReconcile = map[string]bool{"o/r": true}
	vanished := map[string]bool{"o/r": true}
	w.ReconcileDone(nil, nil, vanished, nil, map[string]error{"o/r": fmt.Errorf("pending cleanup")})
	if !w.pendingReconcile["o/r"] {
		t.Fatal("last open work disappeared before reference cleanup completed")
	}
	w.ReconcileDone(nil, nil, vanished, nil, nil)
	if w.pendingReconcile["o/r"] {
		t.Fatal("reconciliation did not complete")
	}
}
