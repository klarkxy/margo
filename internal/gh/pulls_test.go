package gh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestPullPageMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewReadScheduler()
		defer s.Close()
		var requests int
		c := &Client{BaseURL: "http://localhost", Scheduler: s, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) != 30*time.Second {
				t.Fatalf("page %d deadline %v", requests, deadline)
			}
			time.Sleep(200 * time.Millisecond)
			resp := &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("[]"))}
			if requests == 1 {
				resp.Header.Set("Link", `</repos/o/r/pulls?page=2>; rel="next"`)
			}
			return resp, nil
		})}}
		var m PullMetrics
		_, _, err := c.ListOpenPulls(WithPullMetrics(t.Context(), &m), "o", "r", PullsCache{})
		if err != nil || m.Pages != 2 || m.Requests != 2 || m.Queue != 800*time.Millisecond || m.HTTP != 400*time.Millisecond {
			t.Fatalf("listing %+v, %v", m, err)
		}
		var canceled PullMetrics
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, _, err = c.ListOpenPulls(WithPullMetrics(ctx, &canceled), "o", "r", PullsCache{})
		if !errors.Is(err, context.DeadlineExceeded) || canceled != (PullMetrics{Queue: 100 * time.Millisecond}) || requests != 2 {
			t.Fatalf("queued cancellation %+v, %v", canceled, err)
		}
	})
}

