package gh

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestEnumerationAndPulls101WithOverlappingPages(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
			return
		case "/user/repos":
			if r.URL.Query().Has("affiliation") {
				fmt.Fprint(w, `[{"full_name":"Me/R1","disabled":true},{"full_name":"me2/r1"}]`)
				return
			}
		case "/repos/me/r1/pulls":
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		start, end := 1, 100
		if r.URL.Query().Get("page") == "2" {
			start, end = 100, 101
		} else {
			w.Header().Set("Link", `<`+server.URL+r.URL.Path+`?page=2>; rel="next"`)
		}
		fmt.Fprint(w, "[")
		for i := start; i <= end; i++ {
			if i != start {
				fmt.Fprint(w, ",")
			}
			if r.URL.Path == "/user/repos" {
				fmt.Fprintf(w, `{"full_name":"me/r%d"}`, i)
			} else {
				fmt.Fprint(w, pullJSON(i))
			}
		}
		fmt.Fprint(w, "]")
	}))
	defer server.Close()
	c := testClient(server)
	result := c.ListOwnerRepos(t.Context(), "me")
	if !result.Complete() || result.Primary.Pages != 2 || len(result.Repos) != 101 || result.Repos[100].FullName != "me/r101" || !result.Repos[0].Disabled || len(result.Conflicts) != 1 {
		t.Fatalf("owner result: %+v", result)
	}
	pulls, _, err := c.ListOpenPulls(t.Context(), "me", "r1", PullsCache{})
	if err != nil || len(pulls) != 101 || pulls[100].Number != 101 {
		t.Fatalf("pulls: %d: %v", len(pulls), err)
	}
}

func TestListOpenPulls304RecoversOnlyOnceAndKeepsCompleteCache(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 || n == 3 || n == 4 {
			if r.Header.Get("If-None-Match") != "" {
				t.Error("sent an ETag for an invalid page")
			}
			w.WriteHeader(304)
			return
		}
		w.Header().Set("ETag", "valid")
		fmt.Fprint(w, "["+pullJSON(1)+"]")
	}))
	defer server.Close()
	c := testClient(server)
	pulls, cache, err := c.ListOpenPulls(t.Context(), "o", "r", PullsCache{})
	if err != nil || len(pulls) != 1 || hits.Load() != 2 {
		t.Fatalf("unconditional retry: %+v %v", pulls, err)
	}
	cache.Pages[0].Path = "/repos/o/r/pulls?page=3"
	pulls, after, err := c.ListOpenPulls(t.Context(), "o", "r", cache)
	if err == nil || pulls != nil || hits.Load() != 4 || !reflect.DeepEqual(cache, after) {
		t.Fatalf("invalid page reused: %+v %v", pulls, err)
	}
}
