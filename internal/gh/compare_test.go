package gh

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCompareCommitsParsesResponse(t *testing.T) {
	base := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	head := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var gotPath, gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{
			"status": "ahead",
			"ahead_by": 2,
			"behind_by": 0,
			"total_commits": 2,
			"base_commit": {"sha": "` + base + `"},
			"merge_base_commit": {"sha": "` + base + `"},
			"files": [
				{
					"sha": "1111111111111111111111111111111111111111",
					"filename": "pkg/new.go",
					"previous_filename": "pkg/old.go",
					"status": "renamed",
					"additions": 2,
					"deletions": 1,
					"changes": 3,
					"patch": "@@ -1,2 +1,3 @@\n package pkg\n-var a = 1\n+var a = 2\n+var b = 3"
				}
			]
		}`))
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL, HTTP: server.Client()}
	res, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
	if err != nil {
		t.Fatalf("CompareCommits: %v", err)
	}
	if gotPath != "/repos/acme/app/compare/"+base+"..."+head {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "per_page=1" {
		t.Fatalf("query = %q, want per_page=1", gotQuery)
	}
	if res.Status != "ahead" || res.AheadBy != 2 || res.BehindBy != 0 || res.TotalCommits != 2 {
		t.Fatalf("metadata = %+v", res)
	}
	if res.BaseSHA != base || res.MergeBaseSHA != base {
		t.Fatalf("shas = (%q, %q), want %q", res.BaseSHA, res.MergeBaseSHA, base)
	}
	if len(res.Files) != 1 || res.Files[0].Filename != "pkg/new.go" || res.Files[0].PreviousFilename != "pkg/old.go" || res.Files[0].Status != "renamed" || res.Files[0].Patch == "" {
		t.Fatalf("files = %+v", res.Files)
	}
}

func TestCompareCommitsRejectsIncompleteOrInvalidInput(t *testing.T) {
	base := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	head := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	t.Run("missing files array", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ahead","merge_base_commit":{"sha":"` + base + `"}}`))
		}))
		defer server.Close()
		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		_, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
		if !errors.Is(err, ErrResponseDecode) {
			t.Fatalf("err = %v, want ErrResponseDecode", err)
		}
	})

	t.Run("missing merge base", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"identical","files":[]}`))
		}))
		defer server.Close()
		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		_, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
		if !errors.Is(err, ErrResponseDecode) {
			t.Fatalf("err = %v, want ErrResponseDecode", err)
		}
	})

	t.Run("file entry missing filename", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ahead","merge_base_commit":{"sha":"` + base + `"},"files":[{"status":"modified"}]}`))
		}))
		defer server.Close()
		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		_, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
		if !errors.Is(err, ErrResponseDecode) {
			t.Fatalf("err = %v, want ErrResponseDecode", err)
		}
	})

	t.Run("renamed or copied file missing previous_filename", func(t *testing.T) {
		for _, status := range []string{"renamed", "copied"} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(`{"status":"ahead","merge_base_commit":{"sha":"` + base + `"},"files":[{"filename":"new.go","status":"` + status + `"}]}`))
			}))
			client := &Client{BaseURL: server.URL, HTTP: server.Client()}
			_, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
			server.Close()
			if !errors.Is(err, ErrResponseDecode) {
				t.Fatalf("status=%s err = %v, want ErrResponseDecode", status, err)
			}
		}
	})

	t.Run("empty files array is valid", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"status":"identical","merge_base_commit":{"sha":"` + base + `"},"files":[]}`))
		}))
		defer server.Close()
		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		res, err := client.CompareCommits(t.Context(), "acme", "app", base, head)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Status != "identical" || len(res.Files) != 0 {
			t.Fatalf("res = %+v", res)
		}
	})

	t.Run("invalid refs rejected before network", func(t *testing.T) {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			http.Error(w, "must not be called", http.StatusInternalServerError)
		}))
		defer server.Close()
		client := &Client{BaseURL: server.URL, HTTP: server.Client()}
		for _, tc := range [][4]string{
			{"", "app", base, head},
			{"acme", "", base, head},
			{"acme", "app", "", head},
			{"acme", "app", base, ""},
			{"acme", "app", "a...b", head},
			{"acme", "app", "refs/heads/main", head},
			{"acme", "app", base, "bad ref"},
		} {
			if _, err := client.CompareCommits(t.Context(), tc[0], tc[1], tc[2], tc[3]); err == nil {
				t.Fatalf("expected error for %v", tc)
			}
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("HTTP calls = %d, want 0 for invalid refs", got)
		}
	})
}
