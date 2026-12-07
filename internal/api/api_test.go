package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type apiFixture struct {
	db       *store.DB
	language string
	addr     string
	token    string
	state    string
	cancel   context.CancelFunc
	stop     func()
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &apiFixture{db: db}
	var requests int
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.NotFound(w, r) }))
	t.Cleanup(ghServer.Close)
	cfg := func() (store.Config, error) { return store.Config{Model: "m", Language: f.language}, nil }
	h := NewServer(db, &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client()}, cfg, nil)
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	addr, stop, err := ListenIn(ctx, h, "", state)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(state, "serve.json"))
	if err != nil {
		t.Fatal(err)
	}
	var info serveInfo
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	f.addr, f.token, f.state, f.cancel, f.stop = addr, info.Token, state, cancel, stop
	t.Cleanup(func() { cancel(); time.Sleep(20 * time.Millisecond) })
	_ = requests
	return f
}

func (f *apiFixture) request(t *testing.T, method, path, token, host, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+f.addr+path, strings.NewReader(body))
	req.Host = host
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	h := NewServer(f.db, &gh.Client{}, func() (store.Config, error) { return store.Config{Model: "m", Language: f.language}, nil }, nil)
	h.token = f.token
	h.addr = f.addr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestConfigEffectiveEndpoint(t *testing.T) {
	store.IsolateUserDirsForTest(t)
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
	f := newAPIFixture(t)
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
	if byKey["watch.max_jobs"].Value != "3" || byKey["watch.max_jobs"].Source != "default" {
		t.Errorf("max_jobs %#v", byKey["watch.max_jobs"])
	}
	if len(got.UnknownKeys) != 1 || got.UnknownKeys[0].Path != "modle" || got.UnknownKeys[0].Suggestion != "model" {
		t.Errorf("unknown_keys %#v, want modle -> model", got.UnknownKeys)
	}
}

func TestAuthAndHost(t *testing.T) {
	f := newAPIFixture(t)
	_, port, _ := strings.Cut(f.addr, ":")
	_ = port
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

func TestRefreshEndpointsReportClosedDatabase(t *testing.T) {
	f := newAPIFixture(t)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/status", "/api/jobs", "/api/pulls"} {
		w := f.request(t, http.MethodGet, path, "Bearer "+f.token, f.addr, "")
		if w.Code != http.StatusInternalServerError {
			t.Errorf("GET %s: got %d, want 500", path, w.Code)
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

func TestJobsReadTimeoutAndRecovery(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"jobs": []store.Job{{ID: 7}}})
	}))
	defer server.Close()

	client := &Client{base: server.URL, http: server.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*readTimeout)
	defer cancel()
	if _, err := client.Jobs(ctx); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("hung response: got %v, want deadline exceeded", err)
	}
	jobs, err := client.Jobs(context.Background())
	if err != nil || len(jobs) != 1 || jobs[0].ID != 7 {
		t.Fatalf("next read did not recover: jobs=%+v err=%v", jobs, err)
	}
}

