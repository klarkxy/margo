package runner

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/finding"
)

func TestPostRecordsReviewOwnership(t *testing.T) {
	for _, lf := range ledgerFactories {
		t.Run(lf.name, func(t *testing.T) {
			ts := newPostTestServer(t, strings.Repeat("a", 40), "open")
			db := lf.open(t)
			d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
			deps := postDeps(db, ts)
			transport := deps.GitHub.HTTP.Transport
			if transport == nil {
				transport = http.DefaultTransport
			}
			deps.GitHub.HTTP.Transport = postTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/repos/o/r/pulls/7/reviews/123/comments" {
					return transport.RoundTrip(r)
				}
				const body = `[
					{"id":501,"pull_request_review_id":123,"user":{"id":98765},"body":"<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->"},
					{"id":502,"pull_request_review_id":123,"user":{"id":42},"in_reply_to_id":501,"body":"<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->"},
					{"id":503,"pull_request_review_id":456,"user":{"id":42},"body":"<!-- margo {\"id\":\"f1\",\"kind\":\"bug\"} -->"},
					{"id":504,"pull_request_review_id":123,"user":{"id":42},"body":"<!-- margo {\"id\":\"other\",\"kind\":\"bug\"} -->"}
				]`
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})
			if _, err := Post(context.Background(), deps, d.ID, nil, confirmYes); err != nil {
				t.Fatal(err)
			}
			loaded, err := db.LoadDraft(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			p := loaded.Posted
			if p == nil || p.ReviewID != 123 || p.PublisherID != 98765 || len(p.RootCommentIDs) != 1 || p.RootCommentIDs["f1"] != 501 {
				t.Fatalf("unexpected review ownership %#v", p)
			}
		})
	}
}
