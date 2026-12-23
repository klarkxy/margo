package gh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(server *httptest.Server) *Client {
	return &Client{BaseURL: server.URL, HTTP: server.Client()}
}

type rewriteHostTransport struct {
	target *url.URL
}

func (t rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = t.target.Scheme
	req.URL.Host = t.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func realHostTestClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &Client{BaseURL: "https://api.github.com", HTTP: &http.Client{Transport: rewriteHostTransport{target: target}}}
}

func TestAPIErrorMetadata(t *testing.T) {
	reset := time.Unix(1735689600, 0)
	tests := []struct {
		name      string
		status    int
		headers   map[string]string
		message   string
		wantTrans bool
		wantRate  bool
		wantRetry time.Duration
		wantReset bool
	}{
		{name: "server error", status: 500, wantTrans: true},
		{name: "too many requests", status: 429, headers: map[string]string{"Retry-After": "7"}, wantTrans: true, wantRate: true, wantRetry: 7 * time.Second},
		{name: "primary rate limit", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1735689600"}, wantTrans: true, wantRate: true, wantReset: true},
		{name: "secondary forbidden without retry hint has no quota reset", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "42", "X-RateLimit-Reset": "1735689600"}, message: "You have exceeded a secondary RATE LIMIT", wantTrans: true, wantRate: true},
		{name: "secondary too many requests", status: 429, headers: map[string]string{"X-RateLimit-Remaining": "42", "X-RateLimit-Reset": "1735689600"}, wantTrans: true, wantRate: true},
		{name: "secondary retry-after", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "42", "X-RateLimit-Reset": "1735689600", "Retry-After": "7"}, wantTrans: true, wantRate: true, wantRetry: 7 * time.Second},
		{name: "unrelated forbidden", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "42", "X-RateLimit-Reset": "1735689600"}},
		{name: "secondary rate limit without headers", status: 403, message: "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.", wantTrans: true, wantRate: true},
		{name: "abuse detection with quota remaining", status: 403, headers: map[string]string{"X-RateLimit-Remaining": "4999"}, message: "You have triggered an abuse detection mechanism. Please wait a few minutes before you try again.", wantTrans: true, wantRate: true},
		{name: "primary rate limit message without headers", status: 403, message: "API rate limit exceeded", wantTrans: true, wantRate: true},
		{name: "missing permissions", status: 403, message: "Resource not accessible by integration"},
		{name: "not found", status: 404},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			message := tc.message
			if message == "" {
				message = "broken"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"message":%q}`, message)
			}))
			defer server.Close()
			err := testClient(server).do(context.Background(), http.MethodGet, "/x", nil, nil)
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("error %T %v", err, err)
			}
			if apiErr.Method != http.MethodGet || apiErr.Path != "/x" || apiErr.Status != tc.status || apiErr.Message != message {
				t.Fatalf("bad APIError %#v", apiErr)
			}
			if apiErr.Error() != fmt.Sprintf("GitHub GET /x: HTTP %d: %s", tc.status, message) {
				t.Fatalf("error text %q", apiErr.Error())
			}
			if apiErr.Transient() != tc.wantTrans || apiErr.RateLimited != tc.wantRate || apiErr.RetryAfter != tc.wantRetry {
				t.Fatalf("bad transient metadata %#v", apiErr)
			}
			if tc.wantReset && !apiErr.ResetAt.Equal(reset) || !tc.wantReset && !apiErr.ResetAt.IsZero() {
				t.Fatalf("reset %s", apiErr.ResetAt)
			}
		})
	}
}

func TestCurrentIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprint(w, `{"login":"alice","id":12345}`)
	}))
	defer server.Close()
	user, err := testClient(server).CurrentIdentity(context.Background())
	if err != nil || user.ID != 12345 || user.Login != "alice" {
		t.Fatalf("identity %+v, %v", user, err)
	}
}

func TestRateLimitRecordsLastResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "42")
		w.Header().Set("X-RateLimit-Reset", "1735689600")
		fmt.Fprint(w, `{"login":"alice"}`)
	}))
	defer server.Close()
	client := testClient(server)
	if _, err := client.CurrentUser(context.Background()); err != nil {
		t.Fatal(err)
	}
	remaining, reset, ok := client.RateLimit()
	if !ok || remaining != 42 || !reset.Equal(time.Unix(1735689600, 0)) {
		t.Fatalf("rate limit %d %s %v", remaining, reset, ok)
	}
}

func TestTokenRefreshDoesNotReplayWrite(t *testing.T) {
	var calls atomic.Int32
	var authorizations []string
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		data, _ := io.ReadAll(r.Body)
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		bodies = append(bodies, string(data))
		if call == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"bad credentials"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer server.Close()
	client := testClient(server)
	client.Token = "old-token"
	client.TokenFunc = func(context.Context) (string, error) { return "new-token", nil }
	var out struct {
		OK bool `json:"ok"`
	}
	err := client.do(t.Context(), http.MethodPost, "/repos/o/r/thing", map[string]string{"body": "same"}, &out)
	var api *APIError
	if !errors.As(err, &api) || api.Status != 401 || calls.Load() != 1 {
		t.Fatalf("first write: calls=%d err=%v", calls.Load(), err)
	}
	if _, ok := ReadFailureOf(err); ok {
		t.Fatal("write reported as read failure")
	}
	if err := client.do(context.Background(), http.MethodPost, "/repos/o/r/thing", map[string]string{"body": "same"}, &out); err != nil {
		t.Fatal(err)
	}
	if !out.OK || calls.Load() != 2 {
		t.Fatalf("calls=%d out=%#v", calls.Load(), out)
	}
	if authorizations[0] != "Bearer old-token" || authorizations[1] != "Bearer new-token" {
		t.Fatalf("auth headers %v", authorizations)
	}
	if len(bodies) != 2 || bodies[0] == "" || bodies[0] != bodies[1] {
		t.Fatalf("bodies %q", bodies)
	}
}

func TestTokenRefreshSameTokenDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"message":"bad credentials"}`)
	}))
	defer server.Close()
	client := testClient(server)
	client.Token = "same-token"
	client.TokenFunc = func(context.Context) (string, error) { return "same-token", nil }
	err := client.do(context.Background(), http.MethodGet, "/x", nil, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 401 {
		t.Fatalf("error %T %v", err, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d", calls.Load())
	}
}

func TestE2ERepoWriteGuard(t *testing.T) {
	t.Setenv("MARGO_E2E_REPO", "o/allowed")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := realHostTestClient(t, server)
	err := client.do(context.Background(), http.MethodPost, "/repos/o/other/pulls/1/reviews", map[string]string{}, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing GitHub write to /repos/o/other/pulls/1/reviews") {
		t.Fatalf("guard error %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("server saw %d requests", calls.Load())
	}
	if err := client.do(context.Background(), http.MethodPost, "/repos/O/ALLOWED/pulls/1/reviews", map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.do(context.Background(), http.MethodGet, "/repos/o/other/pulls/1", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.do(context.Background(), http.MethodPost, "/graphql", map[string]string{"query": "query{viewer{login}}"}, nil); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("server saw %d requests", calls.Load())
	}
}

func pullJSON(number int) string {
	return fmt.Sprintf(`{"number":%d,"title":"pr%d","state":"open","html_url":"url","author_association":"MEMBER","draft":true,"updated_at":"2026-01-02T03:04:05Z","user":{"login":"alice"},"head":{"sha":"head"},"base":{"ref":"main","sha":"target"},"requested_reviewers":[{"login":"bob"},{"login":"carol"}]}`, number, number)
}

func TestListOpenPullsPaginationCacheAndFields(t *testing.T) {
	var server *httptest.Server
	var ifNone []string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls" {
			http.NotFound(w, r)
			return
		}
		ifNone = append(ifNone, r.Header.Get("If-None-Match"))
		page := r.URL.Query().Get("page")
		if page == "" {
			w.Header().Set("ETag", "e1")
			if r.Header.Get("If-None-Match") == "e1" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Link", `<`+server.URL+`/repos/o/r/pulls?state=open&per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[`+pullJSON(1)+`]`)
			return
		}
		w.Header().Set("ETag", "e2")
		if page == "2" && r.Header.Get("If-None-Match") == "e2" {
			w.Header().Set("ETag", "e2-new")
			fmt.Fprint(w, `[{"number":3,"title":"new","state":"open","user":{"login":"dave"},"head":{"sha":"h3"},"base":{"ref":"main"},"updated_at":"2026-01-03T00:00:00Z"}]`)
			return
		}
		fmt.Fprint(w, `[{"number":2,"title":"second","state":"open","user":{"login":"bob"},"head":{"sha":"h2"},"base":{"ref":"main"},"updated_at":"2026-01-02T00:00:00Z"}]`)
	}))
	defer server.Close()
	client := testClient(server)
	pulls, cache, err := client.ListOpenPulls(context.Background(), "o", "r", PullsCache{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pulls) != 2 || cache.Version != PullsCacheVersion || len(cache.Pages) != 2 || cache.Pages[0].ETag != "e1" || cache.Pages[1].ETag != "e2" {
		t.Fatalf("first result pulls=%#v cache=%#v", pulls, cache)
	}
	first := pulls[0]
	if first.Number != 1 || first.Author != "alice" || first.AuthorAssociation != "MEMBER" || !first.Draft || first.HeadSHA != "head" || first.BaseRef != "main" || first.BaseSHA != "target" || len(first.RequestedReviewers) != 2 || first.RequestedReviewers[1] != "carol" || first.UpdatedAt.IsZero() {
		t.Fatalf("bad pull mapping %#v", first)
	}
	pulls, cache2, err := client.ListOpenPulls(context.Background(), "o", "r", cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(pulls) != 2 || pulls[0].Number != 1 || pulls[1].Number != 3 {
		t.Fatalf("merged pulls %#v", pulls)
	}
	if cache2.Version != PullsCacheVersion || len(cache2.Pages) != 2 || cache2.Pages[1].ETag != "e2-new" {
		t.Fatalf("new cache %#v", cache2)
	}
	if len(ifNone) != 4 || ifNone[2] != "e1" || ifNone[3] != "e2" {
		t.Fatalf("if-none-match %v", ifNone)
	}
}

func TestListOpenPullsRejectsForeignNextHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<http://example.com/repos/o/r/pulls?page=2>; rel="next"`)
		fmt.Fprint(w, `[]`)
	}))
	defer server.Close()
	_, _, err := testClient(server).ListOpenPulls(context.Background(), "o", "r", PullsCache{})
	if err == nil || !strings.Contains(err.Error(), "different host") {
		t.Fatalf("error %v", err)
	}
}

func TestListReviewsAcceptsNullCommitAndUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":7,"state":"PENDING","commit_id":null,"submitted_at":null,"user":null},
			{"id":8,"state":"COMMENTED","commit_id":"abc","user":{"login":"reviewer"}}]`)
	}))
	defer server.Close()
	reviews, err := testClient(server).ListReviews(context.Background(), "o", "r", 7)
	if err != nil || len(reviews) != 2 || reviews[0].ID != 7 || reviews[0].CommitID != "" || reviews[0].User.Login != "" ||
		reviews[1].ID != 8 || reviews[1].CommitID != "abc" || reviews[1].User.Login != "reviewer" {
		t.Fatalf("reviews with nullable fields: %#v, %v", reviews, err)
	}
}

func TestListReviewsWithLargeBodies(t *testing.T) {
	const total = 40
	body := strings.Repeat("\\", 65536)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		size, err := strconv.Atoi(query.Get("per_page"))
		if err != nil || size < 1 {
			http.Error(w, "invalid page size", http.StatusBadRequest)
			return
		}
		page, _ := strconv.Atoi(query.Get("page"))
		if page == 0 {
			page = 1
		}
		start := (page - 1) * size
		end := min(start+size, total)
		if end < total {
			w.Header().Set("Link", fmt.Sprintf("<%s?per_page=%d&page=%d>; rel=\"next\"", r.URL.Path, size, page+1))
		}
		var reviews []PullReview
		for i := start; i < end; i++ {
			reviews = append(reviews, PullReview{ID: int64(i + 1), Body: body})
		}
		_ = json.NewEncoder(w).Encode(reviews)
	}))
	defer server.Close()
	reviews, err := testClient(server).ListReviews(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(reviews) != total || reviews[total-1].ID != total || reviews[total-1].Body != body {
		t.Fatalf("incomplete review listing: got %d reviews", len(reviews))
	}
}

func TestPullCommentAPIs(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7/reviews/99/comments":
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"id":2,"in_reply_to_id":1,"body":"reply","path":"x.go","line":8,"created_at":"2026-01-02T03:04:05Z","user":{"login":"bob"}}]`)
				return
			}
			w.Header().Set("Link", `<`+server.URL+`/repos/o/r/pulls/7/reviews/99/comments?per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"id":1,"body":"first","path":"x.go","line":3,"created_at":"2026-01-02T03:04:05Z","user":{"login":"alice"}}]`)
		case "/repos/o/r/pulls/7/comments":
			fmt.Fprint(w, `[{"id":3,"body":"pull","path":"y.go","line":9,"created_at":"2026-01-02T03:04:05Z","user":{"login":"carol"}}]`)
		case "/repos/o/r/pulls/7/comments/3/replies":
			if r.Method != http.MethodPost {
				t.Errorf("method %s", r.Method)
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["body"] != "reply body" {
				t.Errorf("body %#v", body)
			}
			fmt.Fprint(w, `{"id":44}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testClient(server)
	comments, err := client.ListReviewComments(context.Background(), "o", "r", 7, 99)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 2 || comments[0].Author != "alice" || comments[1].InReplyToID != 1 || comments[1].Line != 8 {
		t.Fatalf("review comments %#v", comments)
	}
	comments, err = client.ListPullComments(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(comments) != 1 || comments[0].ID != 3 || comments[0].Path != "y.go" {
		t.Fatalf("pull comments %#v", comments)
	}
	id, err := client.ReplyToComment(context.Background(), "o", "r", 7, 3, "reply body")
	if err != nil || id != 44 {
		t.Fatalf("reply id=%d err=%v", id, err)
	}
}

func TestThreadResolutionPaginationAndErrors(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Query != reviewThreadsQuery || payload.Variables["owner"] != "o" || payload.Variables["name"] != "r" || payload.Variables["number"] != float64(7) {
			t.Errorf("bad graphql payload %#v", payload)
		}
		if _, ok := payload.Variables["after"]; !ok {
			t.Errorf("after variable missing")
		}
		if payload.Variables["after"] == "cursor1" {
			fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false,"endCursor":"cursor2"},"nodes":[{"isResolved":false,"comments":{"nodes":[{"databaseId":20}]}}]}}}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":"cursor1"},"nodes":[{"isResolved":true,"comments":{"nodes":[{"databaseId":10}]}}]}}}}}`)
	}))
	defer server.Close()
	got, err := testClient(server).ThreadResolution(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !got[10] || got[20] || calls.Load() != 2 {
		t.Fatalf("resolution %v calls=%d", got, calls.Load())
	}

	errServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errors":[{"message":"first graphql error"},{"message":"second"}]}`)
	}))
	defer errServer.Close()
	_, err = testClient(errServer).ThreadResolution(context.Background(), "o", "r", 7)
	if err == nil || !strings.Contains(err.Error(), "first graphql error") {
		t.Fatalf("graphql error %v", err)
	}
}

