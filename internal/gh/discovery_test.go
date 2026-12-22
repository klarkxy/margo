package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestEnumerationAndPulls101WithOverlappingPages(t *testing.T) {
	var overlap atomic.Bool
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
			if r.URL.Path == "/repos/me/r1/pulls" && !overlap.Load() {
				start = 101
			}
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
	overlap.Store(true)
	pulls, cache, err := c.ListOpenPulls(t.Context(), "me", "r1", PullsCache{})
	if err == nil || pulls != nil || len(cache.Pages) != 0 {
		t.Fatalf("overlap: %d pulls, %d pages, %v", len(pulls), len(cache.Pages), err)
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

func TestRoundReadWaiterRetriesAfterPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var read roundRead[string]
		entered, release := make(chan struct{}), make(chan struct{})
		recovered := make(chan any, 1)
		go func() {
			defer func() { recovered <- recover() }()
			read.get(t.Context(), func() (string, bool) {
				close(entered)
				<-release
				panic("load failed")
			})
		}()
		<-entered
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		result := make(chan string, 1)
		go func() { result <- read.get(ctx, func() (string, bool) { return "loaded", true }) }()
		synctest.Wait()
		select {
		case <-result:
			t.Fatal("waiter returned before first load finished")
		default:
		}
		close(release)
		if p := <-recovered; p != "load failed" {
			t.Fatalf("recovered %v", p)
		}
		if got := <-result; got != "loaded" || ctx.Err() != nil {
			t.Fatalf("waiter returned %q, context error %v", got, ctx.Err())
		}
	})
}

func TestAffiliatedRetriesCanceledReadInSameRound(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	first, cancel := context.WithCancel(ctx)
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/user/repos" && !r.URL.Query().Has("affiliation"):
			fmt.Fprint(w, "[]")
		case r.URL.Path == "/user/repos":
			if calls.Add(1) == 1 {
				cancel()
				<-r.Context().Done()
				return
			}
			fmt.Fprint(w, `[{"full_name":"me/recovered"}]`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, HTTP: server.Client()}
	round := client.NewAccessCheck(ctx)
	failed := round.ListOwnerRepos(first, "me")
	if !failed.Primary.Complete || failed.Affiliated.Complete || !errors.Is(failed.Affiliated.Err, context.Canceled) || calls.Load() != 1 {
		t.Fatalf("first read: %+v, calls=%d", failed, calls.Load())
	}
	recovered := round.ListOwnerRepos(ctx, "me")
	if !recovered.Complete() || recovered.Err() != nil || calls.Load() != 2 || len(recovered.Affiliated.Repos) != 1 || recovered.Affiliated.Repos[0].FullName != "me/recovered" {
		t.Fatalf("second read: %+v, calls=%d", recovered, calls.Load())
	}
}
