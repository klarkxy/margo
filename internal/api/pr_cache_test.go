package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Exercise the client, authenticated mux and real journal without a listener.
type prCacheTransport struct {
	h    *Handler
	body string
}

func (tr *prCacheTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	tr.h.ServeHTTP(w, r)
	tr.body = w.Body.String()
	return w.Result(), nil
}

func TestPRCache(t *testing.T) {
	e := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	art, err := review.NewArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	defer art.Close()
	const model = "gateway/model:fast"
	metrics := review.RunMetrics{
		SchemaVersion: review.MetricsSchemaVersion,
		Directions:    []review.DirectionMetrics{{Focus: "private-prompt"}},
		Agents: []review.AgentMetrics{
			{Name: "private-name", Kind: "reviewer", Model: model, Turns: 3,
				CacheDrops: []review.CacheDrop{{Cause: "private-cause"}},
				PromptReuse: review.PromptReuse{
					First: review.InputBucket{Input: 80, Read: 8}, PriorSized: review.InputBucket{Input: 80, Read: 65},
					Growth: review.InputBucket{Input: 20, Read: 12}, Unpaired: review.InputBucket{Input: 50, Read: 38},
				}},
			{Kind: "reviewer", Model: "other-model", Turns: 1,
				PromptReuse: review.PromptReuse{First: review.InputBucket{Input: 400, Read: 390}}},
			{Kind: "reviewer", Model: model, Turns: 2, CacheDrops: make([]review.CacheDrop, 2),
				PromptReuse: review.PromptReuse{
					First: review.InputBucket{Input: 20, Read: 10}, PriorSized: review.InputBucket{Input: 5, Read: 3},
					Growth: review.InputBucket{Input: 5, Read: 1},
				}},
			{Kind: "planner", Model: model, Turns: 1,
				PromptReuse: review.PromptReuse{First: review.InputBucket{Input: 340, Read: 273}}},
			{Kind: "survey", Turns: 4, Turn1CacheHitRate: 0.9},
		},
	}
	if err := art.WriteJSON("metrics.json", metrics); err != nil {
		t.Fatal(err)
	}

	key := state.NewPRKey("acme", "app", 7)
	when := e.Clock.Now().Add(-time.Hour)
	record := func(id, pr, login, dir string, u *state.Usage) {
		t.Helper()
		when = when.Add(time.Second)
		for _, ev := range []state.AttemptEvent{
			{Ev: state.EvStarted, At: when, ID: id, PR: pr, Head: "abc", Trigger: "manual", Login: login},
			{Ev: state.EvFinished, At: when, ID: id, PR: pr, Outcome: state.OutcomeSucceeded,
				Usage: u, LogDir: dir, Error: "private-error", Model: "private-journal-model"},
		} {
			if err := e.Store.AppendAttempt(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	u := &state.Usage{UncachedInput: 3, CacheRead: 800, CacheWrite: 197, Output: 888, Reasoning: 100}
	record("old", key.String(), "ME", art.Dir, u)
	for i := range 45 {
		record(fmt.Sprintf("missing-%d", i), key.String(), "me", "", nil)
	}
	record("no-input", key.String(), "me", "", &state.Usage{Output: 50})
	record("write-only", key.String(), "me", "", &state.Usage{CacheWrite: 10})
	record("foreign", key.String(), "someone", art.Dir, u)
	record("mixed", key.String(), "me", art.Dir, u)
	if err := e.Store.AppendAttempt(state.AttemptEvent{Ev: state.EvPublished, ID: "mixed", At: when,
		Publish: &state.Publication{Account: "someone", Status: "posted"}}); err != nil {
		t.Fatal(err)
	}
	record("legacy-1", key.String(), "", art.Dir, u)
	record("unrelated", "acme/app#8", "me", art.Dir, u)
	e.Watcher.Results = append(e.Watcher.Results, enginetest.PullResult(key.FullName(), key.Owner, key.Repo))
	e.Start()
	e.ReleasePoll()

	h := NewServer(Backend{Engine: e.Engine, StateDir: e.Dir, Config: func() (store.Config, error) { return e.Cfg, nil }})
	h.addr, h.token = "localhost:1234", "test"
	c := NewClient("http://"+h.addr, h.token)
	tr := &prCacheTransport{h: h}
	c.http = &http.Client{Transport: tr}
	check := func(id string, want PRCacheDetail) {
		t.Helper()
		got, err := c.PRCache(t.Context(), key, id)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("attempt %q: got %+v, %v, want %+v", id, got, err, want)
		}
		for _, private := range []string{"private-", "review_login", "log_dir", "someone", "ME", filepath.Base(art.Dir)} {
			if strings.Contains(tr.body, private) {
				t.Fatalf("unexpected private field in response: %s", tr.body)
			}
		}
	}
	tl, err := c.Timeline(t.Context(), key, "")
	if err != nil || tl.Before == "" {
		t.Fatalf("expected more than one page: %+v, %v", tl, err)
	}
	check("", PRCacheDetail{PR: key.String(), Attempts: 48, Reported: 2, Input: 1010, Read: 800, Write: 207})
	check("missing-0", PRCacheDetail{PR: key.String(), AttemptID: "missing-0", Attempts: 1})
	check("no-input", PRCacheDetail{PR: key.String(), AttemptID: "no-input", Attempts: 1})
	want := PRCacheDetail{PR: key.String(), AttemptID: "old", Attempts: 1, Reported: 1, Input: 1000, Read: 800, Write: 197,
		Stages: []PRCacheStage{
			{Kind: "reviewer", Model: model, Turns: 5, Drops: 3, Input: 260, Read: 137,
				FirstInput: 100, FirstRead: 18, PriorInput: 85, PriorRead: 68, GrowthInput: 25, GrowthRead: 13},
			{Kind: "reviewer", Model: "other-model", Turns: 1, Input: 400, Read: 390, FirstInput: 400, FirstRead: 390},
			{Kind: "planner", Model: model, Turns: 1, Input: 340, Read: 273, FirstInput: 340, FirstRead: 273},
		}}
	check("old", want)
	hidden := func(id string) {
		t.Helper()
		var failure *Error
		_, err := c.PRCache(t.Context(), key, id)
		if !errors.As(err, &failure) || failure.Status != http.StatusNotFound || failure.Message != "not found" {
			t.Fatalf("attempt %q should be indistinguishable from missing: %s, %v", id, tr.body, err)
		}
	}
	for _, id := range []string{"unknown", "foreign", "mixed", "legacy-1", "unrelated", art.Dir, "old&path=anything"} {
		hidden(id)
	}
	h.github = &gh.Client{User: "someone"}
	hidden("")
	hidden("old")
	h.github = nil

	if err := os.Remove(filepath.Join(art.Dir, "metrics.json")); err != nil {
		t.Fatal(err)
	}
	want.Stages = nil
	check("old", want)
}

func TestPRCacheMetricsBoundary(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	logs := filepath.Join(cache, "logs")
	run := filepath.Join(logs, "run")
	const sample = `{"agents":[{"kind":"survey","turns":1,"prompt_reuse":{"unpaired":{"input":7,"cache_read":2}}}]}`
	write := func(dir, data string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "metrics.json"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{logs, filepath.Join(cache, "logs-other"), filepath.Join(run, "nested"), t.TempDir()} {
		write(dir, sample)
		if stages := prCacheStages(t.Context(), dir); len(stages) != 0 {
			t.Errorf("read metrics outside a run: %s", dir)
		}
	}
	write(run, sample)
	if got := prCacheStages(t.Context(), run); len(got) != 1 || got[0] != (PRCacheStage{Kind: "survey", Turns: 1, Input: 7, Read: 2}) {
		t.Fatalf("unpaired input should only affect totals: %+v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if readPRCacheMetrics(ctx, run) != nil {
		t.Error("read canceled metrics")
	}

	for _, tc := range []struct{ name, data string }{
		{"malformed", sample + "private-error"},
		{"oversize", sample + strings.Repeat(" ", maxPRCacheMetricsBytes)},
		{"unknown schema", `{"schema_version":"other",` + sample[1:]},
		{"old", `{"agents":[{"kind":"reviewer","turns":1,"turn1_cache_hit_rate":1}]}`},
		{"invalid bucket", strings.Replace(sample, `"input":7`, `"input":1`, 1)},
		{"unsafe kind", strings.Replace(sample, "survey", "private-prompt", 1)},
		{"unsafe model", strings.Replace(sample, `"turns"`, `"model":"../private","turns"`, 1)},
		{"credential", strings.Replace(sample, `"turns"`, `"model":"sk-`+strings.Repeat("x", 18)+`","turns"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write(run, tc.data)
			if got := prCacheStages(t.Context(), run); len(got) != 0 {
				t.Fatalf("unexpected stages: %+v", got)
			}
		})
	}
}

func TestPRCacheRejectsLinks(t *testing.T) {
	for _, component := range []string{"cache", "logs", "run", "metrics.json"} {
		t.Run(component, func(t *testing.T) {
			base := t.TempDir()
			cache := filepath.Join(base, "cache")
			t.Cleanup(store.SetCacheDirForTest(cache))
			run := filepath.Join(cache, "logs", "run")
			name := filepath.Join(run, "metrics.json")
			link := map[string]string{
				"cache": cache, "logs": filepath.Dir(run), "run": run, "metrics.json": name,
			}[component]
			target := filepath.Join(base, "elsewhere")
			realFile := target + strings.TrimPrefix(name, link)
			for _, dir := range []string{filepath.Dir(link), filepath.Dir(realFile)} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(realFile, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				if runtime.GOOS != "windows" {
					t.Fatal(err)
				}
				if component == "metrics.json" {
					t.Skipf("file symlink unavailable: %v", err)
				}
				// A directory junction needs no symlink privilege on Windows.
				if out, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
					t.Fatalf("create junction: %v: %s", err, out)
				}
			}
			if readPRCacheMetrics(t.Context(), run) != nil {
				t.Fatal("read metrics through a link")
			}
		})
	}
}

func TestPRCacheRejectsInvalidRequest(t *testing.T) {
	h := &Handler{mux: http.NewServeMux()}
	h.registerWorkbench()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	h.mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/pulls/acme/app/1/cache", nil))
	if w.Body.Len() != 0 {
		t.Fatal("returned data after cancellation")
	}
	for _, path := range []string{"0/cache", "1/cache?path=logs", "1/cache?attempt_id=a&attempt_id=b", "1/cache?attempt_id=%zz"} {
		r := httptest.NewRequest(http.MethodGet, "/api/pulls/acme/app/"+path, nil)
		w := httptest.NewRecorder()
		h.mux.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("unexpected response %d for %s", w.Code, path)
		}
	}
}

func TestPRCacheMultiColonModelAndZeroInputTurns(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	t.Cleanup(store.SetCacheDirForTest(cache))
	run := filepath.Join(cache, "logs", "multi-colon")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	model := "ft:gpt-4o-mini:acme:review:abc123"
	payload := `{"schema_version":"` + review.MetricsSchemaVersion + `","agents":[` +
		`{"kind":"reviewer","model":"` + model + `","turns":2,"prompt_reuse":{"first":{"input":100,"cache_read":40}}},` +
		`{"kind":"reviewer","model":"` + model + `","turns":3,"prompt_reuse":{}},` +
		`{"kind":"survey","model":"` + model + `","turns":1,"prompt_reuse":{}}` +
		`]}`
	if err := os.WriteFile(filepath.Join(run, "metrics.json"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	got := prCacheStages(t.Context(), run)
	if len(got) != 1 || got[0] != (PRCacheStage{Kind: "reviewer", Model: model, Turns: 5, Input: 100, Read: 40, FirstInput: 100, FirstRead: 40}) {
		t.Fatalf("stages = %+v", got)
	}
}

func TestPRCacheMixedCaseJournalPRIncludedInSummary(t *testing.T) {
	e := enginetest.New(t, enginetest.Options{NoAutoStart: true})
	key := state.NewPRKey("acme", "app", 7)
	when := e.Clock.Now().Add(-time.Hour)
	for _, ev := range []state.AttemptEvent{
		{Ev: state.EvStarted, At: when, ID: "mixed-case", PR: "Acme/App#7", Head: "abc", Trigger: "manual", Login: "me"},
		{Ev: state.EvFinished, At: when.Add(time.Second), ID: "mixed-case", PR: "Acme/App#7", Outcome: state.OutcomeSucceeded,
			Usage: &state.Usage{UncachedInput: 20, CacheRead: 80}},
	} {
		if err := e.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	e.Watcher.Results = append(e.Watcher.Results, enginetest.PullResult(key.FullName(), key.Owner, key.Repo))
	e.Start()
	e.ReleasePoll()

	h := NewServer(Backend{Engine: e.Engine, StateDir: e.Dir, Config: func() (store.Config, error) { return e.Cfg, nil }})
	h.addr, h.token = "localhost:1234", "test"
	c := NewClient("http://"+h.addr, h.token)
	c.http = &http.Client{Transport: &prCacheTransport{h: h}}

	sum, err := c.PRCache(t.Context(), key, "")
	if err != nil {
		t.Fatalf("summary err=%v", err)
	}
	if sum.Attempts != 1 || sum.Reported != 1 || sum.Input != 100 || sum.Read != 80 {
		t.Fatalf("mixed-case PR missing from summary: %+v", sum)
	}
}