func TestListOpenPullsErrorReturnsInputCache(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"message":"broken"}`)
	}))
	defer server.Close()
	input := PullsCache{Version: 7, Pages: []PullsPage{{ETag: "old", Next: "next", Pulls: []Pull{{Number: 1, HeadSHA: "head"}}}}}
	pulls, cache, err := testClient(server).ListOpenPulls(context.Background(), "o", "r", input)
	if err == nil {
		t.Fatal("expected error")
	}
	if pulls != nil || !reflect.DeepEqual(cache, input) {
		t.Fatalf("pulls=%#v cache=%#v", pulls, cache)
	}
}

func TestListOpenPullsSkipsInvalidCachedPageETag(t *testing.T) {
	var ifNone string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ifNone = r.Header.Get("If-None-Match")
		fmt.Fprint(w, `[]`)
	}))
	defer server.Close()
	cache := PullsCache{Version: PullsCacheVersion, Pages: []PullsPage{{ETag: "bad", Pulls: []Pull{{Number: 1, HeadSHA: ""}}}}}
	_, _, err := testClient(server).ListOpenPulls(context.Background(), "o", "r", cache)
	if err != nil {
		t.Fatal(err)
	}
	if ifNone != "" {
		t.Fatalf("invalid cache sent etag %q", ifNone)
	}
}

func TestE2EGuardLoopbackBypassAndGraphQLMutationRefusal(t *testing.T) {
	t.Setenv("MARGO_E2E_REPO", "o/allowed")
	var loopbackCalls atomic.Int32
	loopback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loopbackCalls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer loopback.Close()
	if err := testClient(loopback).do(context.Background(), http.MethodPost, "/repos/o/other/pulls/1/reviews", map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if loopbackCalls.Load() != 1 {
		t.Fatalf("loopback calls %d", loopbackCalls.Load())
	}

	var realCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realCalls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := realHostTestClient(t, server)
	err := client.do(context.Background(), http.MethodPost, "/graphql", map[string]string{"query": "mutation{addComment}"}, nil)
	if err == nil || !strings.Contains(err.Error(), "refusing GitHub write to /graphql") {
		t.Fatalf("mutation error %v", err)
	}
	if realCalls.Load() != 0 {
		t.Fatalf("mutation reached server %d times", realCalls.Load())
	}
}

func TestThreadResolutionPaginationStall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":""},"nodes":[]}}}}}`)
	}))
	defer server.Close()
	_, err := testClient(server).ThreadResolution(context.Background(), "o", "r", 7)
	if err == nil || !strings.Contains(err.Error(), "pagination did not advance") {
		t.Fatalf("error %v", err)
	}
}

