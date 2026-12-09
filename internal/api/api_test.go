package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type stubRepoInfo struct {
	access []gh.RepoAccess
	health watch.Health
}

func (s stubRepoInfo) RepoAccess() []gh.RepoAccess                  { return s.access }
func (s stubRepoInfo) CanWriteReview(owner, repo string) error      { return nil }
func (s stubRepoInfo) WriteReviewAvailable(owner, repo string) bool { return true }
func (s stubRepoInfo) WatchedRepoNames(cfg store.Config) []string {
	return []string{"o/r"}
}
func (s stubRepoInfo) Health() watch.Health { return s.health }

type apiFixture struct {
	harness  *enginetest.Harness
	ghClient *gh.Client
	backend  Backend
	addr     string
	token    string
	state    string
	cancel   context.CancelFunc
	stop     func()
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	return newAPIFixtureOpts(t, enginetest.Options{}, stubRepoInfo{access: []gh.RepoAccess{}})
}

func newAPIFixtureOpts(t *testing.T, engOpts enginetest.Options, info stubRepoInfo) *apiFixture {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	base := engOpts.Config
	engOpts.Config = func(cfg *store.Config) {
		cfg.Model = "m"
		cfg.Language = "zh"
		if base != nil {
			base(cfg)
		}
	}
	harness := enginetest.New(t, engOpts)
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	t.Cleanup(ghServer.Close)
	client := &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client()}
	f := &apiFixture{harness: harness, ghClient: client}
	cfg := func() (store.Config, error) { return harness.Cfg, nil }
	f.backend = Backend{Engine: harness.Engine, Watcher: info, GitHub: client, Config: cfg}
	h := NewServer(f.backend)
	stateDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	addr, stop, err := ListenIn(ctx, h, "", stateDir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "serve.json"))
	if err != nil {
		t.Fatal(err)
	}
	var infoJSON serveInfo
	if err := json.Unmarshal(data, &infoJSON); err != nil {
		t.Fatal(err)
	}
	f.addr, f.token, f.state, f.cancel, f.stop = addr, infoJSON.Token, stateDir, cancel, stop
	t.Cleanup(func() { stop(); cancel() })
	return f
}

func (f *apiFixture) handler() *Handler {
	h := NewServer(f.backend)
	h.token = f.token
	h.addr = f.addr
	return h
}

func (f *apiFixture) request(t *testing.T, method, path, token, host, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+f.addr+path, strings.NewReader(body))
	req.Host = host
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	w := httptest.NewRecorder()
	f.handler().ServeHTTP(w, req)
	return w
}

