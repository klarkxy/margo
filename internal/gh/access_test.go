package gh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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
			status := client.NewAccessCheck(ctx).Repo(ctx, "o", "r", time.Now())
			if status.WriteReview != AccessUndetermined || status.Blocked || status.InviteURL != "" {
				t.Fatalf("ambiguous outcome was treated as confirmed: %+v", status)
			}
		})
	}
}