func TestRateLimitIgnoresNonCoreResource(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("X-RateLimit-Remaining", "42")
			w.Header().Set("X-RateLimit-Reset", "1735689600")
		} else {
			w.Header().Set("X-RateLimit-Resource", "graphql")
			w.Header().Set("X-RateLimit-Remaining", "1")
			w.Header().Set("X-RateLimit-Reset", "1735689700")
		}
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := testClient(server)
	if err := client.do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := client.do(context.Background(), http.MethodGet, "/graphql", nil, nil); err != nil {
		t.Fatal(err)
	}
	remaining, reset, ok := client.RateLimit()
	if !ok || remaining != 42 || !reset.Equal(time.Unix(1735689600, 0)) {
		t.Fatalf("rate limit %d %s %v", remaining, reset, ok)
	}
}

func TestIsTransient(t *testing.T) {
	if IsTransient(nil) || IsTransient(context.Canceled) || IsTransient(context.DeadlineExceeded) {
		t.Fatal("nil/context errors must not be transient")
	}
	if !IsTransient(&APIError{Status: 500}) || IsTransient(&APIError{Status: 404}) {
		t.Fatal("APIError classification wrong")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close()
	err := testClient(server).do(context.Background(), http.MethodGet, "/x", nil, nil)
	if err == nil || !IsTransient(err) {
		t.Fatalf("network error %v", err)
	}
}

func TestOversizedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, (4<<20)+1))
	}))
	defer server.Close()
	err := testClient(server).do(context.Background(), http.MethodGet, "/x", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "GitHub GET /x: response larger than 4 MiB") {
		t.Fatalf("error %v", err)
	}
}

