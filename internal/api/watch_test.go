package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

const inventoryFixture = `{
  "inventory_version": "boot-a.17",
  "config_revision": "rev-7",
  "state": "complete",
  "paused": false,
  "refresh": {"refresh_id": "r-9", "state": "complete", "mode": "full"},
  "next_poll_at": "2026-12-13T12:02:00Z",
  "last_full_coverage_at": "2026-12-13T12:00:00Z",
  "summary": {
    "discovered": 2, "in_scope": 1, "success": 1, "blocked": 0,
    "rate_limited": 0, "failed": 0, "not_attempted": 0, "pending_probes": 0
  },
  "owners": [{
    "name": "reviewer", "state": "complete", "persistence": "ok",
    "last_attempt_at": "2026-12-13T11:59:57Z",
    "last_complete_at": "2026-12-13T11:59:58Z",
    "next_discovery_at": "2026-12-13T12:59:58Z", "errors": []
  }],
  "repos": [
    {
      "name": "reviewer/forked-app", "sources": ["owner"], "flags": ["fork"],
      "watch_mode": "inherit", "in_scope": false, "scope_reason": "fork",
      "read_pulls": "undetermined", "write_review": "undetermined",
      "scan": "not_applicable", "open_count": null, "last_success_at": null,
      "stale": false, "error_code": null
    },
    {
      "name": "reviewer/service", "sources": ["owner"], "flags": [],
      "watch_mode": "inherit", "in_scope": true, "scope_reason": "owner",
      "read_pulls": "available", "write_review": "available",
      "scan": "success", "open_count": 0, "last_success_at": "2026-12-13T12:00:00Z",
      "stale": false, "error_code": null
    }
  ]
}`

func TestWatchInventoryWire(t *testing.T) {
	var inv WatchInventory
	if err := json.Unmarshal([]byte(inventoryFixture), &inv); err != nil {
		t.Fatal(err)
	}
	if inv.Repos[0].OpenCount != nil || inv.Repos[1].OpenCount == nil || *inv.Repos[1].OpenCount != 0 {
		t.Fatal("not scanned is not a successful empty list")
	}
	got, err := json.Marshal(inv)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal([]byte(inventoryFixture), &a) != nil || json.Unmarshal(got, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("inventory wire contract changed: %s", got)
	}
}

