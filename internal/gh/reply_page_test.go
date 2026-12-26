package gh

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const replyQuery = "since=2026-01-01T00%3A00%3A00Z&sort=updated&direction=asc&per_page=100"
const replyNext = "/repos/o/r/pulls/comments?" + replyQuery + "&page=2"
const replyRow = `{"id":42,"pull_request_review_id":12,"in_reply_to_id":10,"user":{"id":6,"login":"alice"},"body":"reply","path":"main.go","line":7,"created_at":"2026-01-02T00:00:00Z","updated_at":"2026-01-03T00:00:00Z","pull_request_url":"https://api.github.com/repos/o/r/pulls/9"}`

func TestReplyPage(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Path != "/repos/o/r/pulls/comments" || q.Get("since") != "2026-01-01T00:00:00Z" || q.Get("sort") != "updated" || q.Get("direction") != "asc" || q.Get("per_page") != "100" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if q.Get("page") == "2" {
			if r.Header.Get("If-None-Match") != `"two"` {
				t.Error("missing page validator")
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if q.Has("page") || r.Header.Get("If-None-Match") != "" {
			t.Error("unexpected first page or validator")
		}
		w.Header().Set("Link", `<https://api.github.com`+replyNext+`>; rel="next", <https://api.github.com`+replyNext+`>; rel="last"`)
		w.Header().Set("ETag", `"one"`)
		fmt.Fprint(w, "["+replyRow+"]")
	}))
	defer server.Close()
	c := realHostTestClient(t, server)
	page, err := c.ReplyPage(t.Context(), "o/r", since, "", "")
	if err != nil || page.Next != "https://api.github.com"+replyNext || page.ETag != `"one"` || page.NotModified || len(page.Comments) != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	want := ReplyComment{PullComment: PullComment{ID: 42, ReviewID: 12, InReplyToID: 10, AuthorID: 6, Author: "alice", Body: "reply", Path: "main.go", Line: 7, CreatedAt: since.Add(24 * time.Hour)}, UpdatedAt: since.Add(48 * time.Hour), Number: 9}
	b, err := json.Marshal(page.Comments[0])
	if err != nil {
		t.Fatal(err)
	}
	var restored ReplyComment
	if err := json.Unmarshal(b, &restored); err != nil || restored != want {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
	second, err := c.ReplyPage(t.Context(), "o/r", since, page.Next, `"two"`)
	if err != nil || !second.NotModified || second.ETag != `"two"` || len(second.Comments) != 0 {
		t.Fatalf("second=%+v err=%v", second, err)
	}
}

func TestReplyPageChecksContinuationOnNotModified(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, next := range []string{replyNext, strings.Replace(replyNext, "page=2", "page=3", 1)} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "<https://api.github.com"+next+`>; rel="next"`)
			w.WriteHeader(http.StatusNotModified)
		}))
		c := realHostTestClient(t, server)
		page, err := c.ReplyPage(t.Context(), "o/r", since, "", `"validator"`)
		server.Close()
		if next == replyNext {
			if err != nil || !page.NotModified || page.Next != "https://api.github.com"+replyNext {
				t.Errorf("lost explicit continuation: %+v %v", page, err)
			}
		} else if !errors.Is(err, errReplyLink) {
			t.Errorf("accepted skipped page: %+v %v", page, err)
		}
	}
}

func TestReplyPageRejectsInvalidData(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ body, link string }{
		{"null", ""}, {"[null]", ""}, {"[", ""}, {"[" + replyRow + ",{}]", ""},
		{"[" + strings.Replace(replyRow, "pulls/9", "pulls/0", 1) + "]", ""},
		{"[" + strings.Replace(replyRow, "updated_at", "missing", 1) + "]", ""},
		{"[" + replyRow + "]", `<>; rel="next"`},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.link != "" {
				w.Header().Set("Link", tc.link)
			}
			fmt.Fprint(w, tc.body)
		}))
		page, err := realHostTestClient(t, s).ReplyPage(t.Context(), "o/r", since, "", "")
		s.Close()
		if err == nil || !reflect.DeepEqual(page, ReplyPage{}) {
			t.Fatalf("accepted %+v: %+v", tc, page)
		}
		want := "invalid_reply_page"
		if tc.link != "" {
			want = "invalid_reply_link"
		}
		if got := ReadErrorCode(err); got != want {
			t.Fatalf("reply diagnostic %q, want %q", got, want)
		}
	}
}

