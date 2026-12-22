package tray

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/store"
)

func TestTrayPendingRecheckPublication(t *testing.T) {
	h := enginetest.New(t, enginetest.Options{})
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = false
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "current", PendingRechecks: []string{"f1"}}
	if err := h.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_, stop, err := api.ListenIn(t.Context(), api.NewServer(api.Backend{Engine: h.Engine}), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	client, err := api.DiscoverIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(client)
	if err := m.PreparePublish(t.Context(), d.ID); err != nil {
		t.Fatal(err)
	}
	err = m.ConfirmPublish(t.Context(), m.publishState())
	var refusal *api.Error
	if !errors.As(err, &refusal) || refusal.Status != http.StatusConflict || !strings.Contains(err.Error(), store.ErrRecheckPending.Error()) {
		t.Fatalf("expected recheck conflict, got %v", err)
	}
	got, err := h.Book.LoadDraft(d.ID)
	if err != nil || got.Posting || got.Posted != nil || got.PublishIntent != nil || got.Status != store.DraftOpen || len(got.PendingRechecks) != 1 {
		t.Fatalf("draft changed: %+v %v", got, err)
	}
}
