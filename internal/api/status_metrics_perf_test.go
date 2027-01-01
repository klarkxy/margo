package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestStatusAndAlertsWhileActorBusy(t *testing.T) {
	f := newAPIFixtureOpts(t, enginetest.Options{}, stubRepoInfo{})
	f.harness.Barrier()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- f.harness.Engine.BeginHandoffIf(t.Context(), func() error {
			close(entered)
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				return fmt.Errorf("status read waited for the actor")
			}
			return context.Canceled // Reject the handoff without draining.
		})
	}()
	defer close(release)
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("failed to occupy actor: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("actor did not start")
	}
	for _, path := range []string{"/api/status", "/api/alerts"} {
		w := f.request(t, "GET", path, "Bearer "+f.token, f.addr, "")
		var got Status
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		if path == "/api/status" && (got.SnapshotAt == nil || got.Attempts == nil) {
			t.Fatalf("missing published status: %s", w.Body)
		}
		select {
		case err := <-done:
			t.Fatalf("%s blocked: %v", path, err)
		default:
		}
	}
}

func TestStatusEndpointByteEquivalentParity(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	dayStart, _ := policy.DayWindow(now)
	f := newAPIFixtureOpts(t, enginetest.Options{
		NoAutoStart: true,
		Now:         now,
	}, stubRepoInfo{})

	appendEv := func(ev state.AttemptEvent) {
		t.Helper()
		if err := f.harness.Store.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Succeeded + posted (watch, within 1h, today tokens, mixed-case repo)
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-1", At: now.Add(-30 * time.Minute), PR: "OrgA/RepoAlpha#1", Head: "h1", Trigger: string(policy.TriggerWatch)})
	appendEv(state.AttemptEvent{Ev: state.EvFinished, ID: "a-1", At: now.Add(-25 * time.Minute), PR: "OrgA/RepoAlpha#1", Outcome: state.OutcomeSucceeded, DraftID: "d-1", Usage: &state.Usage{UncachedInput: 120, Output: 80}})
	appendEv(state.AttemptEvent{Ev: state.EvPublished, ID: "a-1", At: now.Add(-24 * time.Minute), DraftID: "d-1", Publish: &state.Publication{Status: "posted", ReviewID: 11}})

	// 2. Multi-day: started before today's midnight, finished after today's midnight (watch < 24h, today tokens, deferred -> skipped)
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-2", At: dayStart.Add(-10 * time.Minute), PR: "orgA/RepoBeta#2", Head: "h2", Trigger: string(policy.TriggerWatch)})
	appendEv(state.AttemptEvent{Ev: state.EvFinished, ID: "a-2", At: dayStart.Add(10 * time.Minute), PR: "orgA/RepoBeta#2", Outcome: state.OutcomeSucceeded, DraftID: "d-2", Publish: &state.Publication{Status: engine.PublicationDeferred, Reason: engine.ReasonRecheckPending}, Usage: &state.Usage{UncachedInput: 300}})
	appendEv(state.AttemptEvent{Ev: state.EvPublished, ID: "a-2", At: dayStart.Add(15 * time.Minute), DraftID: "d-2", Publish: &state.Publication{Status: "skipped", Reason: engine.ReasonHeadChanged}})

	// 3. Still deferred publication
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-3", At: now.Add(-3 * time.Hour), PR: "OrgA/RepoAlpha#3", Head: "h3", Trigger: string(policy.TriggerWatch)})
	appendEv(state.AttemptEvent{Ev: state.EvFinished, ID: "a-3", At: now.Add(-2 * time.Hour), PR: "OrgA/RepoAlpha#3", Outcome: state.OutcomeSucceeded, DraftID: "d-3", Publish: &state.Publication{Status: engine.PublicationDeferred, Reason: engine.ReasonRecheckPending}, Usage: &state.Usage{UncachedInput: 50}})

	// 4. Preflight failure (failed outcome, watch within 1h)
	appendEv(state.AttemptEvent{Ev: state.EvPreflightFailed, ID: "a-4", At: now.Add(-10 * time.Minute), PR: "OrgA/RepoAlpha#4", Head: "h4", Trigger: string(policy.TriggerWatch), Outcome: state.OutcomeFailed, ErrorClass: string(policy.ErrClassUnverified)})

	// 5. Manual trigger within 1h (excluded from Watch.Hour/Day, included in counts & DayTokens)
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-5", At: now.Add(-5 * time.Minute), PR: "OrgA/RepoAlpha#5", Head: "h5", Trigger: string(policy.TriggerManual)})
	appendEv(state.AttemptEvent{Ev: state.EvFinished, ID: "a-5", At: now.Add(-4 * time.Minute), PR: "OrgA/RepoAlpha#5", Outcome: state.OutcomeTimedOut, Usage: &state.Usage{Output: 45}})

	// 6. Old attempt (>24h ago, excluded from Watch and DayTokens, included in all-time counts)
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-6", At: now.Add(-48 * time.Hour), PR: "OrgA/RepoAlpha#6", Head: "h6", Trigger: string(policy.TriggerWatch)})
	appendEv(state.AttemptEvent{Ev: state.EvFinished, ID: "a-6", At: now.Add(-47 * time.Hour), PR: "OrgA/RepoAlpha#6", Outcome: state.OutcomeStopped, Usage: &state.Usage{UncachedInput: 999}})

	// 7. Unfinished in journal -> recovered as interrupted on startup
	appendEv(state.AttemptEvent{Ev: state.EvStarted, ID: "a-7", At: now.Add(-2 * time.Hour), PR: "OrgA/RepoAlpha#7", Head: "h7", Trigger: string(policy.TriggerWatch)})

	f.harness.Start()
	f.harness.Barrier()

	allAttempts := f.harness.Engine.Attempts("", 0)
	expectedJSONAt := func(base Status, at time.Time) ([]byte, Status) {
		t.Helper()
		expected := base
		dStart, nextDay := policy.DayWindow(at)
		counts := map[string]int{}
		publish := map[string]int{}
		var watchHour, watchDay int
		var dayTokens int64
		repoDayTokens := map[string]int64{}
		for _, a := range allAttempts {
			if a.Outcome == "" {
				counts["running"]++
			} else {
				counts[a.Outcome]++
			}
			if a.Publish != nil {
				publish[a.Publish.Status]++
			}
			if a.Trigger == policy.TriggerWatch {
				if at.Sub(a.StartedAt) < time.Hour {
					watchHour++
				}
				if at.Sub(a.StartedAt) < 24*time.Hour {
					watchDay++
				}
			}
			if a.Usage != nil {
				ts := a.FinishedAt
				if ts.IsZero() {
					ts = a.StartedAt
				}
				if !ts.Before(dStart) && ts.Before(nextDay) {
					if tok := a.Usage.Total(); tok > 0 {
						dayTokens += tok
						if k, err := state.ParsePRKey(a.PR); err == nil {
							repoDayTokens[k.FullName()] += tok
						}
					}
				}
			}
		}
		expected.Attempts = counts
		expected.Publish = publish
		expected.Watch.Hour = watchHour
		expected.Watch.Day = watchDay
		expected.Watch.DayTokens = dayTokens
		expected.Watch.RepoDayTokens = nil
		if len(repoDayTokens) > 0 {
			expected.Watch.RepoDayTokens = repoDayTokens
		}
		b, err := json.Marshal(expected)
		if err != nil {
			t.Fatal(err)
		}
		return b, expected
	}

	var (
		got      Status
		gotJSON  []byte
		wantJSON []byte
		expected Status
		reqTime  time.Time
		matched  bool
	)
	for range 3 {
		before := time.Now()
		w := f.request(t, "GET", "/api/status", "Bearer "+f.token, f.addr, "")
		after := time.Now()
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body %s", w.Code, w.Body.String())
		}
		got = Status{}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		wantBefore, expBefore := expectedJSONAt(got, before)
		wantAfter, _ := expectedJSONAt(got, after)
		if !bytes.Equal(wantBefore, wantAfter) {
			// Request straddled midnight or a 1h/24h watch-age threshold; retry.
			continue
		}
		var err error
		gotJSON, err = json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		wantJSON = wantBefore
		expected = expBefore
		reqTime = before
		matched = true
		break
	}
	if !matched {
		t.Fatal("GET /api/status repeatedly straddled a day or watch-age boundary")
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("GET /api/status JSON mismatch:\ngot  = %s\nwant = %s", gotJSON, wantJSON)
	}
	reqDayStart, _ := policy.DayWindow(reqTime)
	if reqDayStart.Equal(dayStart) && (got.Watch.DayTokens != expected.Watch.DayTokens || len(got.Watch.RepoDayTokens) == 0) {
		t.Fatalf("DayTokens = %d RepoDayTokens = %+v", got.Watch.DayTokens, got.Watch.RepoDayTokens)
	}
}

