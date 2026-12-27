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
