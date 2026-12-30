package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestAutoPostReplyDefersTransientIdentityRead(t *testing.T) {
	h := newHarness(t)
	cfg := h.cfg
	cfg.Watch.AutoPost = true
	cfg.GitHub.User = "me"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	draft := draftFor("o", "r", 1, "abc")
	draft.ID = "reply"
	draft.Reply = &store.ReplyDraft{Login: "me", ViewerID: 9, RootID: 1, BaseURL: server.URL, Body: "result", Triggers: []store.ReplyTrigger{{CommentID: 2}}}
	if err := h.book.SaveDraft(draft); err != nil {
		t.Fatal(err)
	}
	p := RunnerPublisher{Book: h.book, GitHub: &gh.Client{User: "me", BaseURL: server.URL, HTTP: server.Client()}, LoadForPost: func() (store.Config, error) { return cfg, nil }}
	got := p.AutoPost(t.Context(), draft.ID, func(gh.PR, store.Config) bool { return true })
	if got.Status != PublicationDeferred || got.Reason != "github_read_server" || got.Account != "me" {
		t.Fatalf("publication = %+v", got)
	}
}