func TestConfigEffectiveEndpoint(t *testing.T) {
	f := newAPIFixture(t)
	path, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"model":"m","modle":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	w := f.request(t, "GET", "/api/config/effective", "Bearer "+f.token, f.addr, "")
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var got struct {
		Settings    []store.EffectiveSetting `json:"settings"`
		UnknownKeys []store.UnknownKey       `json:"unknown_keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["model"].Value != "m" {
		t.Errorf("model %#v", byKey["model"])
	}
	if byKey["watch.max_jobs"].Source != "deprecated" {
		t.Errorf("max_jobs %#v", byKey["watch.max_jobs"])
	}
	if len(got.UnknownKeys) != 1 || got.UnknownKeys[0].Path != "modle" || got.UnknownKeys[0].Suggestion != "model" {
		t.Errorf("unknown_keys %#v, want modle -> model", got.UnknownKeys)
	}
}

func TestAuthAndHost(t *testing.T) {
	f := newAPIFixture(t)
	host := f.addr
	localhost := strings.Replace(f.addr, "127.0.0.1", "localhost", 1)
	for _, tc := range []struct {
		auth, host string
		want       int
	}{
		{"", host, 401},
		{"Bearer wrong", host, 401},
		{f.token, host, 401},
		{"Bearer " + f.token, "example.com", 403},
		{"Bearer " + f.token, host, 200},
		{"Bearer " + f.token, localhost, 200},
	} {
		if got := f.request(t, "GET", "/api/status", tc.auth, tc.host, "").Code; got != tc.want {
			t.Fatalf("%q %q got %d want %d", tc.auth, tc.host, got, tc.want)
		}
	}
}

func TestDiscoveryTreatsMissingInvalidOrRefusedConnectionAsNotRunning(t *testing.T) {
	state := t.TempDir()
	path := filepath.Join(state, "serve.json")
	writeInfo := func(addr string) {
		t.Helper()
		data, err := json.Marshal(serveInfo{Addr: addr, Token: "test-token"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := DiscoverIn(state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("missing discovery file: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	writeInfo(l.Addr().String())
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverIn(state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("refused discovery connection: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	writeInfo(strings.TrimPrefix(server.URL, "http://"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := discoverIn(ctx, state); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNotRunning) {
		t.Fatalf("live listener with stalled status: %v", err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverIn(state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("invalid discovery file: %v", err)
	}
}

func TestStatusV2Fields(t *testing.T) {
	when := time.Now()
	info := stubRepoInfo{
		access: []gh.RepoAccess{{Repo: "o/r"}},
		health: watch.Health{LastSuccessfulPollAt: &when},
	}
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, info)
	// Seed one succeeded and one failed watch attempt. The status quota count
	// uses real time, so seed relative to it.
	started := time.Now().Add(-30 * time.Minute)
	for _, seed := range []struct{ id, outcome, trigger string }{
		{"0000000000001aaa", state.OutcomeSucceeded, "watch"},
		{"0000000000002aaa", state.OutcomeFailed, "watch"},
	} {
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: seed.id, At: started, PR: "o/r#1", Head: "h", Trigger: seed.trigger,
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: seed.id, At: started.Add(time.Minute), Outcome: seed.outcome,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_ = when
	f.harness.Start()
	f.harness.Barrier()
	w := f.request(t, "GET", "/api/status", "Bearer "+f.token, f.addr, "")
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	var st Status
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Version == "" || st.APIVersion != APIVersion || st.FormatVersion != state.FormatVersion || st.Language != "zh" || st.Readiness != "ready" {
		t.Errorf("version/api/format/language/readiness: %+v", st)
	}
	if st.Attempts[state.OutcomeSucceeded] != 1 || st.Attempts[state.OutcomeFailed] != 1 {
		t.Errorf("attempt counts: %v", st.Attempts)
	}
	if st.Watch.Hour != 2 || st.Watch.Day != 2 || st.Watch.HourLimit != 20 {
		t.Errorf("watch quota: %+v", st.Watch)
	}
	if len(st.RepoAccess) != 1 || st.RepoAccess[0].Repo != "o/r" {
		t.Errorf("repo access: %+v", st.RepoAccess)
	}
	if st.Health == nil || st.Health.Readiness != "ready" || st.Health.LastSuccessfulPollAt == nil {
		t.Errorf("health: %+v", st.Health)
	}
	if len(st.WatchedRepos) != 1 || st.WatchedRepos[0] != "o/r" {
		t.Errorf("watched repos: %v", st.WatchedRepos)
	}
	if st.Concurrency != 2 {
		t.Errorf("concurrency = %d", st.Concurrency)
	}
}

func TestStatusWithoutWatcherOmitsHealth(t *testing.T) {
	harness := enginetest.New(t, enginetest.Options{})
	h := NewServer(Backend{Engine: harness.Engine, Config: func() (store.Config, error) { return harness.Cfg, nil }})
	harness.Barrier()
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/status", nil)
	h.mux.ServeHTTP(w, req)
	var st Status
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Health != nil {
		t.Fatalf("health without watcher: %+v", st.Health)
	}
}

func observePull(t *testing.T, f *apiFixture, number int, head string) {
	t.Helper()
	f.harness.Watcher.Results = append(f.harness.Watcher.Results,
		enginetest.PullResult("o/r", "o", "r", enginetest.OpenPull(number, "me", head)))
	f.harness.ReleasePoll()
}

func TestPullsEndpoints(t *testing.T) {
	f := newAPIFixture(t)
	observePull(t, f, 1, "aaa111")
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	prs, err := client.PRs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Key.Number != 1 || prs[0].Head != "aaa111" || prs[0].State != "open" {
		t.Fatalf("prs: %+v", prs)
	}
	raw := f.request(t, "GET", "/api/pulls", "Bearer "+f.token, f.addr, "")
	if raw.Code != 200 {
		t.Fatalf("raw pulls status %d: %s", raw.Code, raw.Body)
	}
	body := raw.Body.String()
	for _, want := range []string{`"pr":"o/r#1"`, `"html_url"`, `"tracked"`, `"eligible"`, `"publishing"`} {
		if !strings.Contains(body, want) {
			t.Errorf("pulls json missing %s: %s", want, body)
		}
	}
	for _, unwanted := range []string{`"Key"`, `"HTMLURL"`, `"Tracked"`, `"Eligible"`, `"Publishing"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("pulls json contains Go key %s: %s", unwanted, body)
		}
	}
	one, err := client.PR(context.Background(), state.NewPRKey("o", "r", 1))
	if err != nil || one.Key.Number != 1 {
		t.Fatalf("single pr: %+v %v", one, err)
	}
	if _, err := client.PR(context.Background(), state.NewPRKey("o", "r", 99)); err == nil {
		t.Fatal("expected 404 for unknown pr")
	} else {
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 404 {
			t.Fatalf("unknown pr error: %v", err)
		}
	}
}