func TestIsTransientClassification(t *testing.T) {
	if IsTransient(errors.New("plain")) {
		t.Fatal("plain error transient")
	}
	if !IsTransient(&net.OpError{Op: "dial", Err: errors.New("down")}) {
		t.Fatal("network error not transient")
	}
	if !IsTransient(fmt.Errorf("wrap: %w", &APIError{Status: 503})) {
		t.Fatal("wrapped 503 not transient")
	}
	if !IsTransient(fmt.Errorf("wrap: %w", io.ErrUnexpectedEOF)) {
		t.Fatal("unexpected EOF not transient")
	}
	if IsTransient(fmt.Errorf("wrap: %w", &APIError{Status: 404})) {
		t.Fatal("404 transient")
	}
}

func TestLabelMethodsAndPagination(t *testing.T) {
	var server *httptest.Server
	var added []string
	var removedEscapedPath string
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels" && r.URL.Query().Get("page") == "":
			w.Header().Set("Link", `<`+server.URL+`/repos/o/r/labels?per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"name":"review/approved"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/labels" && r.URL.Query().Get("page") == "2":
			fmt.Fprint(w, `[{"name":"review/changes-requested"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/issues/7/labels":
			fmt.Fprint(w, `[{"name":"review/re-review"}]`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/labels":
			var payload struct {
				Labels []string `json:"labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode add labels: %v", err)
			}
			added = payload.Labels
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/7/labels/"):
			removedEscapedPath = r.URL.EscapedPath()
			fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testClient(server)
	repoLabels, err := client.ListRepoLabels(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(repoLabels, ",") != "review/approved,review/changes-requested" {
		t.Fatalf("repo labels %v", repoLabels)
	}
	issueLabels, err := client.ListIssueLabels(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(issueLabels, ",") != "review/re-review" {
		t.Fatalf("issue labels %v", issueLabels)
	}
	if err := client.AddIssueLabels(context.Background(), "o", "r", 7, []string{"review/approved", "reviewed-by/other"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(added, ",") != "review/approved,reviewed-by/other" {
		t.Fatalf("added %v", added)
	}
	if err := client.RemoveIssueLabel(context.Background(), "o", "r", 7, "review/approved"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(removedEscapedPath, "review%2Fapproved") {
		t.Fatalf("remove path %q", removedEscapedPath)
	}
}

func TestE2ERepoWriteGuardRejectsLabelWrite(t *testing.T) {
	t.Setenv("MARGO_E2E_REPO", "o/allowed")
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := realHostTestClient(t, server)
	err := client.AddIssueLabels(context.Background(), "o", "other", 7, []string{"review/approved"})
	if err == nil || !strings.Contains(err.Error(), "refusing GitHub write to /repos/o/other/issues/7/labels") {
		t.Fatalf("add guard error %v", err)
	}
	err = client.RemoveIssueLabel(context.Background(), "o", "other", 7, "review/approved")
	if err == nil || !strings.Contains(err.Error(), "refusing GitHub write to /repos/o/other/issues/7/labels/") {
		t.Fatalf("remove guard error %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("server saw %d requests", calls.Load())
	}
}

func TestWriteIdentityGuard(t *testing.T) {
	var userCalls, writeCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user":
			userCalls.Add(1)
			fmt.Fprint(w, `{"login":"margorita114514"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/pulls/7/reviews":
			writeCalls.Add(1)
			fmt.Fprint(w, `{"id":1,"html_url":"u"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/x":
			fmt.Fprint(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := testClient(server)
	client.User = "MARGORITA114514"
	if err := client.do(context.Background(), http.MethodGet, "/x", nil, nil); err != nil {
		t.Fatal(err)
	}
	if userCalls.Load() != 0 {
		t.Fatalf("read verified identity")
	}
	for i := 0; i < 2; i++ {
		if _, err := client.CreateReview(context.Background(), "o", "r", 7, ReviewRequest{CommitID: "a", Body: "b"}); err != nil {
			t.Fatal(err)
		}
	}
	if userCalls.Load() != 1 || writeCalls.Load() != 2 {
		t.Fatalf("user=%d writes=%d", userCalls.Load(), writeCalls.Load())
	}
}

func TestWriteIdentityGuardMismatchRefusesWrite(t *testing.T) {
	var writeCalls, graphqlCalls, userCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			userCalls.Add(1)
			fmt.Fprint(w, `{"login":"klarkxy"}`)
			return
		}
		if r.URL.Path == "/graphql" {
			graphqlCalls.Add(1)
			fmt.Fprint(w, `{}`)
			return
		}
		writeCalls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	client := testClient(server)
	client.User = "margorita114514"
	if err := client.do(context.Background(), http.MethodPost, "/graphql", map[string]string{"query": "query { viewer { login } }"}, nil); err != nil {
		t.Fatal(err)
	}
	if graphqlCalls.Load() != 1 || userCalls.Load() != 0 {
		t.Fatalf("GraphQL read was blocked or verified: graphql=%d user=%d", graphqlCalls.Load(), userCalls.Load())
	}
	_, err := client.CreateReview(context.Background(), "o", "r", 7, ReviewRequest{CommitID: "a", Body: "b"})
	if err == nil || !strings.Contains(err.Error(), "refusing to write as the wrong account") {
		t.Fatalf("err %v", err)
	}
	if writeCalls.Load() != 0 {
		t.Fatalf("write reached server")
	}
}

func TestListOwnerReposPagination(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"someoneelse"}`)
		case "/users/o":
			fmt.Fprint(w, `{"type":"User"}`)
		case "/user/repos":
			fmt.Fprint(w, `[]`)
		case "/users/o/repos":
			if r.URL.Query().Get("type") != "owner" || r.URL.Query().Get("per_page") != "100" {
				t.Errorf("unexpected query %s", r.URL.RawQuery)
			}
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"name":"b","full_name":"o/b","private":true}]`)
				return
			}
			w.Header().Set("Link", `<`+server.URL+`/users/o/repos?type=owner&per_page=100&page=2>; rel="next"`)
			fmt.Fprint(w, `[{"name":"a","full_name":"o/a","fork":true}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	report := testClient(server).ListOwnerRepos(context.Background(), "o")
	repos, err := report.Repos, report.Err()
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 2 || repos[0].FullName != "o/a" || !repos[0].Fork || repos[1].FullName != "o/b" || !repos[1].Private {
		t.Fatalf("repos %#v", repos)
	}
}

func TestListOwnerReposEndpointSelection(t *testing.T) {
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/users/someorg":
			fmt.Fprint(w, `{"type":"Organization"}`)
		case r.URL.Path == "/users/other":
			fmt.Fprint(w, `{"type":"User"}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer server.Close()
	c := testClient(server)
	ctx := context.Background()

	contains := func(xs []string, want string) bool {
		for _, x := range xs {
			if x == want {
				return true
			}
		}
		return false
	}
	check := func(owner, wantPath string) {
		t.Helper()
		paths = nil
		c.InvalidateAffiliatedRepos()
		report := c.ListOwnerRepos(ctx, owner)
		authoritative, err := report.Complete(), report.Err()
		if err != nil {
			t.Fatal(err)
		}
		if !contains(paths, wantPath) {
			t.Errorf("%s: got %v, want %s among them", owner, paths, wantPath)
		}
		if !contains(paths, "/user/repos") {
			t.Errorf("%s: union listing must include /user/repos, got %v", owner, paths)
		}
		if !authoritative {
			t.Errorf("%s: union listing is always authoritative", owner)
		}
	}
	check("me", "/user/repos")
	check("someorg", "/orgs/someorg/repos")
	check("other", "/users/other/repos")
}

func TestListOwnerReposProbeFailureIsFatal(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"login":"me"}`)
			return
		}
		if r.URL.Path == "/users/flaky" {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `[]`)
	}))
	defer server.Close()
	c := testClient(server)
	if err := c.ListOwnerRepos(context.Background(), "flaky").Err(); err == nil {
		t.Fatal("probe failure must fail the listing instead of using the public endpoint")
	}
}

func TestVerifyIdentityUsesRefreshedTokenOnNextCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer new-token":
			fmt.Fprint(w, `{"login":"me"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"message":"bad credentials"}`)
		}
	}))
	defer server.Close()
	c := testClient(server)
	c.User = "me"
	c.Token = "old-token"
	c.TokenFunc = func(ctx context.Context) (string, error) { return "new-token", nil }
	if _, err := c.VerifyIdentity(t.Context()); err == nil {
		t.Fatal("expected initial 401")
	}
	login, err := c.VerifyIdentity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if login != "me" {
		t.Fatalf("login=%q", login)
	}
	c.identityMu.Lock()
	defer c.identityMu.Unlock()
	if !c.identityVerified || c.verifiedToken != "new-token" {
		t.Errorf("verified=%v token=%q, want bound to new-token", c.identityVerified, c.verifiedToken)
	}
}

