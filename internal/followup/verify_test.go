package followup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

func TestVerifyReply(t *testing.T) {
	for _, name := range []string{"open", "legacy CRLF", "account", "head", "root", "edit", "body", "quoted", "revoked", "resolved", "forbidden", "missing permission", "missing resolution", "missing thread", "partial", "stalled"} {
		t.Run(name, func(t *testing.T) {
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			q := Recheck{ID: 10, RootID: 9, PR: state.NewPRKey("o", "r", 7), Head: "abc", Triggers: []Trigger{
				{CommentID: 10, AuthorID: 2, Body: "/margo recheck", UpdatedAt: at},
				{CommentID: 11, AuthorID: 3, Body: "/margo recheck", UpdatedAt: at},
			}}
			if name == "edit" {
				q.Triggers[1].UpdatedAt = at.Add(-time.Second)
			}
			if name == "body" {
				q.Triggers[1].Body += "\nreason"
			}
			body := "/margo recheck"
			if name == "legacy CRLF" {
				body = "/margo recheck\r\nFixed the issue."
				q.Triggers[1].Body = body
			}
			if name == "quoted" {
				body = "> /margo recheck"
				q.Triggers[1].Body = body
			}
			identity := `{"login":"bot","id":1}`
			mux := http.NewServeMux()
			mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, identity) })
			mux.HandleFunc("GET /repos/o/r/pulls/7", func(w http.ResponseWriter, r *http.Request) {
				head := "abc"
				if name == "head" {
					head = "other"
				}
				fmt.Fprintf(w, `{"number":7,"state":"open","head":{"sha":%q},"base":{"repo":{"full_name":"o/r"}},"user":{"id":2,"login":"author"}}`, head)
			})
			mux.HandleFunc("GET /repos/o/r/pulls/7/comments", func(w http.ResponseWriter, r *http.Request) {
				owner := 1
				if name == "root" {
					owner = 4
				}
				fmt.Fprintf(w, `[{"id":9,"user":{"id":%d}},
				{"id":10,"in_reply_to_id":9,"user":{"id":2,"login":"author","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:00Z"},
				{"id":11,"in_reply_to_id":9,"user":{"id":3,"login":"maint","type":"User"},"body":%q,"updated_at":"2026-01-01T00:00:00Z"}]`, owner, body)
			})
			mux.HandleFunc("GET /repos/o/r/collaborators/maint/permission", func(w http.ResponseWriter, r *http.Request) {
				role := "maintain"
				if name == "revoked" {
					role = "read"
				}
				fmt.Fprintf(w, `{"role_name":%q,"user":{"id":3,"login":"maint"}}`, role)
			})
			mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Query     string
					Variables struct{ After string }
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || !strings.Contains(req.Query, "viewerCanReply") || strings.Contains(req.Query, "mutation") {
					t.Error("expected read-only permission query")
					return
				}
				if req.Variables.After == "" || name == "stalled" {
					fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":true,"endCursor":"next"},"nodes":[]}}}}}`)
					return
				}
				thread := map[string]any{"isResolved": name == "resolved", "viewerCanReply": name != "forbidden", "comments": map[string]any{"nodes": []map[string]int{{"databaseId": 9}}}}
				switch name {
				case "missing permission":
					delete(thread, "viewerCanReply")
				case "missing resolution":
					delete(thread, "isResolved")
				case "missing thread":
					delete(thread, "comments")
				}
				extra := ""
				if name == "partial" {
					extra = `"errors":[{"message":"partial"}],`
				}
				data, _ := json.Marshal(thread)
				fmt.Fprintf(w, `{%s"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[%s]}}}}}`, extra, data)
			})
			s := httptest.NewServer(mux)
			defer s.Close()
			c := &gh.Client{BaseURL: s.URL, Token: "test"}
			if _, err := c.CurrentIdentity(t.Context()); err != nil {
				t.Fatal(err)
			}
			if name == "account" {
				identity = `{"login":"bot","id":5}`
			}
			err := VerifyReply(t.Context(), c, "bot", 1, q)
			if (err == nil) != (name == "open" || name == "legacy CRLF") || errors.Is(err, ErrThreadClosed) != (name == "resolved") {
				t.Fatalf("VerifyReply returned %v", err)
			}
			if c.ViewerID("bot") != 1 {
				t.Fatal("cached identity changed")
			}
		})
	}
}