func TestReplyPageUsesNumericLinkOnlyForPagination(t *testing.T) {
	// GitHub returns a /repositories/{id}/... Link even for a named request.
	// Only its page number is useful. Keep every request on the original repo.
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const alias = "https://api.github.com/repositories/12345/pulls/comments?" + replyQuery + "&page=2"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/repos/o/r/pulls/comments" || r.Method != "GET" {
			t.Errorf("unexpected destination: %s %s", r.Method, r.URL)
		}
		if n == 1 {
			w.Header().Set("Link", "<"+alias+`>; rel="next", <`+alias+`>; rel="last"`)
			fmt.Fprint(w, "["+replyRow+"]")
			return
		}
		if r.URL.Query().Get("page") != "2" || r.URL.Query().Get("per_page") != "100" {
			t.Errorf("unexpected continuation: %s", r.URL)
		}
		fmt.Fprint(w, "[]")
	}))
	defer server.Close()
	client := realHostTestClient(t, server)
	page, err := client.ReplyPage(t.Context(), "o/r", since, "", "")
	if err != nil || page.Next != "https://api.github.com"+replyNext || len(page.Comments) != 1 {
		t.Fatalf("first page=%+v err=%v", page, err)
	}
	last, err := client.ReplyPage(t.Context(), "o/r", since, page.Next, "")
	if err != nil || last.Next != "" || len(last.Comments) != 0 {
		t.Fatalf("last page=%+v err=%v", last, err)
	}
	if _, err := client.ReplyPage(t.Context(), "o/r", since, alias, ""); err == nil || calls.Load() != 2 {
		t.Fatal("caller-supplied numeric repo was followed")
	}
}

func TestReplyPageRejectsInvalidNumericLinks(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const alias = "https://api.github.com/repositories/123/pulls/comments?" + replyQuery + "&page=2"
	for _, bad := range []string{
		strings.Replace(alias, "123/", "0/", 1),
		strings.Replace(alias, "123/", "00123/", 1),
		strings.Replace(alias, "123/", "-1/", 1),
		strings.Replace(alias, "123/", "123/other/", 1),
		strings.Replace(alias, "123/", "123%2F/", 1),
		strings.Replace(alias, "github.com", "example.invalid", 1),
		strings.Replace(alias, "api.github.com", "user@api.github.com", 1),
		strings.Replace(alias, "asc", "desc", 1),
		strings.Replace(alias, "page=100", "page=25", 1),
		strings.Replace(alias, "page=2", "page=3", 1),
		alias + "&page=2", alias + "#part",
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Link", "<"+bad+`>; rel="next"`)
			fmt.Fprint(w, "["+replyRow+"]")
		}))
		page, err := realHostTestClient(t, s).ReplyPage(t.Context(), "o/r", since, "", "")
		s.Close()
		if err == nil || page.Next != "" {
			t.Errorf("accepted %q: %+v", bad, page)
		}
	}
}

func TestReplyPageRejectsChangedScope(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, next := range []string{"https://example.invalid" + replyNext, strings.Replace(replyNext, "o/r", "o/x", 1), strings.Replace(replyNext, "asc", "desc", 1), strings.Replace(replyNext, "2026", "2025", 1), replyNext + "&page=3", replyNext + "&extra=1", strings.Replace(replyNext, "page=2", "page=1", 1)} {
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Link", "<"+next+`>; rel="next"`)
			fmt.Fprint(w, "["+replyRow+"]")
		}))
		c := realHostTestClient(t, s)
		_, linkErr := c.ReplyPage(t.Context(), "o/r", since, "", "")
		_, resumeErr := c.ReplyPage(t.Context(), "o/r", since, next, "")
		s.Close()
		if ReadErrorCode(linkErr) != "invalid_reply_link" || ReadErrorCode(resumeErr) != "invalid_reply_link" || calls.Load() != 1 {
			t.Fatalf("next=%s link=%v resume=%v calls=%d", next, linkErr, resumeErr, calls.Load())
		}
	}
}

func TestReplyPageSharesReadLimits(t *testing.T) {
	var calls atomic.Int32
	var now func() time.Time
	a, b, _ := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("X-RateLimit-Remaining", "10")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(now().Unix()+20, 10))
		fmt.Fprint(w, "[]")
	})
	now = a.Scheduler.now
	ctx := WithReadLimits(t.Context(), time.Second, now)
	if err := a.do(ctx, "GET", "/user", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err := b.ReplyPage(ctx, "o/r", now(), "", "")
	f, _ := ReadFailureOf(err)
	if f.Kind != ReadRateLimit || !f.RetryAt.Equal(now().Add(20*time.Second)) || calls.Load() != 1 {
		t.Fatalf("failure=%+v err=%v requests=%d", f, err, calls.Load())
	}
}

func TestReplyPageRateRecovery(t *testing.T) {
	var requests atomic.Int32
	a, b, advance := pacedServer(t, func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(429)
			return
		}
		fmt.Fprint(w, "[]")
	})
	since := a.Scheduler.now()
	ctx := WithReadLimits(t.Context(), time.Second, a.Scheduler.now)
	_, err := a.ReplyPage(ctx, "o/r", since, "", "")
	if f, ok := ReadFailureOf(err); !ok || f.Kind != ReadRateLimit || f.Operation != "list_review_comments" {
		t.Fatal(err, f)
	}
	advance(299 * time.Second)
	if _, err = b.ReplyPage(ctx, "o/s", since, "", ""); err == nil || requests.Load() != 1 {
		t.Fatal(err, requests.Load())
	}
	advance(time.Second)
	if _, err = a.ReplyPage(ctx, "o/r", since, "", ""); err != nil || requests.Load() != 2 {
		t.Fatal(err, requests.Load())
	}
}