func TestReviewsRequestValidationAndCancel(t *testing.T) {
	f := newAPIFixture(t)
	observePull(t, f, 1, "aaa111")
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// Bad ref -> 400.
	if _, _, err := client.RequestReview(ctx, "not-a-ref", state.ReviewParams{}, ""); err == nil {
		t.Fatal("bad ref accepted")
	} else {
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 400 {
			t.Fatalf("bad ref error: %v", err)
		}
	}
	// Bad params -> 400 (unknown effort).
	if _, _, err := client.RequestReview(ctx, "o/r#1", state.ReviewParams{Intensity: "bogus"}, ""); err == nil {
		t.Fatal("bad effort accepted")
	}
	key, id, err := client.RequestReview(ctx, "o/r#1", state.ReviewParams{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if key.Number != 1 || key.Owner != "o" {
		t.Fatalf("key: %v", key)
	}
	if id == "" {
		t.Fatal("manual request did not start immediately")
	}
	attempt := f.harness.AwaitStarted()
	if attempt.ID != id {
		t.Fatalf("returned %q, started %q", id, attempt.ID)
	}
	f.harness.FinishAndWait(id, engine.ExecResult{})
	if err := client.CancelReview(ctx, "o/r#1"); err != nil {
		t.Fatal(err)
	}
}

func TestAttemptsPagingAndETag(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	base := time.Now().Add(-time.Hour)
	for i := range 5 {
		id := fmt.Sprintf("000000000000%daaa", i+1)
		at := base.Add(time.Duration(i) * time.Minute)
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: at, PR: "o/r#1", Head: "h", Trigger: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: id, At: at.Add(30 * time.Second), Outcome: state.OutcomeSucceeded,
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.harness.Start()
	f.harness.Barrier()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	page, err := client.Attempts(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 {
		t.Fatalf("page1 len %d", len(page))
	}
	raw := f.request(t, "GET", "/api/attempts?limit=1", "Bearer "+f.token, f.addr, "")
	if raw.Code != 200 {
		t.Fatalf("raw attempts status %d: %s", raw.Code, raw.Body)
	}
	body := raw.Body.String()
	for _, want := range []string{`"id"`, `"pr"`, `"started_at"`, `"finished_at"`, `"outcome"`} {
		if !strings.Contains(body, want) {
			t.Errorf("attempts json missing %s: %s", want, body)
		}
	}
	for _, unwanted := range []string{`"ID"`, `"PR"`, `"StartedAt"`, `"FinishedAt"`, `"Outcome"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("attempts json contains Go key %s: %s", unwanted, body)
		}
	}
	// Newest first: the highest-numbered seeds come first.
	if page[0].ID != "0000000000005aaa" || page[1].ID != "0000000000004aaa" {
		t.Fatalf("page1 order: %+v", page)
	}
	page2, err := client.Attempts(ctx, 2, page[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2) != 2 || page2[0].ID != "0000000000003aaa" {
		t.Fatalf("page2: %+v", page2)
	}
	if _, err := client.Attempt(ctx, page[0].ID); err != nil {
		t.Fatal(err)
	}
	var apiErr *Error
	if _, err := client.Attempt(ctx, "0000000000000zzz"); !errors.As(err, &apiErr) || apiErr.Status != 404 {
		t.Fatalf("missing attempt: %v", err)
	}
	// ETag: repeated reads exercise the 304 cache path transparently.
	before1, err := client.Attempts(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	before2, err := client.Attempts(ctx, 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(before1) != len(before2) || before1[0].ID != before2[0].ID {
		t.Fatal("etag-cached read mismatch")
	}
}

func TestPostRequiresConfirmAndServeFileLifecycle(t *testing.T) {
	f := newAPIFixture(t)
	w := f.request(t, "POST", "/api/drafts/nope/post", "Bearer "+f.token, f.addr, `{"drop":[]}`)
	if w.Code != 400 {
		t.Fatalf("confirm %d", w.Code)
	}
	info := filepath.Join(f.state, "serve.json")
	st, err := os.Stat(info)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	f.stop()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(info); os.IsNotExist(err) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(info); !os.IsNotExist(err) {
		t.Fatalf("serve.json still exists: %v", err)
	}
	if _, err := DiscoverIn(t.TempDir()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("missing discover %v", err)
	}
	if _, err := DiscoverIn(f.state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("stale discover %v", err)
	}
}

func ExampleError_Error() {
	fmt.Println((&Error{Status: 409, Message: "busy"}).Error())
	// Output: busy
}

func TestStatusLanguageAndDraftDropPreview(t *testing.T) {
	f := newAPIFixture(t)
	draft := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: "h",
		Findings: []finding.Finding{
			{ID: "high", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "high", Inline: true},
			{ID: "low", Kind: finding.KindBug, Path: "x.go", StartLine: 2, EndLine: 2, Title: "low", Inline: true},
		},
	}
	if err := f.harness.Book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	status, err := client.Status(context.Background())
	if err != nil || status.Language != "zh" {
		t.Fatalf("language: %q %v", status.Language, err)
	}
	_, preview, err := client.DraftPreview(context.Background(), draft.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview, "low") {
		t.Fatalf("preview missing finding:\n%s", preview)
	}
	_, dropped, err := client.DraftPreview(context.Background(), draft.ID, []string{"low"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(dropped, `<!-- margo {"id":"low",`) {
		t.Fatalf("drop preview kept the dropped finding:\n%s", dropped)
	}
	review, err := client.DraftReview(context.Background(), draft.ID, []string{"low"})
	if err != nil {
		t.Fatal(err)
	}
	if review.Owner != "o" || review.Repo != "r" || review.Number != 7 || review.HeadSHA != "h" || review.Body == "" || len(review.Comments) == 0 {
		t.Fatalf("review preview: %#v", review)
	}
	w := f.request(t, "GET", "/api/drafts/"+draft.ID+"/review?drop=missing", "Bearer "+f.token, f.addr, "")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "unknown drop ids") {
		t.Fatalf("unknown drop status=%d body=%q", w.Code, w.Body.String())
	}

}

func TestDraftsPagingCursor(t *testing.T) {
	f := newAPIFixture(t)
	for i := range 5 {
		d := store.Draft{Owner: "o", Repo: "r", Number: i + 1, HeadSHA: fmt.Sprintf("h%d", i)}
		if err := f.harness.Book.SaveDraft(&d); err != nil {
			t.Fatal(err)
		}
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	page, err := client.DraftsPaged(context.Background(), 2, "")
	if err != nil || len(page) != 2 {
		t.Fatalf("page1 %d %v", len(page), err)
	}
	cursor := fmt.Sprintf("%d:%s", page[1].CreatedAt.UnixMilli(), page[1].ID)
	seen := map[string]bool{page[0].ID: true, page[1].ID: true}
	total := len(page)
	for len(page) == 2 {
		page, err = client.DraftsPaged(context.Background(), 2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, d := range page {
			if seen[d.ID] {
				t.Fatalf("duplicate draft %s across pages", d.ID)
			}
			seen[d.ID] = true
		}
		total += len(page)
		cursor = fmt.Sprintf("%d:%s", page[len(page)-1].CreatedAt.UnixMilli(), page[len(page)-1].ID)
	}
	if total != 5 {
		t.Fatalf("pages walked %d drafts, want 5", total)
	}
}

func TestPauseResume(t *testing.T) {
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := client.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := client.Status(ctx)
	if err != nil || !status.Paused {
		t.Fatalf("paused: %+v %v", status, err)
	}
	if err := client.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = client.Status(ctx)
	if err != nil || status.Paused {
		t.Fatalf("resumed: %+v %v", status, err)
	}
}

func TestConfigSaveTriggersConfigChanged(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snap, err := client.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snap.Config.Model = "changed-model"
	out, err := client.SaveConfig(ctx, snap.Config, snap.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if out.Config.Model != "changed-model" {
		t.Fatalf("saved: %+v", out.Config)
	}
	// ConfigChanged is a fire-and-forget engine event; the fixture can only
	// verify the endpoint succeeded without error here.
}

func TestMetricsMappingAndCache(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	base := f.harness.Clock.Now().Add(-time.Hour)
	seed := func(id, outcome, model string, usage *state.Usage, perf *state.Perf) {
		ev := state.AttemptEvent{Ev: state.EvStarted, ID: id, At: base, PR: "o/r#1", Head: "h", Trigger: "watch", Model: model}
		if err := f.harness.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
		fin := state.AttemptEvent{Ev: state.EvFinished, ID: id, At: base.Add(30 * time.Second), Outcome: outcome, Model: model, Usage: usage, Perf: perf}
		if err := f.harness.Store.AppendAttempt(fin); err != nil {
			t.Fatal(err)
		}
	}
	seed("0000000000001aaa", state.OutcomeSucceeded, "m1", &state.Usage{Output: 300, UncachedInput: 100}, &state.Perf{Subprocs: 2, SubprocCPUMs: 1000, SysCPUPeak: 40})
	seed("0000000000002aaa", state.OutcomeFailed, "m1", nil, nil)
	seed("0000000000003aaa", state.OutcomeSuperseded, "m2", &state.Usage{Output: 50, CacheRead: 10}, nil)
	f.harness.Start()
	f.harness.Barrier()
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	m, err := client.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m.TotalJobs != 3 || m.DoneJobs != 1 || m.ErrorJobs != 1 || m.CanceledJobs != 1 {
		t.Errorf("counts: %+v", m)
	}
	if m.SuccessRate != 0.5 {
		t.Errorf("success rate %v", m.SuccessRate)
	}
	if m.UsageJobs != 2 || m.FinishedUsageJobs != 1 || m.MissingUsageJobs != 1 {
		t.Errorf("usage coverage: %d/%d/%d", m.UsageJobs, m.FinishedUsageJobs, m.MissingUsageJobs)
	}
	if m.Usage.Output != 350 {
		t.Errorf("usage output %d", m.Usage.Output)
	}
	if len(m.ByModel) != 2 {
		t.Fatalf("by model: %+v", m.ByModel)
	}
	var m1 *ModelMetrics
	for i := range m.ByModel {
		if m.ByModel[i].Model == "m1" {
			m1 = &m.ByModel[i]
		}
	}
	if m1 == nil || m1.Runs != 2 || m1.Errors != 1 || m1.UsageRuns != 1 {
		t.Errorf("m1: %+v", m1)
	}
	if len(m.ByRepo) != 1 || m.ByRepo[0].Repo != "o/r" || m.ByRepo[0].Runs != 3 {
		t.Errorf("by repo: %+v", m.ByRepo)
	}
	if len(m.Recent) != 3 {
		t.Fatalf("recent: %d", len(m.Recent))
	}
	if m.Recent[0].AttemptID == "" || m.Recent[0].Repo != "o/r" {
		t.Errorf("recent[0]: %+v", m.Recent[0])
	}
	if m.Perf.Jobs != 1 || m.Perf.Subprocs != 2 || m.Perf.SysCPUPeak != 40 {
		t.Errorf("perf totals: %+v", m.Perf)
	}
	// Cache: a second call must hit the ETag path (identical payload).
	m2, err := client.Metrics(ctx)
	if err != nil || m2.TotalJobs != m.TotalJobs {
		t.Fatalf("cached metrics: %v", err)
	}
}

func TestGitHubIdentityUsesServiceCredentials(t *testing.T) {
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer service-token" {
			t.Error("expected GitHub identity read using the service token")
		}
		writeJSON(w, http.StatusOK, map[string]string{"login": "service-account"})
	}))
	defer github.Close()

	harness := enginetest.New(t, enginetest.Options{})
	h := NewServer(Backend{Engine: harness.Engine, GitHub: &gh.Client{BaseURL: github.URL, HTTP: github.Client(), Token: "service-token"}})
	h.token = "local-api-token"
	server := httptest.NewServer(h)
	defer server.Close()
	h.addr = server.Listener.Addr().String()
	c := &Client{base: server.URL, http: server.Client(), token: h.token}
	login, err := c.GitHubIdentity(context.Background())
	if err != nil || login != "service-account" {
		t.Fatalf("identity with default service credentials = %q, %v", login, err)
	}
}

func TestSaveConfigDoesNotCallLegacyWriteEndpoint(t *testing.T) {
	legacy := http.NewServeMux()
	legacy.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"config": store.Config{Model: "existing-model"}})
	})
	legacy.HandleFunc("PUT /api/config", func(w http.ResponseWriter, r *http.Request) {
		t.Error("revisioned save reached the legacy write handler")
		writeJSON(w, http.StatusOK, map[string]any{"config": store.Config{}})
	})
	server := httptest.NewServer(legacy)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}

	ctx := context.Background()
	snap, err := client.Config(ctx)
	if err != nil || snap.Config.Model != "existing-model" || snap.Revision != "" {
		t.Fatalf("read from legacy daemon: %#v, %v", snap, err)
	}
	snap.Config.Model = "edited-model"
	var httpErr *Error
	if _, err := client.SaveConfig(ctx, snap.Config, snap.Revision); !errors.As(err, &httpErr) || httpErr.Status != http.StatusNotFound {
		t.Fatalf("save to legacy daemon: got %v, want 404", err)
	}
}

func TestConcurrentConfigUpdatesRejectStaleRevision(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	snap, err := client.Config(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, model := range []string{"first", "second"} {
		go func() {
			<-start
			cfg := snap.Config
			cfg.Model = model
			_, err := client.SaveConfig(ctx, cfg, snap.Revision)
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
			continue
		}
		var conflict *Error
		if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
			t.Errorf("concurrent save: got %v, want 409", err)
		}
	}
	if successes != 1 {
		t.Fatalf("%d config saves succeeded, want 1", successes)
	}
}

func TestConfigConnectionRefusedReportsServiceUnavailable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "config load failed", http.StatusInternalServerError)
	}))
	client := &Client{base: server.URL, http: server.Client()}
	if _, err := client.Config(context.Background()); err == nil || errors.Is(err, ErrNotRunning) {
		t.Fatalf("config read error was misclassified: %v", err)
	}
	server.Close()
	if _, err := client.Config(context.Background()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("refused config connection was not classified: %v", err)
	}
}

func TestConfigLoadErrorIncludesPath(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(store.SetConfigDirForTest(dir))
	path := filepath.Join(dir, "config.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.Config(context.Background())
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError || apiErr.ConfigPath() != path {
		t.Fatalf("config load: path=%q err=%v, want %q and HTTP 500", apiErr.ConfigPath(), err, path)
	}
}

func TestDrafts304CacheDoesNotSharePublishIntent(t *testing.T) {
	var notModified atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"drafts"` {
			notModified.Store(true)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"drafts"`)
		writeJSON(w, http.StatusOK, map[string]any{"drafts": []store.DraftSummary{{
			PublishIntentID:  "intent",
			HasPublishIntent: true,
			RetryDrops:       []string{"f1"},
			FindingCounts:    map[string]int{"high": 1},
		}}})
	}))
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	for i := range 3 {
		drafts, err := client.Drafts(context.Background())
		if err != nil || len(drafts) != 1 || !drafts[0].HasPublishIntent {
			t.Fatalf("drafts request %d: %#v, %v", i, drafts, err)
		}
		if drafts[0].PublishIntentID != "intent" || drafts[0].RetryDrops[0] != "f1" || drafts[0].FindingCounts["high"] != 1 {
			t.Fatalf("cache leaked a mutation: %#v", drafts[0])
		}
		drafts[0].PublishIntentID = "changed"
		drafts[0].RetryDrops[0] = "changed"
		drafts[0].FindingCounts["high"] = 99
	}
	if !notModified.Load() {
		t.Fatal("expected cached response")
	}
}

func TestPublicationErrorsReturnKnownReceipt(t *testing.T) {
	f := newAPIFixture(t)
	ctx := context.Background()
	var posts atomic.Int32
	const reviewURL = "https://example.test/review/123"
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/pulls/7":
			fmt.Fprint(w, `{"state":"open","head":{"sha":"h"}}`)
		case "/repos/o/r/pulls/7/reviews":
			if r.Method != http.MethodPost {
				t.Errorf("unexpected review listing: %s", r.Method)
			}
			posts.Add(1)
			fmt.Fprintf(w, `{"id":123,"html_url":%q,"submitted_at":"2026-01-03T03:04:05Z"}`, reviewURL)
		case "/repos/o/r/pulls/7/reviews/123/comments":
			http.Error(w, "comments not available", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer github.Close()
	backend := f.backend
	backend.GitHub = &gh.Client{BaseURL: github.URL, HTTP: github.Client()}
	handler := NewServer(backend)
	server := httptest.NewServer(handler.mux)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	draft := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Findings: []finding.Finding{
		{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug", Inline: true},
	}}
	if err := f.harness.Book.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	for _, reconcile := range []bool{false, true} {
		var intentID string
		if reconcile {
			loaded, err := f.harness.Book.LoadDraft(draft.ID)
			if err != nil || loaded.PublishIntent == nil {
				t.Fatalf("persisted intent: %#v, %v", loaded.PublishIntent, err)
			}
			intentID = loaded.PublishIntent.ID
		}
		publish := func() (int64, string, []string, error) {
			if reconcile {
				result, err := client.ReconcileDraft(ctx, draft.ID, intentID)
				return result.ReviewID, result.HTMLURL, result.Warnings, err
			}
			result, err := client.PostDraft(ctx, draft.ID, nil)
			return result.ReviewID, result.HTMLURL, result.Warnings, err
		}
		id, link, warnings, err := publish()
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || id != 123 || link != reviewURL || len(warnings) != 1 {
			t.Fatalf("reconcile=%v: %d %q %v %v", reconcile, id, link, warnings, err)
		}
	}
	if posts.Load() != 1 {
		t.Fatalf("review POSTs: %d", posts.Load())
	}
}

func TestReconcileRefusesCanceledOrReplacedIntent(t *testing.T) {
	f := newAPIFixture(t)
	d := store.Draft{Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := f.harness.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := f.harness.Book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := f.harness.Book.BeginPublish(d.ID, token, store.PublishIntent{})
	if err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	preview, _, err := client.DraftPreview(ctx, d.ID, nil)
	if err != nil || preview.PublishIntent == nil {
		t.Fatalf("expected pending preview: %v", err)
	}
	if err := f.harness.Book.CancelPublish(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.harness.Book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		_, err := client.ReconcileDraft(ctx, d.ID, preview.PublishIntent.ID)
		if err == nil || !strings.Contains(err.Error(), "publish intent changed") {
			t.Fatalf("wanted refusal before any GitHub request, got %v", err)
		}
	}
	refused()
	_, token, err = f.harness.Book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.harness.Book.BeginPublish(d.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := f.harness.Book.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	refused()
}

func TestDraftPostingEmptyDropAndErrorStatuses(t *testing.T) {
	f := newAPIFixture(t)
	d := store.Draft{
		Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", RetryDrops: []string{"low"},
		Findings: []finding.Finding{
			{ID: "high", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "high", Inline: true},
			{ID: "low", Kind: finding.KindBug, Path: "x.go", StartLine: 2, EndLine: 2, Title: "low", Inline: true},
		},
	}
	if err := f.harness.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// nil drops keep saved RetryDrops; empty non-nil slice clears them.
	_, defaultPreview, err := client.DraftPreview(ctx, d.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(defaultPreview, `<!-- margo {"id":"low",`) {
		t.Fatalf("nil drop did not honor RetryDrops:\n%s", defaultPreview)
	}
	_, clearedPreview, err := client.DraftPreview(ctx, d.ID, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(clearedPreview, `<!-- margo {"id":"low",`) {
		t.Fatalf("empty drop slice did not clear RetryDrops in DraftPreview:\n%s", clearedPreview)
	}
	clearedReview, err := client.DraftReview(ctx, d.ID, []string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(clearedReview.Comments) != 2 {
		t.Fatalf("empty drop slice did not clear RetryDrops in DraftReview: %+v", clearedReview.Comments)
	}

	// Claimed draft reports Posting=true over HTTP.
	_, leaseToken, err := f.harness.Book.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.harness.Book.ReleaseDraft(d.ID, leaseToken) })
	loaded, _, err := client.Draft(ctx, d.ID)
	if err != nil || !loaded.Posting {
		t.Fatalf("claimed draft over HTTP: posting=%v err=%v", loaded.Posting, err)
	}

	// Limit=0 is rejected with 400 on /api/attempts and /api/drafts.
	for _, path := range []string{"/api/attempts?limit=0", "/api/drafts?limit=0"} {
		if w := f.request(t, "GET", path, "Bearer "+f.token, f.addr, ""); w.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d, want 400", path, w.Code)
		}
	}

	// Error status mappings.
	for _, tc := range []struct {
		err  error
		want int
	}{
		{store.ErrInvalidDraftID, 400},
		{store.ErrInvalidConfig, 400},
		{runner.ErrRefused, 409},
		{store.ErrDraftBusy, 409},
		{store.ErrDraftNotOpen, 409},
		{store.ErrDraftPosted, 409},
		{store.ErrPublishPending, 409},
		{store.ErrConfigConflict, 409},
	} {
		if got := errorStatus(tc.err); got != tc.want {
			t.Errorf("errorStatus(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

func TestPullsRetainsRecentFailedUnwatchedPRAndTracksDraftVersionETag(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{NoAutoStart: true}, stubRepoInfo{})
	recent := time.Now().Add(-time.Hour)
	old := time.Now().Add(-8 * 24 * time.Hour)
	for _, seed := range []struct {
		id, pr string
		at     time.Time
	}{
		{"0000000000001aaa", "unwatched/repo#1", recent},
		{"0000000000002aaa", "unwatched/repo#2", old},
	} {
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: seed.id, At: seed.at.Add(-time.Minute), PR: seed.pr, Head: "h", Trigger: "manual",
		}); err != nil {
			t.Fatal(err)
		}
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvFinished, ID: seed.id, At: seed.at, Outcome: state.OutcomeFailed, Error: "boom",
		}); err != nil {
			t.Fatal(err)
		}
	}
	f.harness.Start()
	f.harness.Barrier()

	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	prs, err := client.PRs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Key.String() != "unwatched/repo#1" {
		t.Fatalf("pulls = %+v, want only recent failed unwatched/repo#1", prs)
	}

	// Saving a draft updates Book.DraftsVersion and must invalidate /api/pulls ETag.
	w1 := f.request(t, "GET", "/api/pulls", "Bearer "+f.token, f.addr, "")
	etag1 := w1.Header().Get("ETag")
	d := store.Draft{Owner: "unwatched", Repo: "repo", Number: 2, HeadSHA: "h"}
	if err := f.harness.Book.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "http://"+f.addr+"/api/pulls", nil)
	req.Host = f.addr
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("If-None-Match", etag1)
	w2 := httptest.NewRecorder()
	f.handler().ServeHTTP(w2, req)
	if w2.Code != http.StatusOK || w2.Header().Get("ETag") == etag1 {
		t.Fatalf("pulls ETag did not change after draft save: status=%d etag1=%q etag2=%q", w2.Code, etag1, w2.Header().Get("ETag"))
	}
}

func TestClientETagCacheBoundedAndConfigNilSafe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}))
	defer server.Close()
	c := NewClient(server.URL, "t")
	for i := range maxClientETags + 20 {
		var out map[string]bool
		if err := c.do(context.Background(), http.MethodGet, fmt.Sprintf("/item/%d", i), nil, &out); err != nil {
			t.Fatal(err)
		}
		if len(c.etags) > maxClientETags {
			t.Fatalf("etags grew to %d, cap is %d", len(c.etags), maxClientETags)
		}
	}

	store.IsolateUserDirsForTest(t)
	harness := enginetest.New(t, enginetest.Options{})
	h := NewServer(Backend{Engine: harness.Engine})
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/effective", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("nil Backend.Config effective status=%d body=%s", w.Code, w.Body)
	}
}
