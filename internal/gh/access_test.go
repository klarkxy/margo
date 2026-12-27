package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRepoAccessDoesNotInferLossOrInvitationsFromAmbiguousFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		body string
	}{
		{name: "forbidden", code: 403},
		{name: "not found", code: 404},
		{name: "rate limited", code: 429},
		{name: "network disconnect"},
		{name: "GraphQL partial error", code: 200, body: `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":null}},"errors":[{"message":"rate limit"}]}`},
		{name: "private repository with null permission", code: 200, body: `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":null,"pullRequests":{"totalCount":0}}}}`},
		{name: "public read without affiliation evidence", code: 200, body: `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"viewerPermission":"READ","pullRequests":{"totalCount":0}}}}`},
		{name: "public read without collaborator role", code: 200, body: `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"viewerPermission":null,"pullRequests":{"totalCount":0}}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/graphql":
					if tc.code == 0 {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.Close()
						return
					}
					w.WriteHeader(tc.code)
					fmt.Fprint(w, tc.body)
				case "/user/repository_invitations":
					fmt.Fprint(w, `[{"repository":{"full_name":"o/other"}}]`)
				case "/user/repos":
					fmt.Fprint(w, `[]`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, Token: "token", HTTP: server.Client(), User: "reviewer"}
			ctx := context.Background()
			status := client.NewAccessCheck(ctx).Repo(ctx, "o", "r", time.Now(), true)
			if status.WriteReview != AccessUndetermined || status.Blocked || status.InviteURL != "" {
				t.Fatalf("ambiguous outcome was treated as confirmed: %+v", status)
			}
		})
	}
}

func TestAccessInvitationCacheOnlyKeepsCompleteSuccessfulResults(t *testing.T) {
	const invitePath = "/user/repository_invitations"
	for _, tc := range []struct {
		name, body string
		want       AccessState
	}{
		{"valid invite beside incomplete entry", `[{"repository":null},{"repository":{"full_name":"o/r","private":true}}]`, AccessPending},
		{"empty list", `[]`, AccessUndetermined},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var firstPages atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case invitePath:
					if r.URL.Query().Get("page") == "2" {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
						return
					}
					if firstPages.Add(1) == 1 {
						w.Header().Set("Link", "<"+invitePath+"?page=2>; rel=\"next\"")
						fmt.Fprint(w, `[{"repository":{"full_name":"o/partial","private":true}}]`)
						return
					}
					fmt.Fprint(w, tc.body)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, HTTP: server.Client()}
			check := client.NewAccessCheck(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			check.Repo(ctx, "o", "canceled", time.Now(), true)
			if status := check.Repo(t.Context(), "o", "partial", time.Now(), true); status.WriteReview != AccessUndetermined {
				t.Fatalf("failed pagination confirmed an invitation: %+v", status)
			}
			for range 2 {
				if status := check.Repo(t.Context(), "o", "r", time.Now(), true); status.WriteReview != tc.want {
					t.Fatalf("got %s, want %s", status.WriteReview, tc.want)
				}
			}
			if n := firstPages.Load(); n != 2 {
				t.Fatalf("invite list fetched %d times, want 2", n)
			}
		})
	}
}

func TestRepositoryNotFoundAccessEvidence(t *testing.T) {
	const missing = `{"type":"NOT_FOUND","path":["repository"]}`
	for _, tc := range []struct {
		name, login, failures, invites string
		confirm                        bool
		want                           AccessState
	}{
		{"configured or private", "reviewer", missing, "[]", true, AccessNoAccess},
		{"discovered public", "reviewer", missing, "[]", false, AccessUndetermined},
		{"different identity", "other", missing, "[]", true, AccessUndetermined},
		{"mixed errors", "reviewer", missing + `,{"type":"FORBIDDEN","path":["repository"]}`, "[]", true, AccessUndetermined},
		{"nested field error", "reviewer", `{"type":"NOT_FOUND","path":["repository","pullRequests",0]}`, "[]", true, AccessUndetermined},
		{"pending invitation", "reviewer", missing, `[{"repository":{"full_name":"o/r","private":true}}]`, true, AccessPending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/graphql":
					fmt.Fprintf(w, `{"data":{"viewer":{"login":%q},"repository":null},"errors":[%s]}`, tc.login, tc.failures)
				case "/user/repository_invitations":
					fmt.Fprint(w, tc.invites)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, HTTP: server.Client()}
			got := client.NewAccessCheck(t.Context()).Repo(t.Context(), "o", "r", time.Now(), tc.confirm)
			read := AccessUndetermined
			if tc.want == AccessNoAccess {
				read = AccessNoAccess
			}
			if got.ReadPulls != read || got.WriteReview != tc.want || got.Blocked != (tc.want != AccessUndetermined) {
				t.Fatalf("unexpected access status: %+v", got)
			}
		})
	}
}

func TestInvitationEndpointFailureRetryPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		calls      int32
	}{
		{"forbidden", 403, "", 1},
		{"not found", 404, "", 1},
		{"rate-limited forbidden", 403, "1", 2},
		{"too many requests", 429, "", 2},
		{"unavailable", 503, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					fmt.Fprint(w, `{"login":"reviewer"}`)
				case "/user/repository_invitations":
					calls.Add(1)
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client := &Client{BaseURL: server.URL, HTTP: server.Client()}
			check := client.NewAccessCheck(t.Context())
			for _, repo := range []string{"one", "two"} {
				if got := check.Repo(t.Context(), "o", repo, time.Now(), true); got.WriteReview != AccessUndetermined || got.Blocked {
					t.Fatalf("unexpected status for unavailable invite endpoint: %+v", got)
				}
			}
			if got := calls.Load(); got != tc.calls {
				t.Fatalf("invite endpoint called %d times, want %d", got, tc.calls)
			}
		})
	}
}

func TestBoundInvitationRefusesChangedCredential(t *testing.T) {
	var patches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patches.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		fmt.Fprint(w, `[{"id":12,"repository":{"full_name":"o/r"}}]`)
	}))
	defer server.Close()
	c := &Client{BaseURL: server.URL, HTTP: server.Client(), Token: "first"}
	ctx := c.BindWrite(t.Context())
	// A default client can rotate after identity verification but before the
	// lookup starts. The lookup's own token check cannot detect that interval.
	c.setToken("second")
	if _, err := c.AcceptRepositoryInvitation(ctx, "o/r"); err == nil || patches.Load() != 0 {
		t.Fatalf("credential change allowed PATCH: err=%v writes=%d", err, patches.Load())
	}
}

func TestAcceptRepositoryInvitation(t *testing.T) {
	var patched atomic.Int32
	var listCalls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user/repository_invitations" && r.URL.Query().Get("page") == "":
			listCalls.Add(1)
			w.Header().Set("Link", fmt.Sprintf(`<%s/user/repository_invitations?per_page=100&page=2>; rel="next"`, server.URL))
			fmt.Fprint(w, `[{"id":11,"repository":{"full_name":"other/repo","private":true},"html_url":"https://github.com/other/repo/invitations"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/user/repository_invitations" && r.URL.Query().Get("page") == "2":
			listCalls.Add(1)
			fmt.Fprint(w, `[{"id":42,"repository":{"full_name":"Klarkxy/Novel-Net","private":true},"html_url":"https://github.com/Klarkxy/Novel-Net/invitations"}]`)
		case r.Method == http.MethodPatch && r.URL.Path == "/user/repository_invitations/42":
			patched.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL, HTTP: server.Client()}
	accepted, err := client.AcceptRepositoryInvitation(t.Context(), "klarkxy/novel-net")
	if err != nil {
		t.Fatalf("AcceptRepositoryInvitation: %v", err)
	}
	if accepted != "Klarkxy/Novel-Net" || patched.Load() != 1 || listCalls.Load() != 2 {
		t.Fatalf("got accepted=%q patched=%d listCalls=%d", accepted, patched.Load(), listCalls.Load())
	}

	if _, err := client.AcceptRepositoryInvitation(t.Context(), "klarkxy/missing"); !errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("missing repo err = %v, want ErrInvitationNotFound", err)
	}
	if _, err := client.AcceptRepositoryInvitation(t.Context(), "not-a-repo"); err == nil {
		t.Fatal("expected error for invalid repo name")
	}

	nullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `null`)
	}))
	defer nullSrv.Close()
	nullClient := &Client{BaseURL: nullSrv.URL, HTTP: nullSrv.Client()}
	if _, err := nullClient.AcceptRepositoryInvitation(t.Context(), "klarkxy/novel-net"); err == nil || errors.Is(err, ErrInvitationNotFound) {
		t.Fatalf("null payload err = %v, want decode error (not ErrInvitationNotFound)", err)
	}
}