func TestListOwnerReposRefusesRedirects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			fmt.Fprint(w, `{"login":"someoneelse"}`)
			return
		}
		http.Redirect(w, r, "/renamed-target", http.StatusMovedPermanently)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	c := &Client{BaseURL: "https://api.github.com", HTTP: &http.Client{
		Transport:     rewriteHostTransport{target: u},
		CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse },
	}}
	err := c.ListOwnerRepos(context.Background(), "oldname").Err()
	if err == nil {
		t.Fatal("redirected listing must fail, not silently produce an empty authoritative result")
	}
}

func TestAffiliatedCacheDiesWithTokenSwap(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user/repos" {
			calls++
		}
		fmt.Fprint(w, `[]`)
	}))
	defer server.Close()
	token := "token-a"
	c := testClient(server)
	c.TokenFunc = func(ctx context.Context) (string, error) { return token, nil }
	c.Token = token
	ctx := context.Background()
	if err := c.affiliatedRepos(ctx, "me").Err; err != nil {
		t.Fatal(err)
	}
	if err := c.affiliatedRepos(ctx, "me").Err; err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("cache hit expected, calls=%d", calls)
	}
	c.setToken("token-b")
	if err := c.affiliatedRepos(ctx, "me").Err; err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("token swap must invalidate the affiliated cache, calls=%d", calls)
	}
}

func TestErrResponseTooLargeAndReadErrorCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), (4<<20)+1))
	}))
	defer server.Close()
	err := testClient(server).do(context.Background(), http.MethodGet, "/huge", nil, nil)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
	if code := ReadErrorCode(err); code != "response_too_large" {
		t.Fatalf("ReadErrorCode = %q, want response_too_large", code)
	}
}

func TestListPullCommentsAdaptivePerPageFallback(t *testing.T) {
	t.Run("fallback_100_to_25_to_10_and_restart_cleanly", func(t *testing.T) {
		const total = 15
		var seenPerPages []int
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page == 0 {
				page = 1
			}
			if page == 1 {
				seenPerPages = append(seenPerPages, size)
			}
			// Simulate page 1 at 100 and 25 exceeding 4 MiB, succeeding at 10.
			if size > 10 {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			start := (page - 1) * size
			end := min(start+size, total)
			if end < total {
				w.Header().Set("Link", fmt.Sprintf("<%s%s?per_page=%d&page=%d>; rel=\"next\"", server.URL, r.URL.Path, size, page+1))
			}
			var items []map[string]any
			for i := start; i < end; i++ {
				items = append(items, map[string]any{
					"id":         i + 1,
					"body":       fmt.Sprintf("comment-%d", i+1),
					"path":       "a.go",
					"line":       i + 1,
					"created_at": "2026-01-01T00:00:00Z",
					"updated_at": "2026-01-01T00:00:00Z",
					"user":       map[string]any{"id": 1, "login": "alice"},
				})
			}
			_ = json.NewEncoder(w).Encode(items)
		}))
		defer server.Close()
		comments, err := testClient(server).ListPullComments(context.Background(), "o", "r", 7)
		if err != nil {
			t.Fatalf("ListPullComments failed: %v", err)
		}
		if len(comments) != total || comments[0].ID != 1 || comments[total-1].ID != total {
			t.Fatalf("got %d comments (first=%d last=%d), want %d", len(comments), comments[0].ID, comments[len(comments)-1].ID, total)
		}
		if len(seenPerPages) != 3 || seenPerPages[0] != 100 || seenPerPages[1] != 25 || seenPerPages[2] != 10 {
			t.Fatalf("seenPerPages = %v, want [100 25 10]", seenPerPages)
		}
	})

	t.Run("page2_overflow_restarts_at_page1_without_duplicates", func(t *testing.T) {
		const total = 110
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page == 0 {
				page = 1
			}
			if size == 100 && page == 2 {
				_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
				return
			}
			start := (page - 1) * size
			end := min(start+size, total)
			if end < total {
				w.Header().Set("Link", fmt.Sprintf("<%s%s?per_page=%d&page=%d>; rel=\"next\"", server.URL, r.URL.Path, size, page+1))
			}
			var items []map[string]any
			for i := start; i < end; i++ {
				items = append(items, map[string]any{
					"id":         i + 1,
					"body":       "ok",
					"path":       "a.go",
					"line":       1,
					"created_at": "2026-01-01T00:00:00Z",
					"updated_at": "2026-01-01T00:00:00Z",
					"user":       map[string]any{"id": 1, "login": "alice"},
				})
			}
			_ = json.NewEncoder(w).Encode(items)
		}))
		defer server.Close()
		comments, err := testClient(server).ListPullComments(context.Background(), "o", "r", 7)
		if err != nil {
			t.Fatalf("ListPullComments failed: %v", err)
		}
		if len(comments) != total {
			t.Fatalf("got %d comments, want %d", len(comments), total)
		}
		for i, c := range comments {
			if c.ID != int64(i+1) {
				t.Fatalf("comment[%d].ID = %d, want %d", i, c.ID, i+1)
			}
		}
	})

	t.Run("exhausts_all_sizes_returns_ErrResponseTooLarge", func(t *testing.T) {
		var seenPerPages []int
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			seenPerPages = append(seenPerPages, size)
			_, _ = w.Write(bytes.Repeat([]byte("x"), (4<<20)+1))
		}))
		defer server.Close()
		_, err := testClient(server).ListPullComments(context.Background(), "o", "r", 7)
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("expected ErrResponseTooLarge, got %v", err)
		}
		if len(seenPerPages) != 4 || seenPerPages[0] != 100 || seenPerPages[1] != 25 || seenPerPages[2] != 10 || seenPerPages[3] != 5 {
			t.Fatalf("seenPerPages = %v, want [100 25 10 5]", seenPerPages)
		}
	})
}

func TestListReviewsStartsAtPerPage100(t *testing.T) {
	var gotPerPage string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPerPage = r.URL.Query().Get("per_page")
		fmt.Fprint(w, `[{"id":1,"state":"COMMENTED","body":"ok"}]`)
	}))
	defer server.Close()
	reviews, err := testClient(server).ListReviews(context.Background(), "o", "r", 7)
	if err != nil || len(reviews) != 1 {
		t.Fatalf("reviews=%+v err=%v", reviews, err)
	}
	if gotPerPage != "100" {
		t.Fatalf("ListReviews per_page = %q, want 100", gotPerPage)
	}
}
