package gh

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetPRParsesMergeableFields(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, HTTP: server.Client()}

	body = `{"number":7,"state":"open","mergeable":false,"mergeable_state":"dirty","head":{"sha":"h1"},"base":{"sha":"b1","ref":"main","repo":{"full_name":"o/r"}}}`
	pr, err := client.GetPR(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Mergeable == nil || *pr.Mergeable || pr.MergeableState != "dirty" {
		t.Fatalf("mergeable = (%v, %q), want (false, dirty)", pr.Mergeable, pr.MergeableState)
	}

	body = `{"number":7,"state":"open","mergeable":null,"mergeable_state":"unknown","head":{"sha":"h1"},"base":{"sha":"b1","ref":"main","repo":{"full_name":"o/r"}}}`
	pr, err = client.GetPR(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Mergeable != nil || pr.MergeableState != "unknown" {
		t.Fatalf("mergeable = (%v, %q), want (nil, unknown)", pr.Mergeable, pr.MergeableState)
	}
}