func TestEnqueueAndClientError(t *testing.T) {
	f := newAPIFixture(t)
	invalidModel := f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"o/r#7","model":"provider/"}`)
	if invalidModel.Code != http.StatusBadRequest {
		t.Fatalf("enqueue with invalid model: %d %s", invalidModel.Code, invalidModel.Body.String())
	}
	unknownProvider := f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"o/r#7","model":"typo/model"}`)
	if unknownProvider.Code != http.StatusBadRequest {
		t.Fatalf("enqueue with unknown provider: %d %s", unknownProvider.Code, unknownProvider.Body.String())
	}
	w := f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"o/r#7","model":"m2","effort":"high","plan":"groups","timeout":"10m","full":true}`)
	if w.Code != 200 {
		t.Fatalf("enqueue %d %s", w.Code, w.Body.String())
	}
	var response struct {
		JobID int64 `json:"job_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode enqueue response: %v", err)
	}
	jobs, err := f.db.ListJobs(0)
	if err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("got %d jobs, want 1", len(jobs))
	}
	job := jobs[0]
	if response.JobID <= 0 || response.JobID != job.ID {
		t.Fatalf("response job ID %d, want stored job ID %d", response.JobID, job.ID)
	}
	if job.Kind != store.JobKindQueued || job.Repo != "o/r" || job.Number != 7 {
		t.Fatalf("got %s job for %s#%d, want queued job for o/r#7", job.Kind, job.Repo, job.Number)
	}
	type queuedRequest struct {
		Model   string `json:"model"`
		Effort  string `json:"effort"`
		Plan    string `json:"plan"`
		Timeout string `json:"timeout"`
		Full    bool   `json:"full"`
	}
	var got queuedRequest
	if err := json.Unmarshal([]byte(job.Request), &got); err != nil {
		t.Fatalf("decode queued request: %v", err)
	}
	want := queuedRequest{Model: "m2", Effort: "high", Plan: "groups", Timeout: "10m", Full: true}
	if got != want {
		t.Fatalf("queued request = %+v, want %+v", got, want)
	}
	w = f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"bad"}`)
	if w.Code != 400 {
		t.Fatalf("invalid ref %d", w.Code)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EnqueueJob(context.Background(), "bad", "", "", "", "", "", false); err == nil {
		t.Fatal("client accepted invalid")
	} else {
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 400 {
			t.Fatalf("error %#v", err)
		}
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

func TestStatusTracksSchemaChangesAfterStartup(t *testing.T) {
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	checkStatus := func(want int) {
		t.Helper()
		status, err := client.Status(context.Background())
		if err != nil || status.SchemaVersion != want {
			t.Fatalf("status schema = %d, %v; want %d", status.SchemaVersion, err, want)
		}
	}
	checkStatus(store.SchemaVersion)

	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.ToSlash(filepath.Join(cache, "state", "margo.db"))
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(path, "/"), RawQuery: "mode=rw"}
	external, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	newVersion := store.SchemaVersion + 1
	if _, err := external.Exec(`UPDATE schema_version SET version = ?`, newVersion); err != nil {
		t.Fatal(err)
	}
	checkStatus(newVersion)
}

func TestStatusWithoutHealthProviderOmitsHealth(t *testing.T) {
	f := newAPIFixture(t)
	response := f.request(t, http.MethodGet, "/api/status", "Bearer "+f.token, f.addr, "")
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || fields["health"] != nil {
		t.Fatalf("legacy status: code=%d, body=%s", response.Code, response.Body.String())
	}
}

func TestStatusLanguageAndDraftDropPreview(t *testing.T) {
	f := newAPIFixture(t)
	f.language = "en"
	w := f.request(t, "GET", "/api/status", "Bearer "+f.token, f.addr, "")
	if w.Code != 200 {
		t.Fatalf("status %d", w.Code)
	}
	var status Status
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Language != "en" || status.SchemaVersion != store.SchemaVersion {
		t.Fatalf("status %#v", status)
	}
	if status.Version != buildVersion {
		t.Fatalf("status build version = %q, want %q", status.Version, buildVersion)
	}
	d := store.Draft{ID: "draft-drop", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Model: "m", Language: "en", Findings: []finding.Finding{{ID: "keep", Kind: finding.KindBug, Title: "keep", Path: "a.go", StartLine: 1, EndLine: 1, Inline: true}, {ID: "drop", Kind: finding.KindBug, Title: "drop", Path: "a.go", StartLine: 2, EndLine: 2, Inline: true}}}
	if err := f.db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	w = f.request(t, "GET", "/api/drafts/draft-drop?drop=drop", "Bearer "+f.token, f.addr, "")
	if w.Code != 200 {
		t.Fatalf("preview %d %s", w.Code, w.Body.String())
	}
	var response struct {
		Preview string `json:"preview"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	notPosted := response.Preview[strings.Index(response.Preview, "Not posted:"):]
	if !strings.Contains(notPosted, "- drop: dropped") {
		t.Fatalf("drop preview %s", response.Preview)
	}
	inlineSection := response.Preview[strings.Index(response.Preview, "Inline comments:"):strings.Index(response.Preview, "Not posted:")]
	if strings.Contains(inlineSection, `<!-- margo {"id":"drop"}`) {
		t.Fatalf("dropped inline comment still present %s", response.Preview)
	}
	f.language = ""
	w = f.request(t, "GET", "/api/status", "Bearer "+f.token, f.addr, "")
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Language != "zh" {
		t.Fatalf("fallback language %#v", status)
	}
	f.language = "en"
	w = f.request(t, "GET", "/api/drafts/draft-drop?drop=missing", "Bearer "+f.token, f.addr, "")
	if w.Code != 400 {
		t.Fatalf("unknown drop %d", w.Code)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	_, preview, err := client.DraftPreview(context.Background(), "draft-drop", []string{"drop"})
	if err != nil || preview == "" {
		t.Fatalf("client preview %q %v", preview, err)
	}
	_, token, err := f.db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := f.db.BeginPublish(d.ID, token, store.PublishIntent{Dropped: []string{"drop"}})
	if err != nil {
		t.Fatal(err)
	}
	_, recoveredPreview, err := client.DraftPreview(context.Background(), d.ID, []string{"keep"})
	if err != nil || recoveredPreview != preview {
		t.Fatalf("recovery preview should use the original publish selection: %q, %v", recoveredPreview, err)
	}
	if err := f.db.MarkPublishRejected422(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.CancelPublish(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	_, retryPreview, err := client.DraftPreview(context.Background(), d.ID, nil)
	if err != nil || retryPreview != preview {
		t.Fatalf("fresh preview should default to saved exclusions: %q, %v", retryPreview, err)
	}
	_, retryPreview, err = client.DraftPreview(context.Background(), d.ID, []string{})
	if err != nil || retryPreview == preview || strings.Contains(retryPreview, "- drop: dropped") {
		t.Fatalf("explicit empty drops should override the saved exclusions: %q, %v", retryPreview, err)
	}
}

func TestDraftsCacheIsolatesPostedRechecks(t *testing.T) {
	f := newAPIFixture(t)
	draft := store.Draft{ID: "posted-recheck", Owner: "o", Repo: "r", Number: 7,
		RetryDrops: []string{"f1"},
		Findings:   []finding.Finding{{ID: "f1", Kind: finding.KindBug, Severity: finding.SeverityHigh}}}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	if err := f.db.MarkDraftPosted(draft.ID, store.PostRecord{
		Rechecks:          []finding.Recheck{{ID: "old", Status: finding.RecheckOpen, Note: "still open"}},
		RecheckCommentIDs: map[string]int64{"old": 42},
	}); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		drafts, err := client.Drafts(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(drafts) != 1 || drafts[0].PostedReviewID == 0 && drafts[0].Status != store.DraftPosted || client.draftsETag == "" {
			t.Fatalf("unexpected cache state: drafts=%#v etag=%q", drafts, client.draftsETag)
		}
		if drafts[0].FindingCounts["high"] != 1 || len(drafts[0].RetryDrops) != 1 || drafts[0].RetryDrops[0] != "f1" {
			t.Fatalf("summary snapshot changed through a previous result: %#v", drafts[0])
		}
		drafts[0].FindingCounts["high"] = 99
		drafts[0].RetryDrops[0] = "edited"
	}
}

func TestPostedDraftPreviewUsesPublishedDrops(t *testing.T) {
	f := newAPIFixture(t)
	draft := store.Draft{ID: "posted-drop", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Language: "en", Findings: []finding.Finding{
		{ID: "high", Kind: finding.KindBug, Severity: finding.SeverityHigh, Title: "high", Path: "a.go", StartLine: 1, EndLine: 1, Inline: true},
		{ID: "low", Kind: finding.KindBug, Severity: finding.SeverityLow, Title: "low", Path: "a.go", StartLine: 2, EndLine: 2, Inline: true},
	}}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	record := store.PostRecord{ReviewID: 1, PostedAt: time.Now(), Dropped: []string{"high"}, Verdict: "approved"}
	if err := f.db.MarkDraftPosted(draft.ID, record); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	for _, requestedDrops := range [][]string{nil, {"low"}} {
		_, preview, err := client.DraftPreview(context.Background(), draft.ID, requestedDrops)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(preview, "\nReview: approved\n") ||
			!strings.Contains(preview, "- high: dropped") ||
			!strings.Contains(preview, `<!-- margo {"id":"low",`) ||
			strings.Contains(preview, `<!-- margo {"id":"high",`) {
			t.Fatalf("preview for requested drops %v did not match the posted review:\n%s", requestedDrops, preview)
		}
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

	h := NewServer(nil, &gh.Client{BaseURL: github.URL, HTTP: github.Client(), Token: "service-token"}, nil, nil)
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
	t.Cleanup(server.Close)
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

	snap, err := client.Config(context.Background())
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError || snap.Path != path {
		t.Fatalf("config load: path=%q err=%v, want %q and HTTP 500", snap.Path, err, path)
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

func TestDraftPostingLeaseSurvivesAPIAndExpiresInCache(t *testing.T) {
	f := newAPIFixture(t)
	ctx := context.Background()
	d := store.Draft{ID: "external-post", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := f.db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := f.db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.BeginPublish(d.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	checkList := func(posting bool) {
		t.Helper()
		drafts, err := client.Drafts(ctx)
		if err != nil || len(drafts) != 1 || drafts[0].Posting != posting || !drafts[0].HasPublishIntent {
			t.Fatalf("drafts with posting=%v: %#v, %v", posting, drafts, err)
		}
	}
	checkList(true)
	checkList(true)
	preview, _, err := client.DraftPreview(ctx, d.ID, nil)
	if err != nil || !preview.Posting {
		t.Fatalf("active lease in preview: %#v, %v", preview, err)
	}

	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.ToSlash(filepath.Join(cache, "state", "margo.db"))
	u := url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(path, "/"), RawQuery: "mode=rw"}
	external, err := sql.Open("sqlite", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	version, _ := f.db.TableVersion("drafts_version")
	if _, err := external.Exec(`UPDATE drafts SET posting_at = ? WHERE id = ?`, time.Now().Add(-6*time.Minute).UnixMilli(), d.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := external.Exec(`UPDATE service_state SET value = ? WHERE key = 'drafts_version'`, version); err != nil {
		t.Fatal(err)
	}
	checkList(false)
	preview, _, err = client.DraftPreview(ctx, d.ID, nil)
	if err != nil || preview.Posting || preview.PublishIntent == nil {
		t.Fatalf("expired lease in preview: %#v, %v", preview, err)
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
	handler := NewServer(f.db, &gh.Client{BaseURL: github.URL, HTTP: github.Client()}, func() (store.Config, error) { return store.Config{}, nil }, nil)
	server := httptest.NewServer(handler.mux)
	defer server.Close()
	client := &Client{base: server.URL, http: server.Client()}
	draft := store.Draft{ID: "partial-receipt", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h", Findings: []finding.Finding{
		{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug", Inline: true},
	}}
	if err := f.db.SaveDraft(&draft); err != nil {
		t.Fatal(err)
	}
	for _, reconcile := range []bool{false, true} {
		var intentID string
		if reconcile {
			loaded, err := f.db.LoadDraft(draft.ID)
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
	d := store.Draft{ID: "cancelled-intent", Owner: "o", Repo: "r", Number: 7, HeadSHA: "h"}
	if err := f.db.SaveDraft(&d); err != nil {
		t.Fatal(err)
	}
	_, token, err := f.db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := f.db.BeginPublish(d.ID, token, store.PublishIntent{})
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
	if err := f.db.CancelPublish(d.ID, token, intent.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.ReleaseDraft(d.ID, token); err != nil {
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
	_, token, err = f.db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.BeginPublish(d.ID, token, store.PublishIntent{}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	refused()
}

func TestConfigAndMetricsEndpoints(t *testing.T) {
	cleanupCfg := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(cleanupCfg)
	initial := store.DefaultConfig()
	initial.Model = "m"
	if err := store.SaveConfig(initial); err != nil {
		t.Fatal(err)
	}
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := client.Config(context.Background())
	if err != nil || snap.Config.Model != "m" {
		t.Fatalf("get config %#v %v", snap, err)
	}

	next := store.DefaultConfig()
	next.Model = "claude-sonnet"
	next.Effort = "high"
	next.Language = "ja"
	next.Plan = "groups"
	next.Concurrency = 4
	next.Watch.AutoPost = true
	next.Watch.Limits.PerHour = 8
	next.Watch.Limits.PerDay = 50
	next.GitHub.User = "new-account"
	next.Repos = []store.RepoConfig{
		{Name: " o/r ", Path: " /tmp/r ", Watch: true},
		{Name: "acme/widget", Path: "", Watch: false, Model: "claude-opus"},
	}
	saved, err := client.SaveConfig(context.Background(), next, snap.Revision)
	if err != nil {
		t.Fatalf("save config %v", err)
	}
	if snap.Revision == "" || saved.Revision == snap.Revision || !saved.RestartRequired || saved.ActiveGitHubUser != "" {
		t.Fatalf("unexpected config metadata: before=%#v after=%#v", snap, saved)
	}
	if got, err := client.Config(context.Background()); err != nil || got.Revision != saved.Revision || !got.RestartRequired || got.Config.GitHub.User != "new-account" {
		t.Fatalf("get changed config %#v %v", got, err)
	}
	var conflict *Error
	if _, err := client.SaveConfig(context.Background(), initial, snap.Revision); !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
		t.Fatalf("save with stale revision: got %v, want 409", err)
	}
	if _, err := client.SaveConfig(context.Background(), initial, ""); !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
		t.Fatalf("save without revision: got %v, want 409", err)
	}
	loaded, err := store.LoadConfig()
	if err != nil || loaded.Model != "claude-sonnet" || loaded.Plan != "groups" || loaded.Language != "ja" || !loaded.Watch.AutoPost || loaded.Watch.Limits.PerHour != 8 || len(loaded.Repos) != 2 || loaded.Repos[0].Path != "/tmp/r" || loaded.Repos[0].Name != "o/r" || loaded.Repos[1].Model != "claude-opus" {
		t.Fatalf("loaded config %#v %v", loaded, err)
	}

	bad := next
	bad.Language = "fr"
	if _, err := client.SaveConfig(context.Background(), bad, saved.Revision); err == nil {
		t.Fatal("expected validation error for bad language")
	}
	badPlan := next
	badPlan.Plan = "fixed"
	if _, err := client.SaveConfig(context.Background(), badPlan, saved.Revision); err == nil {
		t.Fatal("expected validation error for fixed plan")
	}
	badRepo := next
	badRepo.Repos = []store.RepoConfig{{Name: "o/r", Path: "", Watch: true}}
	if _, err := client.SaveConfig(context.Background(), badRepo, saved.Revision); err == nil {
		t.Fatal("expected validation error for watched repo without path")
	}

	// Enqueue a queued job (not yet run) — must not inflate ByModel/ByRepo runs.
	if _, err := f.db.EnqueueJob(store.JobKindQueued, "z/queued", 99, "", ""); err != nil {
		t.Fatal(err)
	}

	logDir := t.TempDir()
	usageJSON := `{"total":{"uncached_input":1000,"cache_read":3000,"cache_write":200,"output":400,"reasoning":100},"cache_hit_rate":0.714}`
	if err := os.WriteFile(filepath.Join(logDir, "usage.json"), []byte(usageJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	jobID, err := f.db.StartDirectJob("o/r", 12, "")
	if err != nil {
		t.Fatal(err)
	}
	modelName := "claude-sonnet"
	if err := f.db.UpdateJob(jobID, store.JobUpdate{Model: &modelName, LogDir: &logDir}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishJob(jobID, store.JobStatusDone, ""); err != nil {
		t.Fatal(err)
	}
	writeJobUsageColumns(t, jobID, store.JobUsage{UncachedInput: 1000, CacheRead: 3000, CacheWrite: 200, Output: 400, Reasoning: 100})

	metrics, err := client.Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if metrics.TotalJobs != 2 || metrics.DoneJobs != 1 || metrics.QueuedJobs != 1 || metrics.Usage.CacheRead != 3000 || metrics.Usage.Output != 400 || len(metrics.ByModel) != 1 || len(metrics.ByRepo) != 1 {
		t.Fatalf("metrics %#v", metrics)
	}
}

func TestJobsCacheIsolatesPublishWarnings(t *testing.T) {
	f := newAPIFixture(t)
	id, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "sha1", "")
	if err != nil {
		t.Fatal(err)
	}
	const warning = "Check GitHub before retrying"
	if err := f.db.FinishJobWithPublish(id, store.JobPublication{
		PublishStatus: store.JobPublishFailed, PublishWarnings: []string{warning},
	}); err != nil {
		t.Fatal(err)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		jobs, err := client.Jobs(context.Background())
		if err != nil || len(jobs) != 1 || len(jobs[0].PublishWarnings) != 1 || jobs[0].PublishWarnings[0] != warning {
			t.Fatalf("jobs call %d: %#v (err=%v)", i+1, jobs, err)
		}
		jobs[0].PublishWarnings[0] = "mutated locally"
	}
}

func TestStatusSummaryAndETag304Invalidation(t *testing.T) {
	f := newAPIFixture(t)
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 1, Title: "Open Tracked", Tracked: true, State: "open", UpdatedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 2, Title: "Closed Tracked", Tracked: true, State: "closed", UpdatedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 3, Title: "Open Untracked", Tracked: false, State: "open", UpdatedAt: &now}); err != nil {
		t.Fatal(err)
	}

	pulls1, err := client.Pulls(context.Background())
	if err != nil || len(pulls1) != 1 || pulls1[0].Number != 1 {
		t.Fatalf("pulls1 = %#v, err=%v", pulls1, err)
	}
	// Second call hits 304 Not Modified and returns an independent slice copy.
	pulls2, err := client.Pulls(context.Background())
	if err != nil || len(pulls2) != 1 || pulls2[0].Number != 1 {
		t.Fatalf("pulls2 = %#v, err=%v", pulls2, err)
	}
	pulls2[0].Title = "mutated locally"
	pulls3, err := client.Pulls(context.Background())
	if err != nil || pulls3[0].Title != "Open Tracked" {
		t.Fatalf("client 304 cache leaked slice mutation: %#v", pulls3)
	}

	// Mutating pulls invalidates ETag immediately.
	if err := f.db.UpsertPull(store.Pull{Repo: "o/r", Number: 4, Title: "Second Open", Tracked: true, State: "open", UpdatedAt: &now}); err != nil {
		t.Fatal(err)
	}
	pulls4, err := client.Pulls(context.Background())
	if err != nil || len(pulls4) != 2 {
		t.Fatalf("expected 2 open tracked pulls after upsert, got %#v (err=%v)", pulls4, err)
	}

	// Jobs & Drafts 304 + invalidation on mutation.
	id1, err := f.db.EnqueueJob(store.JobKindWatch, "o/r", 1, "sha1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.db.ClaimNextJob(now, true); err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishJob(id1, store.JobStatusDone, ""); err != nil {
		t.Fatal(err)
	}
	st, err := client.Status(context.Background())
	if err != nil || st.Jobs[store.JobStatusDone] != 1 || st.Watch.Hour != 1 || st.Watch.Day != 1 {
		t.Fatalf("unexpected status summary: %#v (err=%v)", st, err)
	}
	jobsA, err := client.Jobs(context.Background())
	if err != nil || len(jobsA) != 1 {
		t.Fatalf("jobsA = %#v (err=%v)", jobsA, err)
	}
	jobsB, err := client.Jobs(context.Background())
	if err != nil || len(jobsB) != 1 {
		t.Fatalf("jobsB = %#v (err=%v)", jobsB, err)
	}
	if _, err := f.db.EnqueueJob(store.JobKindQueued, "o/r", 4, "sha4", ""); err != nil {
		t.Fatal(err)
	}
	jobsC, err := client.Jobs(context.Background())
	if err != nil || len(jobsC) != 2 {
		t.Fatalf("expected 2 jobs after enqueue, got %#v (err=%v)", jobsC, err)
	}
}