func TestWatchServiceReadPreviewAndRefresh(t *testing.T) {
	harness := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	var calls, affiliations, listings, scans atomic.Int32
	var added atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/user/repos":
			if r.URL.Query().Has("affiliation") {
				affiliations.Add(1)
				if added.Load() {
					fmt.Fprint(w, `[{"full_name":"reviewer/new"}]`)
				} else {
					fmt.Fprint(w, "[]")
				}
			} else {
				listings.Add(1)
				fmt.Fprint(w, `[{"full_name":"reviewer/service"},{"full_name":"reviewer/forked-app","fork":true}]`)
			}
		case "/user/repository_invitations":
			fmt.Fprint(w, "[]")
		case "/graphql":
			var q struct{ Variables map[string]string }
			_ = json.NewDecoder(r.Body).Decode(&q)
			fmt.Fprintf(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"reviewer/%s","isPrivate":false,"viewerPermission":"WRITE","pullRequests":{"totalCount":0}}}}`, q.Variables["name"])
		case "/repos/reviewer/service/pulls", "/repos/reviewer/new/pulls":
			scans.Add(1)
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	ghClient := &gh.Client{BaseURL: server.URL, HTTP: server.Client()}
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"reviewer"}
	cfg.Watch.Interval = "2m"
	wt := watch.New(watch.Options{GitHub: ghClient, Pulls: watch.NewMemoryPullsCache(), Now: harness.Clock.Now})
	eng, err := engine.New(engine.Options{Store: harness.Store, Book: harness.Book, Watcher: wt, Clock: harness.Clock, LoadActive: func() (store.Config, string, error) { return cfg, "rev-7", nil }})
	if err != nil {
		t.Fatal(err)
	}
	live := cfg
	live.Language = "ja"
	live.Watch.Limits.PerHour = 17
	var loadErr error
	h := NewServer(Backend{Engine: eng, Watcher: wt, GitHub: ghClient, Config: func() (store.Config, error) { return live, loadErr }, ConfigFile: &ConfigFile{
		Load: func() (store.Config, string, error) { t.Error("unexpected file load"); return store.Config{}, "", nil },
		Save: func(store.Config, string) (string, error) { t.Error("unexpected save"); return "", nil },
	}})
	h.addr, h.token = "127.0.0.1:12345", "test"
	req := func(method, path, data, etag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+h.addr+path, strings.NewReader(data))
		r.Header.Set("Authorization", "Bearer test")
		r.Header.Set("If-None-Match", etag)
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, r)
		return recorder
	}
	if w := req("GET", "/api/watch/repos", "", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"loading"`) {
		t.Fatalf("cold: %s", w.Body)
	}
	if w := req("POST", "/api/watch/refresh", "{}", ""); w.Code != 503 {
		t.Fatalf("cold refresh: %d", w.Code)
	}
	cold, _ := json.Marshal(configUpdate{Config: &cfg, Revision: "rev-7"})
	if w := req("POST", "/api/watch/preview", string(cold), ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("cold preview: %d %s", w.Code, w.Body)
	}
	var startup Status
	if w := req("GET", "/api/status", "", ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &startup) != nil || startup.Readiness != "starting" || startup.Language != "ja" || startup.Watch.HourLimit != 17 {
		t.Fatalf("startup status: %d %s", w.Code, w.Body)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = eng.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	wait := func(match func(WatchInventory) bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if match(eng.Snapshot().Watch) {
				return
			}
		}
		t.Fatalf("timed out: %+v", eng.Snapshot().Watch)
	}
	wait(func(inv WatchInventory) bool { return inv.State == "complete" })
	n := calls.Load()
	w := req("GET", "/api/watch/repos", "", "")
	tag := w.Header().Get("ETag")
	var inv WatchInventory
	if tag == "" || w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &inv) != nil || len(inv.Repos) != 2 || inv.Repos[0].OpenCount != nil || inv.Repos[1].OpenCount == nil || *inv.Repos[1].OpenCount != 0 {
		t.Fatalf("inventory %d %s", w.Code, w.Body)
	}
	if w := req("GET", "/api/watch/repos", "", tag); w.Code != 304 {
		t.Fatal("no 304")
	}
	// Simulate an external edit before the next engine reload.
	live.Language = "en"
	live.Watch.Limits.PerHour, live.Watch.Limits.PerDay = 9, 42
	live.Watch.Owners = []string{"external"}
	var status Status
	if json.Unmarshal(req("GET", "/api/status", "", "").Body.Bytes(), &status) != nil || status.InventoryVersion != inv.InventoryVersion || !reflect.DeepEqual(status.WatchedRepos, []string{"reviewer/service"}) || status.Health.LastFullCoverageAt == nil {
		t.Fatalf("status %+v", status)
	}
	if status.Language != "en" || status.Watch.HourLimit != 9 || status.Watch.DayLimit != 42 {
		t.Fatalf("stale display settings: %+v", status)
	}
	loadErr = errors.New("invalid config")
	var fallback Status
	if json.Unmarshal(req("GET", "/api/status", "", "").Body.Bytes(), &fallback) != nil || fallback.Language != "zh" || fallback.Watch.HourLimit != 3 || fallback.InventoryVersion != inv.InventoryVersion {
		t.Fatalf("lost committed settings: %+v", fallback)
	}
	loadErr = nil
	pulls := req("GET", "/api/pulls", "", "")
	if !strings.Contains(pulls.Body.String(), inv.InventoryVersion) {
		t.Fatal(pulls.Body)
	}
	next := cfg
	next.Watch.AutoPost = true
	next.Watch.Owners = []string{"reviewer", "another"}
	next.Repos = []store.RepoConfig{{Name: "reviewer/forked-app", Watch: true}}
	preview := func(rev string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(configUpdate{Config: &next, Revision: rev})
		return req("POST", "/api/watch/preview", string(b), "")
	}
	if w := preview("wrong"); w.Code != 409 {
		t.Fatalf("wrong revision: %d %s", w.Code, w.Body)
	}
	w = preview("rev-7")
	var p WatchPreview
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || !p.RequiresConfirmation || len(p.Added) != 1 || len(p.UnknownOwners) != 1 || p.Login != "reviewer" {
		t.Fatalf("preview: %d %s", w.Code, w.Body)
	}
	next.Watch.Owners = []string{"bad/name"}
	if w := preview("rev-7"); w.Code != 400 || !strings.Contains(w.Body.String(), `"path":"watch.owners[0]"`) {
		t.Fatalf("bad owner: %d %s", w.Code, w.Body)
	}
	if calls.Load() != n || eng.Snapshot().Watch.InventoryVersion != inv.InventoryVersion {
		t.Fatal("read or preview triggered discovery")
	}
	harness.Clock.Advance(2 * time.Minute)
	wait(func(v WatchInventory) bool { return v.InventoryVersion != inv.InventoryVersion })
	if listings.Load() != 1 || affiliations.Load() != 1 {
		t.Fatalf("ordinary poll bypassed caches: %d %d", listings.Load(), affiliations.Load())
	}
	added.Store(true)
	w = req("POST", "/api/watch/refresh", "{}", "")
	var refresh WatchRefresh
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &refresh) != nil || refresh.RefreshID == "" || refresh.Mode != "full" || !strings.Contains(w.Body.String(), `"coalesced":false`) {
		t.Fatalf("refresh: %d %s", w.Code, w.Body)
	}
	wait(func(v WatchInventory) bool {
		return v.Refresh != nil && v.Refresh.RefreshID == refresh.RefreshID && v.Refresh.State == "complete"
	})
	if listings.Load() != 2 || affiliations.Load() != 2 || eng.Snapshot().Watch.Summary.InScope != 2 {
		t.Fatalf("manual refresh did not bypass caches: %+v", eng.Snapshot().Watch)
	}
	if req("GET", "/api/watch/repos", "", tag).Code != 200 || req("GET", "/api/pulls", "", pulls.Header().Get("ETag")).Code != 200 {
		t.Fatal("stale 304")
	}
	beforePause := eng.Snapshot().Watch
	if err := eng.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	immediate := eng.Snapshot().Watch
	if immediate.InventoryVersion == beforePause.InventoryVersion || immediate.State != "paused" || immediate.Summary.Success != 0 {
		t.Fatalf("paused inventory not invalidated: %+v", immediate)
	}
	for _, row := range immediate.Repos {
		if row.OpenCount != nil || (row.InScope && !row.Stale) {
			t.Fatalf("reused scan count: %+v", row)
		}
	}
	reads := scans.Load()
	paused, err := eng.RefreshWatch(ctx)
	if err != nil || paused.Mode != "discovery_only" {
		t.Fatalf("paused: %+v %v", paused, err)
	}
	wait(func(v WatchInventory) bool {
		return v.Refresh.RefreshID == paused.RefreshID && v.Refresh.State == "complete"
	})
	if scans.Load() != reads || !eng.Snapshot().Paused || eng.Snapshot().Watch.Summary.Success != 0 {
		t.Fatal("paused mode read pulls or reused stale counts")
	}
	if err := eng.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	wait(func(v WatchInventory) bool { return !v.Paused && v.Summary.Success == 2 })
	if scans.Load() != reads+2 {
		t.Fatal("resume did not start a full poll")
	}
	cancel()
	<-done
	if req("POST", "/api/watch/refresh", "{}", "").Code != 503 {
		t.Fatal("stopped service accepted refresh")
	}
}

