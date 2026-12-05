package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	h := NewServer(db, &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client()}, cfg)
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
	h := NewServer(f.db, &gh.Client{}, func() (store.Config, error) { return store.Config{Model: "m", Language: f.language}, nil })
	h.token = f.token
	h.addr = f.addr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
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

func TestEnqueueAndClientError(t *testing.T) {
	f := newAPIFixture(t)
	w := f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"o/r#7","model":"m2","timeout":"10m"}`)
	if w.Code != 200 {
		t.Fatalf("enqueue %d %s", w.Code, w.Body.String())
	}
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Kind != store.JobKindQueued || !strings.Contains(jobs[0].Request, "m2") && strings.Contains(jobs[0].Request, "10m") {
		t.Fatalf("jobs %#v", jobs)
	}
	w = f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"bad"}`)
	if w.Code != 400 {
		t.Fatalf("invalid ref %d", w.Code)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EnqueueJob(context.Background(), "bad", "", "", "", "", false); err == nil {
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

func TestConfigAndMetricsEndpoints(t *testing.T) {
	cleanupCfg := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(cleanupCfg)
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
	next.Repos = []store.RepoConfig{
		{Name: " o/r ", Path: " /tmp/r ", Watch: true},
		{Name: "acme/widget", Path: "", Watch: false, Model: "claude-opus"},
	}
	if _, err := client.SaveConfig(context.Background(), next); err != nil {
		t.Fatalf("save config %v", err)
	}
	loaded, err := store.LoadConfig()
	if err != nil || loaded.Model != "claude-sonnet" || loaded.Plan != "groups" || loaded.Language != "ja" || !loaded.Watch.AutoPost || loaded.Watch.Limits.PerHour != 8 || len(loaded.Repos) != 2 || loaded.Repos[0].Path != "/tmp/r" || loaded.Repos[0].Name != "o/r" || loaded.Repos[1].Model != "claude-opus" {
		t.Fatalf("loaded config %#v %v", loaded, err)
	}

	bad := next
	bad.Language = "fr"
	if _, err := client.SaveConfig(context.Background(), bad); err == nil {
		t.Fatal("expected validation error for bad language")
	}
	badPlan := next
	badPlan.Plan = "fixed"
	if _, err := client.SaveConfig(context.Background(), badPlan); err == nil {
		t.Fatal("expected validation error for fixed plan")
	}
	badRepo := next
	badRepo.Repos = []store.RepoConfig{{Name: "o/r", Path: "", Watch: true}}
	if _, err := client.SaveConfig(context.Background(), badRepo); err == nil {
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

	metrics, err := client.Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if metrics.TotalJobs != 2 || metrics.DoneJobs != 1 || metrics.QueuedJobs != 1 || metrics.Usage.CacheRead != 3000 || metrics.Usage.Output != 400 || len(metrics.ByModel) != 1 || len(metrics.ByRepo) != 1 {
		t.Fatalf("metrics %#v", metrics)
	}
}
