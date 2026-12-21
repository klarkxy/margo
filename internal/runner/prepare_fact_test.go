package runner

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestPreparePRUsesOnlyCurrentProbe(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"number":1,"state":"closed","base":{"repo":{"full_name":"o/r"}}}`)
	}))
	defer srv.Close()
	client := &gh.Client{BaseURL: srv.URL, HTTP: srv.Client(), User: "a"}
	host, id := client.ReadIdentity()
	now := time.Unix(1000, 0)
	fact := gh.PR{Number: 1, BaseRepo: "o/r", HeadSHA: "a", State: "open"}
	ctx := WithPreparePR(t.Context(), host, id, fact, now)
	req := PRRequest{Owner: "o", Repo: "r", Number: 1, ExpectedHead: "a"}
	if got, err := preparePR(ctx, client, req, now); err != nil || got.HeadSHA != "a" || calls.Load() != 0 {
		t.Fatalf("fresh read: %+v %v calls=%d", got, err, calls.Load())
	}
	for _, tc := range []string{"expired", "head", "repo", "number", "identity"} {
		t.Run(tc, func(t *testing.T) {
			at, q := now, req
			switch tc {
			case "expired":
				at = now.Add(5 * time.Second)
			case "head":
				q.ExpectedHead = "other"
			case "repo":
				q.Repo = "other"
			case "number":
				q.Number = 2
			case "identity":
				client.User = "b"
			}
			before := calls.Load()
			if got, err := preparePR(ctx, client, q, at); err != nil || got.State != "closed" || calls.Load() != before+1 {
				t.Fatalf("wanted live read: %+v %v calls=%d", got, err, calls.Load())
			}
		})
	}
}