func TestVerifyReplyMemoizesCanRecheckPerCall(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := Recheck{
		ID: 10, RootID: 9, PR: state.NewPRKey("o", "r", 7), Head: "abc",
		Triggers: []Trigger{
			{CommentID: 10, AuthorID: 3, Body: "/margo recheck", UpdatedAt: at},
			{CommentID: 11, AuthorID: 3, Body: "/margo recheck", UpdatedAt: at.Add(time.Second)},
			{CommentID: 12, AuthorID: 3, Body: "/margo recheck", UpdatedAt: at.Add(2 * time.Second)},
			{CommentID: 13, AuthorID: 4, Body: "/margo recheck", UpdatedAt: at.Add(3 * time.Second)},
		},
	}

	var maintCalls, secondUserCalls int
	role := "maintain"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"login":"bot","id":1}`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/7", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}},"user":{"id":2,"login":"author"}}`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/7/comments", func(w http.ResponseWriter, r *http.Request) {
		// Triggers 10, 11, 12 share AuthorID=3 with mixed login casing ("maint" vs "Maint").
		// Trigger 13 is a distinct user (AuthorID=4, login="other").
		fmt.Fprint(w, `[
			{"id":9,"user":{"id":1}},
			{"id":10,"in_reply_to_id":9,"user":{"id":3,"login":"maint","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:00Z"},
			{"id":11,"in_reply_to_id":9,"user":{"id":3,"login":"Maint","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:01Z"},
			{"id":12,"in_reply_to_id":9,"user":{"id":3,"login":"maint","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:02Z"},
			{"id":13,"in_reply_to_id":9,"user":{"id":4,"login":"other","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:03Z"}
		]`)
	})
	mux.HandleFunc("GET /repos/o/r/collaborators/maint/permission", func(w http.ResponseWriter, r *http.Request) {
		maintCalls++
		fmt.Fprintf(w, `{"role_name":%q,"user":{"id":3,"login":"maint","type":"User"}}`, role)
	})
	mux.HandleFunc("GET /repos/o/r/collaborators/Maint/permission", func(w http.ResponseWriter, r *http.Request) {
		maintCalls++
		fmt.Fprintf(w, `{"role_name":%q,"user":{"id":3,"login":"maint","type":"User"}}`, role)
	})
	mux.HandleFunc("GET /repos/o/r/collaborators/other/permission", func(w http.ResponseWriter, r *http.Request) {
		secondUserCalls++
		fmt.Fprint(w, `{"role_name":"admin","user":{"id":4,"login":"other","type":"User"}}`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":9}]}}]}}}}}`)
	})
	s := httptest.NewServer(mux)
	defer s.Close()

	c := &gh.Client{BaseURL: s.URL, Token: "test"}
	if err := VerifyReply(t.Context(), c, "bot", 1, q); err != nil {
		t.Fatalf("first VerifyReply failed: %v", err)
	}
	if maintCalls != 1 || secondUserCalls != 1 {
		t.Fatalf("first VerifyReply permission calls: maint=%d other=%d, want 1 and 1", maintCalls, secondUserCalls)
	}

	// Revoke maintainer permission and verify a subsequent VerifyReply call re-checks
	// rather than reusing any cross-call cache.
	role = "read"
	err := VerifyReply(t.Context(), c, "bot", 1, q)
	if !errors.Is(err, ErrInvalidTrigger) {
		t.Fatalf("second VerifyReply after revocation = %v, want ErrInvalidTrigger", err)
	}
	if maintCalls != 2 {
		t.Fatalf("second VerifyReply should re-check permission: maintCalls=%d, want 2", maintCalls)
	}
}

func TestVerifyReplyDoesNotConflateMismatchedAuthorID(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	q := Recheck{
		ID: 10, RootID: 9, PR: state.NewPRKey("o", "r", 7), Head: "abc",
		Triggers: []Trigger{
			{CommentID: 10, AuthorID: 3, Body: "/margo recheck", UpdatedAt: at},
			{CommentID: 11, AuthorID: 99, Body: "/margo recheck", UpdatedAt: at.Add(time.Second)},
		},
	}

	var permCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"login":"bot","id":1}`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/7", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"number":7,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}},"user":{"id":2,"login":"author"}}`)
	})
	mux.HandleFunc("GET /repos/o/r/pulls/7/comments", func(w http.ResponseWriter, r *http.Request) {
		// Same login "maint" but different AuthorID (3 vs 99).
		fmt.Fprint(w, `[
			{"id":9,"user":{"id":1}},
			{"id":10,"in_reply_to_id":9,"user":{"id":3,"login":"maint","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:00Z"},
			{"id":11,"in_reply_to_id":9,"user":{"id":99,"login":"maint","type":"User"},"body":"/margo recheck","updated_at":"2026-01-01T00:00:01Z"}
		]`)
	})
	mux.HandleFunc("GET /repos/o/r/collaborators/maint/permission", func(w http.ResponseWriter, r *http.Request) {
		permCalls++
		fmt.Fprint(w, `{"role_name":"maintain","user":{"id":3,"login":"maint","type":"User"}}`)
	})
	mux.HandleFunc("POST /graphql", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"pageInfo":{"hasNextPage":false},"nodes":[{"isResolved":false,"viewerCanReply":true,"comments":{"nodes":[{"databaseId":9}]}}]}}}}}`)
	})
	s := httptest.NewServer(mux)
	defer s.Close()

	c := &gh.Client{BaseURL: s.URL, Token: "test"}
	err := VerifyReply(t.Context(), c, "bot", 1, q)
	if !errors.Is(err, ErrInvalidTrigger) {
		t.Fatalf("VerifyReply with mismatched AuthorID = %v, want ErrInvalidTrigger", err)
	}
	if permCalls != 2 {
		t.Fatalf("expected separate permission checks for distinct AuthorIDs, got %d", permCalls)
	}
}
