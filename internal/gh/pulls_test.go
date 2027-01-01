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
		wantCanceled := PullMetrics{
			Queue:       100 * time.Millisecond,
			FailedPage:  1,
			FailedQueue: 100 * time.Millisecond,
			Failure:     PullFailureRoundBudget,
		}
		if !errors.Is(err, context.DeadlineExceeded) || canceled != wantCanceled || requests != 2 {
			t.Fatalf("queued cancellation %+v, %v", canceled, err)
		}
		pageErr, ok := PullPageErrorOf(err)
		if !ok || pageErr.Page != 1 || pageErr.Failure != PullFailureRoundBudget || pageErr.FailedQueue != 100*time.Millisecond || pageErr.FailedHTTP != 0 {
			t.Fatalf("page error %+v ok=%v", pageErr, ok)
		}
	})
}

func TestPullPageFailureDiagnostics(t *testing.T) {
	t.Run("single page timeout vs round budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const first = "/repos/o/r/pulls?state=open&per_page=100"
			trusted := PullsCache{
				Version: PullsCacheVersion,
				Pages: []PullsPage{{
					Path:  first,
					ETag:  "trusted-1",
					Pulls: []Pull{{Number: 99, State: "open", HeadSHA: "trusted-sha"}},
				}},
			}

			// Single-page 30s timeout on page 3 while round budget (75s) is still alive.
			s1 := NewReadScheduler()
			defer s1.Close()
			c1 := &Client{BaseURL: "https://fixture.invalid", Scheduler: s1, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				page := 1
				_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
				delay := 2 * time.Second
				if page == 3 {
					delay = 40 * time.Second
				}
				select {
				case <-time.After(delay):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				h := http.Header{"ETag": {fmt.Sprintf("p%d", page)}}
				if page < 4 {
					h.Set("Link", fmt.Sprintf(`</repos/o/r/pulls?page=%d>; rel="next"`, page+1))
				}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("[" + pullJSON(page) + "]"))}, nil
			})}}
			roundCtx1, cancel1 := context.WithTimeout(t.Context(), 75*time.Second)
			defer cancel1()
			var m1 PullMetrics
			pulls1, after1, err1 := c1.ListOpenPulls(WithPullMetrics(roundCtx1, &m1), "o", "r", trusted)
			if err1 == nil || pulls1 != nil || !reflect.DeepEqual(after1, trusted) {
				t.Fatalf("page timeout result pulls=%v after=%+v err=%v", pulls1, after1, err1)
			}
			if m1.Pages != 2 || m1.Requests != 3 || m1.FailedPage != 3 || m1.OverlapPage != 0 || m1.Failure != PullFailurePageTimeout {
				t.Fatalf("page timeout metrics = %+v", m1)
			}
			if m1.FailedHTTP != 30*time.Second || m1.HTTP != 34*time.Second || m1.Queue != 0 || m1.FailedQueue != 0 {
				t.Fatalf("page timeout durations = %+v", m1)
			}
			f1, ok := ReadFailureOf(err1)
			if !ok || f1.Kind != ReadTimeout || ReadErrorCode(err1) != "timeout" || !errors.Is(err1, context.DeadlineExceeded) {
				t.Fatalf("page timeout classification f=%+v code=%q err=%v", f1, ReadErrorCode(err1), err1)
			}
			if !strings.Contains(err1.Error(), "page 3") || !strings.Contains(err1.Error(), string(PullFailurePageTimeout)) {
				t.Fatalf("page timeout message = %q", err1.Error())
			}

			// Round budget exhaustion during HTTP on page 3 (26s + 26s + remaining 23s < 30s).
			s2 := NewReadScheduler()
			defer s2.Close()
			c2 := &Client{BaseURL: "https://fixture.invalid", Scheduler: s2, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				page := 1
				_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
				select {
				case <-time.After(26 * time.Second):
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				h := http.Header{"ETag": {fmt.Sprintf("p%d", page)}}
				if page < 4 {
					h.Set("Link", fmt.Sprintf(`</repos/o/r/pulls?page=%d>; rel="next"`, page+1))
				}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("[" + pullJSON(page) + "]"))}, nil
			})}}
			roundCtx2, cancel2 := context.WithTimeout(t.Context(), 75*time.Second)
			defer cancel2()
			var m2 PullMetrics
			pulls2, after2, err2 := c2.ListOpenPulls(WithPullMetrics(roundCtx2, &m2), "o", "r", trusted)
			if err2 == nil || pulls2 != nil || !reflect.DeepEqual(after2, trusted) {
				t.Fatalf("round budget result pulls=%v after=%+v err=%v", pulls2, after2, err2)
			}
			if m2.Pages != 2 || m2.Requests != 3 || m2.FailedPage != 3 || m2.Failure != PullFailureRoundBudget {
				t.Fatalf("round budget metrics = %+v", m2)
			}
			if m2.FailedHTTP != 23*time.Second || m2.HTTP != 75*time.Second {
				t.Fatalf("round budget durations = %+v", m2)
			}
			f2, ok := ReadFailureOf(err2)
			if !ok || f2.Kind != ReadCanceled || ReadErrorCode(err2) != "timeout" || !errors.Is(err2, context.DeadlineExceeded) {
				t.Fatalf("round budget classification f=%+v code=%q err=%v", f2, ReadErrorCode(err2), err2)
			}
			if !strings.Contains(err2.Error(), "page 3") || !strings.Contains(err2.Error(), string(PullFailureRoundBudget)) {
				t.Fatalf("round budget message = %q", err2.Error())
			}

			// Round budget exhaustion while waiting in scheduler queue before page 2 HTTP.
			s3 := NewReadScheduler()
			defer s3.Close()
			c3 := &Client{BaseURL: "https://fixture.invalid", Scheduler: s3, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				time.Sleep(200 * time.Millisecond)
				h := http.Header{"Link": {`</repos/o/r/pulls?page=2>; rel="next"`}}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("[" + pullJSON(1) + "]"))}, nil
			})}}
			roundCtx3, cancel3 := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel3()
			var m3 PullMetrics
			_, after3, err3 := c3.ListOpenPulls(WithPullMetrics(roundCtx3, &m3), "o", "r", trusted)
			if err3 == nil || !reflect.DeepEqual(after3, trusted) {
				t.Fatalf("queue budget after=%+v err=%v", after3, err3)
			}
			if m3.Pages != 1 || m3.Requests != 1 || m3.FailedPage != 2 || m3.Failure != PullFailureRoundBudget ||
				m3.FailedQueue != 300*time.Millisecond || m3.Queue != 300*time.Millisecond || m3.FailedHTTP != 0 || m3.HTTP != 200*time.Millisecond {
				t.Fatalf("queue budget metrics = %+v", m3)
			}
		})
	})

	t.Run("adjacent page overlap 3 and 4", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const first = "/repos/o/r/pulls?state=open&per_page=100"
			trusted := PullsCache{
				Version: PullsCacheVersion,
				Pages: []PullsPage{{
					Path:  first,
					ETag:  "trusted",
					Pulls: []Pull{{Number: 1, State: "open", HeadSHA: "h1"}},
				}},
			}
			s := NewReadScheduler()
			defer s.Close()
			c := &Client{BaseURL: "https://fixture.invalid", Scheduler: s, HTTP: &http.Client{Transport: scheduledTransport(func(r *http.Request) (*http.Response, error) {
				page := 1
				_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
				httpDelay := time.Duration(page) * 100 * time.Millisecond
				time.Sleep(httpDelay)
				h := http.Header{"ETag": {fmt.Sprintf("e%d", page)}}
				if page < 4 {
					h.Set("Link", fmt.Sprintf(`</repos/o/r/pulls?page=%d>; rel="next"`, page+1))
				}
				prNum := page
				if page == 4 {
					prNum = 3 // Duplicate PR from page 3.
				}
				return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader("[" + pullJSON(prNum) + "]"))}, nil
			})}}
			var m PullMetrics
			pulls, after, err := c.ListOpenPulls(WithPullMetrics(t.Context(), &m), "o", "r", trusted)
			if err == nil || pulls != nil || !reflect.DeepEqual(after, trusted) {
				t.Fatalf("overlap result pulls=%v after=%+v err=%v", pulls, after, err)
			}
			if m.Pages != 3 || m.Requests != 4 || m.FailedPage != 4 || m.OverlapPage != 3 || m.Failure != PullFailureOverlap {
				t.Fatalf("overlap metrics = %+v", m)
			}
			// Page 1: 0ms queue + 100ms HTTP; page 2: 900ms + 200ms; page 3: 800ms + 300ms; page 4: 700ms + 400ms.
			if m.FailedQueue != 700*time.Millisecond || m.FailedHTTP != 400*time.Millisecond ||
				m.Queue != 2400*time.Millisecond || m.HTTP != 1000*time.Millisecond {
				t.Fatalf("overlap durations = %+v", m)
			}
			if ReadErrorCode(err) != "overlapping_pages" {
				t.Fatalf("ReadErrorCode = %q, want overlapping_pages", ReadErrorCode(err))
			}
			if !strings.Contains(err.Error(), "overlapping pull pages 3 and 4") || !strings.Contains(err.Error(), "page 4") {
				t.Fatalf("overlap message = %q", err.Error())
			}
		})
	})

	t.Run("diagnostics redact tokens and raw body", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !r.URL.Query().Has("page") {
				w.Header().Set("Link", `</repos/o/r/pulls?page=2>; rel="next"`)
				fmt.Fprint(w, "["+pullJSON(1)+"]")
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"message":"Authorization ghp_secret_490","private":"raw-body-secret-490"}`)
		}))
		defer srv.Close()
		c := testClient(srv)
		c.Token = "ghp_secret_490"
		var m PullMetrics
		_, _, err := c.ListOpenPulls(WithPullMetrics(t.Context(), &m), "o", "r", PullsCache{})
		pageErr, ok := PullPageErrorOf(err)
		if !ok || m.FailedPage != 2 || m.Pages != 1 || m.Failure != PullFailureServer || ReadErrorCode(err) != "http_503" {
			t.Fatalf("server failure m=%+v pageErr=%+v err=%v", m, pageErr, err)
		}
		combined := fmt.Sprintf("%v %+v %+v", err, pageErr, m)
		for _, marker := range []string{"ghp_secret_490", "Authorization", "raw-body-secret-490"} {
			if strings.Contains(combined, marker) {
				t.Fatalf("diagnostic leaked %q: %s", marker, combined)
			}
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