func TestReplyIdentityClock(t *testing.T) {
	date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Date", date.Format(http.TimeFormat))
		fmt.Fprint(w, `{"id":9,"login":"me"}`)
	}))
	defer s.Close()
	c := testClient(s)
	if _, err := c.CurrentIdentity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.ViewerID("me") != 9 || c.ViewerTime("me").Before(date) || !c.ViewerTime("other").IsZero() {
		t.Fatal("invalid identity clock")
	}
	c.setToken("another-test-credential")
	if c.ViewerID("me") != 0 || !c.ViewerTime("me").IsZero() {
		t.Fatal("identity leaked across account switch")
	}
}

func TestReplyPageAdaptivePerPageFallback(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("page1_fallback_drops_etag_and_preserves_next_link", func(t *testing.T) {
		var seen []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			seen = append(seen, fmt.Sprintf("pp=%s,p=%s,inm=%s", q.Get("per_page"), q.Get("page"), r.Header.Get("If-None-Match")))
			if q.Get("per_page") == "100" {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			nextQ := "since=2026-01-01T00%3A00%3A00Z&sort=updated&direction=asc&per_page=" + q.Get("per_page") + "&page=2"
			w.Header().Set("Link", `<https://api.github.com/repos/o/r/pulls/comments?`+nextQ+`>; rel="next"`)
			w.Header().Set("ETag", `"fallback-etag"`)
			fmt.Fprint(w, "["+replyRow+"]")
		}))
		defer server.Close()
		c := realHostTestClient(t, server)
		page, err := c.ReplyPage(t.Context(), "o/r", since, "", `"stale-100"`)
		if err != nil {
			t.Fatalf("ReplyPage failed: %v", err)
		}
		if len(page.Comments) != 1 || page.ETag != "" || !strings.Contains(page.Next, "per_page=25&page=2") {
			t.Fatalf("unexpected page: %+v", page)
		}
		if len(seen) != 2 || seen[0] != `pp=100,p=,inm="stale-100"` || seen[1] != "pp=25,p=,inm=" {
			t.Fatalf("seen requests = %v", seen)
		}
	})

	t.Run("page2_preserves_offset_alignment_across_stepdown", func(t *testing.T) {
		var seen []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			seen = append(seen, q.Get("per_page")+":"+q.Get("page"))
			if q.Get("per_page") != "5" {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			p, _ := strconv.Atoi(q.Get("page"))
			nextQ := fmt.Sprintf("since=2026-01-01T00%%3A00%%3A00Z&sort=updated&direction=asc&per_page=5&page=%d", p+1)
			w.Header().Set("Link", `<https://api.github.com/repos/o/r/pulls/comments?`+nextQ+`>; rel="next"`)
			fmt.Fprint(w, "["+replyRow+"]")
		}))
		defer server.Close()
		c := realHostTestClient(t, server)
		// Starting at per_page=100, page=2 (offset 100):
		// 100:2 -> 25:5 (offset 100) -> 10:11 (offset 100) -> 5:21 (offset 100) -> next 5:22
		page, err := c.ReplyPage(t.Context(), "o/r", since, "https://api.github.com"+replyNext, "")
		if err != nil {
			t.Fatalf("ReplyPage failed: %v", err)
		}
		if !strings.Contains(page.Next, "per_page=5&page=22") {
			t.Fatalf("page.Next = %q, want per_page=5&page=22", page.Next)
		}
		want := []string{"100:2", "25:5", "10:11", "5:21"}
		if !reflect.DeepEqual(seen, want) {
			t.Fatalf("seen = %v, want %v", seen, want)
		}

		// Starting at per_page=25, page=2 (offset 25):
		// 25 is not divisible by 10, so must skip 10 and step straight to 5:6 (offset 25).
		seen = nil
		next25 := "https://api.github.com/repos/o/r/pulls/comments?since=2026-01-01T00%3A00%3A00Z&sort=updated&direction=asc&per_page=25&page=2"
		page2, err := c.ReplyPage(t.Context(), "o/r", since, next25, "")
		if err != nil {
			t.Fatalf("ReplyPage from 25:2 failed: %v", err)
		}
		if !strings.Contains(page2.Next, "per_page=5&page=7") {
			t.Fatalf("page2.Next = %q, want per_page=5&page=7", page2.Next)
		}
		if !reflect.DeepEqual(seen, []string{"25:2", "5:6"}) {
			t.Fatalf("seen from 25:2 = %v, want [25:2 5:6]", seen)
		}
	})

	t.Run("rejects_unallowed_per_page_and_returns_ErrResponseTooLarge_when_exhausted", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
		}))
		defer server.Close()
		c := realHostTestClient(t, server)
		badNext := "https://api.github.com/repos/o/r/pulls/comments?since=2026-01-01T00%3A00%3A00Z&sort=updated&direction=asc&per_page=50&page=2"
		if _, err := c.ReplyPage(t.Context(), "o/r", since, badNext, ""); err == nil {
			t.Fatal("expected unallowed per_page=50 to be rejected")
		}
		_, err := c.ReplyPage(t.Context(), "o/r", since, "", "")
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge when exhausted, got %v", err)
		}
	})
}
