package api

import (
	"errors"
	"net/http"
	"os"
	"reflect"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestSaveConfigEmergencyStopWithInvalidAuthors(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	path, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	const raw = `{
		"watch":{"authors":[" member "],"owners":[],"auto_post":true},
		"routes":[{"name":"review","action":"review","auto_post":true}],
		"repos":[{"name":" acme/app ","auto_post":true},{"name":"acme/private","auto_post":false}]
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := client.Config(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Issues) != 1 || snap.Issues[0].Field != "watch.authors[0]" {
		t.Fatalf("expected a repairable author issue, got %+v", snap.Issues)
	}

	stop := snap.Config
	if !stop.DisableAllAutoPost() {
		t.Fatal("fixture has no posting grants")
	}
	reject := func(next store.Config, revision string, status int) {
		t.Helper()
		var apiErr *Error
		if _, err := client.SaveConfig(t.Context(), next, revision); !errors.As(err, &apiErr) || apiErr.Status != status {
			t.Fatalf("save = %v, want %d", err, status)
		}
	}
	reject(stop, "", http.StatusConflict)
	reject(stop, "stale", http.StatusConflict)
	mixed := stop
	mixed.Timeout = "30m"
	reject(mixed, snap.Revision, http.StatusBadRequest)
	mixed = stop
	mixed.Repos = store.CloneRepos(stop.Repos)
	mixed.Repos[1].AutoPost = new(true)
	reject(mixed, snap.Revision, http.StatusBadRequest)
	mixed.Repos[1].AutoPost = nil
	reject(mixed, snap.Revision, http.StatusBadRequest)

	saved, err := client.SaveConfig(t.Context(), stop, snap.Revision)
	if err != nil {
		t.Fatal(err)
	}
	got, rev, err := store.LoadConfigRevision()
	if err != nil {
		t.Fatal(err)
	}
	if rev == snap.Revision || rev != saved.Revision || saved.Config.AnyAutoPostEnabled() || got.AnyAutoPostEnabled() {
		t.Fatalf("posting not stopped at the saved revision: %q -> %q, loaded %q", snap.Revision, saved.Revision, rev)
	}
	if !reflect.DeepEqual(got, stop) || !reflect.DeepEqual(saved.Issues, snap.Issues) {
		t.Fatalf("stop did not preserve settings and diagnostics: %+v, issues %+v", got, saved.Issues)
	}
}