func TestMetricsEndpointWindowParityAndOutOfOrderCompletion(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	now := time.Date(2026, 12, 24, 13, 0, 0, 0, loc)
	f := newAPIFixtureOpts(t, enginetest.Options{
		NoAutoStart: true,
		Now:         now,
	}, stubRepoInfo{})

	appendPair := func(id, repo, model, outcome string, started, finished time.Time, tok int) {
		t.Helper()
		if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
			Ev: state.EvStarted, ID: id, At: started, PR: repo + "#1", Head: "h", Trigger: "watch",
		}); err != nil {
			t.Fatal(err)
		}
		if outcome != "" {
			if err := f.harness.Store.AppendAttempt(state.AttemptEvent{
				Ev: state.EvFinished, ID: id, At: finished, PR: repo + "#1", Outcome: outcome,
				Model: model, Usage: &state.Usage{UncachedInput: tok, Output: tok / 2},
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Older started attempt (10 days ago) that finishes inside today's active window.
	appendPair("a-old-start-recent-finish", "o/out-of-order", "m-ooo", state.OutcomeSucceeded,
		now.Add(-10*24*time.Hour), now.Add(-10*time.Minute), 120)
	// Nov 1 (53 days ago: all only)
	appendPair("a-old", "o/old", "m-old", state.OutcomeSucceeded,
		time.Date(2026, 11, 1, 10, 0, 0, 0, loc), time.Date(2026, 11, 1, 10, 1, 0, 0, loc), 6400)
	// Nov 28 (30d only)
	appendPair("a-30d", "o/30d", "m-30d", state.OutcomeSucceeded,
		time.Date(2026, 11, 28, 10, 0, 0, 0, loc), time.Date(2026, 11, 28, 10, 1, 0, 0, loc), 3200)
	// Dec 5 (month, 30d)
	appendPair("a-month", "o/month", "m-month", state.OutcomeSucceeded,
		time.Date(2026, 12, 5, 10, 0, 0, 0, loc), time.Date(2026, 12, 5, 10, 1, 0, 0, loc), 1600)
	// Dec 19 (7d, month, 30d)
	appendPair("a-7d", "o/7d", "m-7d", state.OutcomeSucceeded,
		now.Add(-5*24*time.Hour-time.Minute), now.Add(-5*24*time.Hour), 800)
	// Monday Dec 21 (week, 7d, month, 30d)
	appendPair("a-week", "o/week", "m-week", state.OutcomeSucceeded,
		time.Date(2026, 12, 21, 9, 59, 0, 0, loc), time.Date(2026, 12, 21, 10, 0, 0, 0, loc), 400)
	// Yesterday evening 18h ago (24h, week, 7d, month, 30d)
	appendPair("a-24h", "o/day", "m-day", state.OutcomeFailed,
		now.Add(-18*time.Hour-time.Minute), now.Add(-18*time.Hour), 200)
	// Today 2h ago
	appendPair("a-today", "o/today", "m-today", state.OutcomeSucceeded,
		now.Add(-2*time.Hour-time.Minute), now.Add(-2*time.Hour), 100)
	// Future (excluded from bounded ranges, included in all)
	appendPair("a-future", "o/future", "m-future", state.OutcomeSucceeded,
		now.Add(time.Second), now.Add(2*time.Second), 50)

	f.harness.Start()
	f.harness.Barrier()

	allAttempts := f.harness.Engine.Attempts("", 0)
	snap := f.harness.Engine.Snapshot()
	_, _, doc, docErr := readDoctorRaw()

	ranges := []string{
		MetricsRangeAll,
		MetricsRangeToday,
		MetricsRange24h,
		MetricsRangeWeek,
		MetricsRange7d,
		MetricsRangeMonth,
		MetricsRange30d,
	}
	for _, rng := range ranges {
		t.Run(rng, func(t *testing.T) {
			w := f.request(t, "GET", "/api/metrics?range="+rng, "Bearer "+f.token, f.addr, "")
			if w.Code != http.StatusOK {
				t.Fatalf("range %s status = %d body %s", rng, w.Code, w.Body.String())
			}
			name, since, until, ok := resolveMetricsWindow(rng, now)
			if !ok {
				t.Fatalf("resolveMetricsWindow(%q) failed", rng)
			}
			want := buildMetricsForWindow(allAttempts, snap, doc.Results, docErr, name, since, until)
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			var got Metrics
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(gotJSON, wantJSON) {
				t.Fatalf("range %s JSON mismatch:\ngot  = %s\nwant = %s", rng, gotJSON, wantJSON)
			}
			if rng == MetricsRangeToday {
				// Newest-start-first order: a-today started after a-old-start-recent-finish.
				if len(got.Recent) != 2 || got.Recent[0].AttemptID != "a-today" || got.Recent[1].AttemptID != "a-old-start-recent-finish" {
					t.Fatalf("today Recent order = %+v", got.Recent)
				}
			}
			if rng == MetricsRangeAll {
				etag := w.Header().Get("ETag")
				if etag == "" {
					t.Fatal("range=all missing ETag")
				}
				h := f.handler()
				// Populate cache on h first, then check 304.
				w1 := httptest.NewRecorder()
				req1 := httptest.NewRequest("GET", "http://"+f.addr+"/api/metrics?range=all", nil)
				req1.Host = f.addr
				req1.Header.Set("Authorization", "Bearer "+f.token)
				h.ServeHTTP(w1, req1)
				if gotETag := w1.Header().Get("ETag"); gotETag != etag {
					t.Fatalf("range=all cached ETag = %q, want %q", gotETag, etag)
				}
				req := httptest.NewRequest("GET", "http://"+f.addr+"/api/metrics?range=all", nil)
				req.Host = f.addr
				req.Header.Set("Authorization", "Bearer "+f.token)
				req.Header.Set("If-None-Match", etag)
				w304 := httptest.NewRecorder()
				h.ServeHTTP(w304, req)
				if w304.Code != http.StatusNotModified {
					t.Fatalf("range=all conditional GET = %d, want 304", w304.Code)
				}
			}
		})
	}
}

func TestMetricsAllETagTracksResponse(t *testing.T) {
	f := newAPIFixture(t)
	f.harness.Barrier()
	h := f.handler()
	get := func(tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "http://"+f.addr+"/api/metrics?range=all", nil)
		req.Header.Set("Authorization", "Bearer "+f.token)
		if tag != "" {
			req.Header.Set("If-None-Match", tag)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want || (want == http.StatusNotModified && w.Body.Len() != 0) {
			t.Fatalf("GET metrics with tag %q: status %d, want %d, body %s", tag, w.Code, want, w.Body)
		}
		return w
	}

	first := get("", http.StatusOK)
	tag := first.Header().Get("ETag")
	if tag == "" {
		t.Fatal("missing initial ETag")
	}
	// A discovery snapshot can advance between reads without changing metrics.
	before := f.harness.Engine.Snapshot().Version
	f.harness.ReleasePoll()
	if f.harness.Engine.Snapshot().Version <= before {
		t.Fatal("empty poll did not advance the snapshot")
	}
	for _, read := range []string{"after poll", "cache hit"} {
		w := get("", http.StatusOK)
		if !bytes.Equal(w.Body.Bytes(), first.Body.Bytes()) {
			t.Fatalf("%s changed the response: got %s, want %s", read, w.Body, first.Body)
		}
		if got := w.Header().Get("ETag"); got != tag {
			t.Errorf("%s ETag = %q, want %q for identical bytes", read, got, tag)
		}
	}
	get(tag, http.StatusNotModified)

	// Doctor results can change independently of the engine snapshot.
	if err := store.SaveDoctorState(store.DoctorState{Results: []store.DoctorResult{{Model: "m", ToolsOK: true}}}); err != nil {
		t.Fatal(err)
	}
	changed := get(tag, http.StatusOK)
	next := changed.Header().Get("ETag")
	var m Metrics
	if err := json.Unmarshal(changed.Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if next == "" || next == tag || len(m.Doctor) != 1 || !m.Doctor[0].ToolsOK {
		t.Fatalf("doctor update: ETag %q, body %s", next, changed.Body)
	}
	get(next, http.StatusNotModified)

	// An actual completion must invalidate the old response with doctor unchanged.
	if _, err := f.harness.Engine.Request(t.Context(), state.NewPRKey("o", "r", 1), state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	a := f.harness.AwaitStarted()
	f.harness.FinishAndWait(a.ID, engine.ExecResult{Usage: &state.Usage{Output: 17}})
	done := get(next, http.StatusOK)
	var updated Metrics
	if err := json.Unmarshal(done.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if got := done.Header().Get("ETag"); got == "" || got == next || updated.DoneJobs != 1 || updated.Usage.Output != 17 {
		t.Fatalf("completed job: ETag %q, body %s", got, done.Body)
	}
	// Read the populated cache through the HTTP handler. Neither a caller's
	// local edits nor the next response may alter the bytes kept for reuse.
	want := bytes.Clone(done.Body.Bytes())
	h.metricsCache.mu.Lock()
	stored := h.metricsCache.response
	h.metricsCache.mu.Unlock()
	if !bytes.Equal(stored.body, want) || stored.etag != done.Header().Get("ETag") {
		t.Fatal("non-empty metrics response was not cached")
	}
	clear(done.Body.Bytes())
	hit := get("", http.StatusOK)
	if !bytes.Equal(hit.Body.Bytes(), want) || hit.Header().Get("ETag") != stored.etag {
		t.Fatal("cache hit lost the completed job")
	}
	clear(hit.Body.Bytes())
	if !bytes.Equal(stored.body, want) {
		t.Fatal("response mutated the cached metrics")
	}
	get(stored.etag, http.StatusNotModified)
}

func seedLargeAttemptJournal(tb testing.TB, stateDir string, total, recent int, now time.Time) {
	tb.Helper()
	dir := filepath.Join(stateDir, "attempts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tb.Fatal(err)
	}
	oldCount := max(total-recent, 0)
	oldTime := now.Add(-60 * 24 * time.Hour).UTC()
	oldFile, err := os.Create(filepath.Join(dir, oldTime.Format("2006-01")+".jsonl"))
	if err != nil {
		tb.Fatal(err)
	}
	bw := bufio.NewWriterSize(oldFile, 256*1024)
	for i := 0; i < oldCount; i++ {
		id := fmt.Sprintf("old-%06d", i)
		started := oldTime.Add(time.Duration(i%86400) * time.Second)
		finished := started.Add(30 * time.Second)
		fmt.Fprintf(bw, `{"ev":"started","id":%q,"at":%q,"pr":"Owner/OldRepo#%d","head":"h","trigger":"watch"}`+"\n",
			id, started.Format(time.RFC3339Nano), (i%20)+1)
		fmt.Fprintf(bw, `{"ev":"finished","id":%q,"at":%q,"pr":"Owner/OldRepo#%d","outcome":"succeeded","model":"m-old","usage":{"uncached_input":500,"output":100}}`+"\n",
			id, finished.Format(time.RFC3339Nano), (i%20)+1)
	}
	if err := bw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := oldFile.Close(); err != nil {
		tb.Fatal(err)
	}

	recentFile, err := os.Create(filepath.Join(dir, now.UTC().Format("2006-01")+".jsonl"))
	if err != nil {
		tb.Fatal(err)
	}
	rbw := bufio.NewWriterSize(recentFile, 64*1024)
	for i := 0; i < recent; i++ {
		id := fmt.Sprintf("rec-%03d", i)
		started := now.Add(-time.Duration(recent-i) * 30 * time.Minute).UTC()
		finished := started.Add(time.Minute)
		fmt.Fprintf(rbw, `{"ev":"started","id":%q,"at":%q,"pr":"Owner/RecentRepo#%d","head":"h","trigger":"watch"}`+"\n",
			id, started.Format(time.RFC3339Nano), (i%5)+1)
		fmt.Fprintf(rbw, `{"ev":"finished","id":%q,"at":%q,"pr":"Owner/RecentRepo#%d","outcome":"succeeded","model":"m-recent","usage":{"uncached_input":1000,"output":200}}`+"\n",
			id, finished.Format(time.RFC3339Nano), (i%5)+1)
	}
	if err := rbw.Flush(); err != nil {
		tb.Fatal(err)
	}
	if err := recentFile.Close(); err != nil {
		tb.Fatal(err)
	}
}

func newLargeHistoryHandler(tb testing.TB, total, recent int, now time.Time) (*Handler, *engine.Engine) {
	tb.Helper()
	store.IsolateUserDirsForTest(tb)
	stateDir := tb.TempDir()
	st, err := state.Open(stateDir)
	if err != nil {
		tb.Fatal(err)
	}
	seedLargeAttemptJournal(tb, stateDir, total, recent, now)
	book, err := state.OpenBook(st, func() time.Time { return now })
	if err != nil {
		tb.Fatal(err)
	}
	cfg := store.Config{Model: "m", Language: "en"}
	eng, err := engine.New(engine.Options{
		Store:      st,
		Book:       book,
		Clock:      staticClock{now: now},
		LoadConfig: func() (store.Config, error) { return cfg, nil },
	})
	if err != nil {
		tb.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(tb.Context())
	done := make(chan error, 1)
	go func() { done <- eng.Run(runCtx) }()
	tb.Cleanup(func() {
		cancel()
		<-done
	})
	deadline := time.Now().Add(30 * time.Second)
	for eng.Snapshot().Readiness == "starting" {
		if time.Now().After(deadline) {
			tb.Fatal("engine did not finish startup replay")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h := NewServer(Backend{
		Engine:  eng,
		Watcher: stubRepoInfo{},
		Config:  func() (store.Config, error) { return cfg, nil },
	})
	h.addr = "127.0.0.1:0"
	h.token = "bench-token"
	return h, eng
}

type staticClock struct{ now time.Time }

func (c staticClock) Now() time.Time                              { return c.now }
func (c staticClock) AfterFunc(time.Duration, func()) func() bool { return func() bool { return true } }

func TestStatusAndWindowedMetricsNoFullHistoryCopyRegression(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	const total = 10_000
	const recent = 20
	h, eng := newLargeHistoryHandler(t, total, recent, now)

	// Baseline: copying all N attempts allocates ~3.6 MB per call.
	fullCopyBytes := measureBytesPerRun(5, func() {
		if got := eng.Attempts("", 0); len(got) != total {
			t.Fatalf("full copy len = %d, want %d", len(got), total)
		}
	})

	statusReq := func() {
		req := httptest.NewRequest("GET", "http://"+h.addr+"/api/status", nil)
		req.Host = h.addr
		req.Header.Set("Authorization", "Bearer "+h.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body %s", w.Code, w.Body.String())
		}
	}
	metricsReq := func() {
		req := httptest.NewRequest("GET", "http://"+h.addr+"/api/metrics?range=24h", nil)
		req.Host = h.addr
		req.Header.Set("Authorization", "Bearer "+h.token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("metrics = %d body %s", w.Code, w.Body.String())
		}
	}
	// Warmup
	statusReq()
	metricsReq()

	statusBytes := measureBytesPerRun(20, statusReq)
	metricsBytes := measureBytesPerRun(20, metricsReq)

	// Copying all 10,000 AttemptView structs allocates >3 MB; O(recent) must stay
	// a small fraction of a full-history copy.
	if statusBytes >= fullCopyBytes/10 {
		t.Fatalf("GET /api/status allocated %d B/op vs full copy %d B/op; appears to copy full history", statusBytes, fullCopyBytes)
	}
	if metricsBytes >= fullCopyBytes/10 {
		t.Fatalf("GET /api/metrics?range=24h allocated %d B/op vs full copy %d B/op; appears to copy full history", metricsBytes, fullCopyBytes)
	}
}

func measureBytesPerRun(runs int, fn func()) uint64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		fn()
	}
	runtime.ReadMemStats(&after)
	if after.TotalAlloc <= before.TotalAlloc {
		return 0
	}
	return (after.TotalAlloc - before.TotalAlloc) / uint64(runs)
}

func BenchmarkAPIStatusAndWindowedMetrics(b *testing.B) {
	now := time.Now().Truncate(time.Second)
	for _, n := range []int{1_000, 25_000, 100_000} {
		h, _ := newLargeHistoryHandler(b, n, 20, now)
		b.Run(fmt.Sprintf("status/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				req := httptest.NewRequest("GET", "http://"+h.addr+"/api/status", nil)
				req.Host = h.addr
				req.Header.Set("Authorization", "Bearer "+h.token)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("status = %d", w.Code)
				}
			}
		})
		b.Run(fmt.Sprintf("metrics-24h/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				req := httptest.NewRequest("GET", "http://"+h.addr+"/api/metrics?range=24h", nil)
				req.Host = h.addr
				req.Header.Set("Authorization", "Bearer "+h.token)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("metrics = %d", w.Code)
				}
			}
		})
	}
}