func TestPullIncompleteCacheAndPartialFailure(t *testing.T) {
	const first = "/repos/o/r/pulls?state=open&per_page=100"
	const next = "/repos/o/r/pulls?page=2"
	for _, tc := range []struct{ name, body, link string }{
		{"non-open", `[{"number":3,"state":"closed","head":{"sha":"h"}}]`, ""},
		{"missing head", `[{"number":2}]`, ""},
		{"invalid number", `[{"number":-1,"head":{"sha":"h"}}]`, ""},
		{"wrong repo", "[]", `</repos/o/other/pulls?page=3>; rel="next"`},
		{"duplicate page", "[]", `</repos/o/r/pulls?page=3&page=4>; rel="next"`},
		{"bad link", "[]", `<>; rel="next"`},
		{"changed scope", "[]", `</repos/o/r/pulls?page=3&state=closed>; rel="next"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := PullsCache{Version: PullsCacheVersion, Pages: []PullsPage{
				{Path: first, ETag: "old", Next: next, Pulls: []Pull{{Number: 1, State: "open", HeadSHA: "old"}}},
				{Path: next, ETag: "broken", Pulls: []Pull{{Number: 2}}},
			}}
			var requests int
			c := &Client{BaseURL: "http://localhost", HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				requests++
				if r.Header.Get("If-None-Match") != "" || requests > 3 {
					t.Fatalf("unexpected request %d %v", requests, r.Header)
				}
				if requests == 1 {
					return &http.Response{StatusCode: 304, Body: http.NoBody}, nil
				}
				body, link := tc.body, tc.link
				if requests == 2 {
					body, link = "["+pullJSON(1)+"]", `</repos/o/r/pulls?page=2>; rel="next"`
				}
				h := http.Header{}
				if link != "" {
					h.Set("Link", link)
				}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}}
			var m PullMetrics
			pulls, after, err := c.ListOpenPulls(WithPullMetrics(t.Context(), &m), "o", "r", cache)
			if err == nil || pulls != nil || !reflect.DeepEqual(cache, after) || after.Pages[0].ETag != "old" || m.Requests != 3 || m.Pages != 1 {
				t.Fatalf("partial result %v %+v %+v %v", pulls, after, m, err)
			}
		})
	}
}

func TestPullNumericPagination(t *testing.T) {
	for _, tc := range []struct {
		name, link, second string
		wantCalls          int
		ok                 bool
	}{
		{"relative", "/repositories/42/pulls?page=2", "", 2, true},
		{"absolute", "/repositories/42/pulls?state=open&per_page=100&page=2", "", 2, true},
		{"different ID", "/repositories/43/pulls?page=2", "", 1, false},
		{"switch ID", "/repositories/42/pulls?page=2", "/repositories/43/pulls?page=3", 2, false},
		{"wrong base", "/repositories/42/pulls?page=2", "", 2, false},
		{"foreign", "https://foreign.invalid/repositories/42/pulls?page=2", "", 1, false},
		{"malformed", "/repositories/42x/pulls?page=2", "", 1, false},
		{"jump", "/repositories/42/pulls?page=3", "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := 1
				link := tc.link
				name := "o/r"
				if r.URL.Query().Has("page") {
					n = 2
					link = tc.second
					if r.URL.Path != "/repositories/42/pulls" {
						t.Errorf("path %s", r.URL.Path)
					}
					if tc.name == "wrong base" {
						name = "o/other"
					}
				} else if tc.name == "absolute" {
					link = "http://" + r.Host + link
				}
				if link != "" {
					w.Header().Set("Link", "<"+link+">; rel=next")
				}
				w.Header().Set("ETag", "tag")
				if r.Header.Get("If-None-Match") == "tag" {
					w.WriteHeader(304)
					return
				}
				fmt.Fprintf(w, `[{"state":"open","number":%d,"head":{"sha":"h"},"base":{"repo":{"id":42,"full_name":%q}}}]`, n, name)
			}))
			defer srv.Close()
			c := testClient(srv)
			ctx := WithReadAdmission(t.Context(), func(_ context.Context, _, _, repo, op string) (func(error), error) {
				calls++
				if repo != "o/r" || op != "list_pulls" {
					t.Errorf("admission %s %s", repo, op)
				}
				return nil, nil
			})
			pulls, cache, err := c.ListOpenPulls(ctx, "o", "r", PullsCache{})
			if calls != tc.wantCalls || (err == nil) != tc.ok || !tc.ok && (pulls != nil || len(cache.Pages) != 0) {
				t.Fatalf("calls=%d pulls=%d err=%v", calls, len(pulls), err)
			}
			if tc.ok {
				p, _, err := c.ListOpenPulls(ctx, "o", "r", cache)
				if err != nil || len(p) != 2 || calls != 4 {
					t.Fatalf("304: %v %v %d", p, err, calls)
				}
			}
		})
	}
}

func TestPullCrossPageOverlap(t *testing.T) {
	const first = "/repos/o/r/pulls?state=open&per_page=100"
	const next = "/repos/o/r/pulls?page=2"
	for _, mode := range []string{"live", "304 first", "304 second", "bad cache", "same page"} {
		t.Run(mode, func(t *testing.T) {
			cached := func(n int) []Pull { return []Pull{{Number: n, State: "open", HeadSHA: "h"}} }
			cache := PullsCache{Version: PullsCacheVersion, Pages: []PullsPage{{Path: first, Next: next, ETag: "a", Pulls: cached(1)}, {Path: next, ETag: "b", Pulls: cached(2)}}}
			if mode == "bad cache" {
				cache.Pages[1].Pulls = cached(1)
			}
			c := &Client{BaseURL: "https://fixture.invalid", HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				second := r.URL.Query().Has("page")
				h := http.Header{}
				n := 1
				if mode == "bad cache" && r.Header.Get("If-None-Match") != "" {
					t.Error("conditional read from overlapping cache")
				}
				if mode == "bad cache" || mode == "304 first" && !second || mode == "304 second" && second {
					return &http.Response{StatusCode: 304, Body: http.NoBody}, nil
				}
				if !second && mode != "same page" {
					h.Set("Link", "<"+next+">; rel=next")
				}
				if mode == "304 second" {
					n = 2
				}
				body := pullJSON(n)
				if mode == "same page" {
					body += "," + body
				}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("[" + body + "]"))}, nil
			})}}
			pulls, after, err := c.ListOpenPulls(t.Context(), "o", "r", cache)
			if mode == "same page" {
				if err != nil || len(pulls) != 1 {
					t.Fatalf("same page: %v %v", pulls, err)
				}
				return
			}
			if err == nil || pulls != nil || !reflect.DeepEqual(after, cache) {
				t.Fatalf("overlap accepted: pulls=%d err=%v", len(pulls), err)
			}
		})
	}
}