func TestWatchTransportGuards(t *testing.T) {
	f := newAPIFixture(t)
	for _, path := range []string{"/api/watch/preview", "/api/watch/refresh", "/api/watch/invitations/accept"} {
		if f.request(t, "POST", path, "", f.addr, "{}").Code != 401 {
			t.Fatal("missing auth")
		}
		if f.request(t, "POST", path, "Bearer "+f.token, "example.com", "{}").Code != 403 {
			t.Fatal("bad host")
		}
		for _, body := range []string{"null", "{} {}", "[]", `{"extra":"x"}`, strings.Repeat(" ", 1<<20) + "{}"} {
			if r := f.request(t, "POST", path, "Bearer "+f.token, f.addr, body); r.Code != 400 {
				t.Fatalf("accepted invalid JSON on %s: %d", path, r.Code)
			}
		}
	}
	for _, status := range []int{401, 403, 404, 503} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		client := NewClient(server.URL, "fixture")
		_, err := client.WatchRepos(t.Context())
		server.Close()
		var failure *Error
		if !errors.As(err, &failure) || failure.Status != status {
			t.Fatalf("status %d became %v", status, err)
		}
	}
}

func TestAcceptRepoInvitationEndpoint(t *testing.T) {
	var patched atomic.Int32
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/user/repository_invitations":
			fmt.Fprint(w, `[{"id":99,"repository":{"full_name":"acme/private-app","private":true},"html_url":"https://github.com/acme/private-app/invitations"}]`)
		case r.Method == http.MethodPatch && r.URL.Path == "/user/repository_invitations/99":
			patched.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ghServer.Close()

	f := newAPIFixture(t)
	f.backend.GitHub = &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client()}

	if r := f.request(t, "POST", "/api/watch/invitations/accept", "Bearer "+f.token, f.addr, `{"repo":"bad"}`); r.Code != 400 {
		t.Fatalf("bad repo: %d %s", r.Code, r.Body)
	}
	if r := f.request(t, "POST", "/api/watch/invitations/accept", "Bearer "+f.token, f.addr, `{"repo":"acme/missing"}`); r.Code != 404 || !strings.Contains(r.Body.String(), `"code":"invitation_not_found"`) {
		t.Fatalf("missing invite: %d %s", r.Code, r.Body)
	}
	r := f.request(t, "POST", "/api/watch/invitations/accept", "Bearer "+f.token, f.addr, `{"repo":"acme/private-app"}`)
	var out AcceptInvitationResult
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &out) != nil || out.Repo != "acme/private-app" || patched.Load() != 1 {
		t.Fatalf("accept: %d %s (patched=%d)", r.Code, r.Body, patched.Load())
	}

	rateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"message":"secondary rate limit"}`)
	}))
	defer rateSrv.Close()
	f.backend.GitHub = &gh.Client{BaseURL: rateSrv.URL, HTTP: rateSrv.Client()}
	if r := f.request(t, "POST", "/api/watch/invitations/accept", "Bearer "+f.token, f.addr, `{"repo":"acme/private-app"}`); r.Code != 429 || !strings.Contains(r.Body.String(), `"retry_after":45`) {
		t.Fatalf("rate limit: %d %s", r.Code, r.Body)
	}

	f.backend.GitHub = nil
	if r := f.request(t, "POST", "/api/watch/invitations/accept", "Bearer "+f.token, f.addr, `{"repo":"acme/private-app"}`); r.Code != 503 {
		t.Fatalf("no github client: %d %s", r.Code, r.Body)
	}
}
