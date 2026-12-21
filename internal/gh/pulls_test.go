package gh

import (
	"context"
	"errors"
	"io"
	"net/http"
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
