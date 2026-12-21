package gh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCanRecheckAuthor(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"user":{"id":42,"login":"Alice"}}`)
		case "/repos/o/r/pulls/7/comments":
			fmt.Fprint(w, `[{"id":1,"user":{"id":42,"login":"alice","type":"User"}}]`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c := testClient(s)
	ctx := context.Background()
	pr, err := c.GetPR(ctx, "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	comments, err := c.ListPullComments(ctx, "o", "r", 7)
	if err != nil || len(comments) != 1 {
		t.Fatalf("comments = %+v, err = %v", comments, err)
	}
	if ok, err := c.CanRecheck(ctx, pr, comments[0]); !ok || err != nil {
		t.Fatalf("author = %v, %v", ok, err)
	}
}

func TestCanRecheck(t *testing.T) {
	const admin = `{"role_name":"admin","user":{"id":7,"login":"Bob"}}`
	for _, tc := range []struct {
		name, login, kind string
		id                int64
		status            int
		body              string
		allow, transient  bool
	}{
		{"bot", "bob", "Bot", 7, 0, "", false, false},
		{"bot suffix", "bob[bot]", "User", 7, 0, "", false, false},
		{"unknown type", "bob", "", 7, 0, "", false, false},
		{"missing id", "bob", "User", 0, 0, "", false, false},
		{"missing login", "", "User", 7, 0, "", false, false},
		{"author id only", "bob", "User", 42, 404, "{}", false, false},
		{"author login only", "alice", "User", 7, 404, "{}", false, false},
		{"admin", "bob", "User", 7, 200, admin, true, false},
		{"maintainer", "bob", "User", 7, 200, `{"permission":"write","role_name":"maintain","user":{"id":7,"login":"bob","type":"User"}}`, true, false},
		{"write", "bob", "User", 7, 200, `{"permission":"write","role_name":"write","user":{"id":7,"login":"bob"}}`, false, false},
		{"no role", "bob", "User", 7, 200, `{"permission":"admin","user":{"id":7,"login":"bob"}}`, false, false},
		{"wrong id", "bob", "User", 8, 200, admin, false, false},
		{"wrong login", "eve", "User", 7, 200, admin, false, false},
		{"forbidden", "bob", "User", 7, 403, "{}", false, false},
		{"unavailable", "bob", "User", 7, 503, "{}", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 || r.Method != "GET" || r.URL.Path != "/repos/o/r/collaborators/"+tc.login+"/permission" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(404)
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			pr := PR{BaseRepo: "o/r", Author: "alice", AuthorID: 42}
			reply := PullComment{Author: tc.login, AuthorType: tc.kind, AuthorID: tc.id}
			ok, err := testClient(s).CanRecheck(context.Background(), pr, reply)
			if ok != tc.allow || (err != nil) != tc.transient || IsTransient(err) != tc.transient {
				t.Fatalf("CanRecheck = %v, %v", ok, err)
			}
		})
	}
}
