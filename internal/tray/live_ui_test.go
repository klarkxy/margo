package tray

import (
	"context"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func liveTestFixture() (*fakeClient, time.Time) {
	now := time.Now()
	pool := review.PoolSnapshot{
		Active:  5,
		Waiting: 2,
		Limit:   12,
		Buckets: []review.PoolBucketSnapshot{
			{Model: "provider/deepseek-v4.1-flash", Active: 4, Waiting: 2, Limit: 8},
			{Model: "provider/claude-sonnet-4-5", Active: 1, Waiting: 0, Limit: 4},
		},
	}
	pr1Attempt := testRunningAttempt("att-101", "klarkxy/margo", 154)
	pr1Attempt.Stage = "directions 1/4"
	pr1Attempt.StartedAt = now.Add(-48 * time.Second)
	pr1 := testPRView("klarkxy/margo", 154)
	pr1.Title = "Separate PR and worker concurrency limits in runtime view"
	pr1.Running = &pr1Attempt
	pr1.Current = &engine.RunStatus{State: "running", Latest: &pr1Attempt}

	pr2Attempt := testRunningAttempt("att-102", "klarkxy/margo", 160)
	pr2Attempt.Stage = "survey"
	pr2Attempt.StartedAt = now.Add(-12 * time.Second)
	pr2 := testPRView("klarkxy/margo", 160)
	pr2.Title = "Harden SSE reconnect handling"
	pr2.Running = &pr2Attempt
	pr2.Current = &engine.RunStatus{State: "running", Latest: &pr2Attempt}

	w1 := review.LiveWorker{
		ID:           "att-101:reviewer-d1",
		AttemptID:    "att-101",
		PR:           "klarkxy/margo#154",
		Name:         "reviewer-d1",
		Kind:         "reviewer",
		Label:        "1. Concurrency and lock ordering",
		State:        review.WorkerTool,
		HomeModel:    "provider/deepseek-v4.1-flash",
		Model:        "provider/deepseek-v4.1-flash",
		Turn:         3,
		ActiveTools:  []string{"read_files"},
		LastActivity: "read_files internal/review/pool.go",
		StartedAt:    now.Add(-34 * time.Second),
		UpdatedAt:    now.Add(-1 * time.Second),
	}
	w2 := review.LiveWorker{
		ID:           "att-101:reviewer-d2",
		AttemptID:    "att-101",
		PR:           "klarkxy/margo#154",
		Name:         "reviewer-d2",
		Kind:         "reviewer",
		Label:        "2. SSE cancellation & memory bounds",
		State:        review.WorkerStreaming,
		HomeModel:    "provider/deepseek-v4.1-flash",
		Model:        "provider/claude-sonnet-4-5",
		Spilled:      true,
		Turn:         2,
		LastActivity: "streaming output",
		StartedAt:    now.Add(-26 * time.Second),
		UpdatedAt:    now,
	}
	w3 := review.LiveWorker{
		ID:           "att-101:reviewer-d3",
		AttemptID:    "att-101",
		PR:           "klarkxy/margo#154",
		Name:         "reviewer-d3",
		Kind:         "reviewer",
		Label:        "3. Tray layout regressions",
		State:        review.WorkerQueued,
		HomeModel:    "provider/deepseek-v4.1-flash",
		Model:        "provider/deepseek-v4.1-flash",
		LastActivity: "waiting for worker slot",
		StartedAt:    now.Add(-18 * time.Second),
		UpdatedAt:    now.Add(-18 * time.Second),
	}
	w4 := review.LiveWorker{
		ID:           "att-102:survey",
		AttemptID:    "att-102",
		PR:           "klarkxy/margo#160",
		Name:         "survey",
		Kind:         "survey",
		State:        review.WorkerThinking,
		HomeModel:    "provider/deepseek-v4.1-flash",
		Model:        "provider/deepseek-v4.1-flash",
		Turn:         1,
		LastActivity: "reasoning",
		StartedAt:    now.Add(-10 * time.Second),
		UpdatedAt:    now.Add(-2 * time.Second),
	}

	status := api.Status{
		Language:      "zh",
		Version:       "dev",
		APIVersion:    api.APIVersion,
		FormatVersion: state.FormatVersion,
		Readiness:     api.DaemonReady,
		Concurrency:   2,
		Running:       2,
		Ready:         3,
		Workers:       &pool,
		Health:        &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &now},
	}
	status.Watch.Hour, status.Watch.HourLimit = 4, 20
	status.Watch.Day, status.Watch.DayLimit = 18, 100

	fc := &fakeClient{
		status:   status,
		cfg:      store.DefaultConfig(),
		hasCfg:   true,
		prs:      []engine.PRView{pr1, pr2},
		attempts: []engine.AttemptView{pr1Attempt, pr2Attempt},
		liveSnap: api.LiveSnapshot{
			PRConcurrency: 2,
			PRRunning:     2,
			PRReady:       3,
			Pool:          pool,
			PRs: []api.LivePR{
				{PR: "klarkxy/margo#154", Title: pr1.Title, AttemptID: "att-101", Stage: "directions 1/4", StartedAt: pr1Attempt.StartedAt, ActiveWorkers: 2, WaitingWorkers: 1, TotalWorkers: 3},
				{PR: "klarkxy/margo#160", Title: pr2.Title, AttemptID: "att-102", Stage: "survey", StartedAt: pr2Attempt.StartedAt, ActiveWorkers: 1, WaitingWorkers: 0, TotalWorkers: 1},
			},
			Workers: []review.LiveWorker{w1, w2, w3, w4},
		},
		liveStreamBlock: true,
		liveStreamPackets: map[string][]review.LiveStreamPacket{
			w1.ID: {
				{Op: "worker", Worker: &w1},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, At: now.Add(-34 * time.Second), Kind: "status", Text: "slot acquired on provider/deepseek-v4.1-flash"}},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 2, At: now.Add(-32 * time.Second), Kind: "turn_start", Turn: 1}},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 3, At: now.Add(-30 * time.Second), Kind: "reasoning", Turn: 1, Text: "Checking WorkerPool lock release ordering and waiter cancellation."}},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 4, At: now.Add(-25 * time.Second), Kind: "tool_start", Turn: 1, Tool: "read_files", ArgsSummary: "internal/review/pool.go"}},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 5, At: now.Add(-24 * time.Second), Kind: "tool_done", Turn: 1, Tool: "read_files", ArgsSummary: "internal/review/pool.go", DurationMs: 42}},
				{Op: "add", Entry: &review.LiveStreamEntry{Seq: 6, At: now.Add(-5 * time.Second), Kind: "text", Turn: 1, Text: "Pool snapshot reads inUse and waiters under one mutex lock."}},
			},
		},
	}
	return fc, now
}

func TestLiveRunsViewSeparatesPRAndWorkerLimitsAndStreams(t *testing.T) {
	fc, _ := liveTestFixture()
	fc.status.Language = "en"
	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	// Status bar shows separated PR and Worker counts.
	if !v.HasText("PRs 2/2") || !v.HasText("Workers 5/12 (+2)") {
		t.Fatalf("status bar missing separated PR/Worker counts: %q", v.Texts())
	}

	// Switch to Live tab.
	if err := v.Click(m.Text("runsTabLive")); err != nil {
		t.Fatalf("click Live tab: %v; texts=%q", err, v.Texts())
	}
	v.Frame()
	for _, want := range []string{
		m.Text("livePRLimitTitle"),
		m.Text("liveWorkerLimitTitle"),
		"2/2",
		"5/12",
		"deepseek-v4.1-flash",
		"claude-sonnet-4-5",
		"klarkxy/margo#154",
		"klarkxy/margo#160",
		"reviewer-d1",
		"reviewer-d2",
		m.Text("liveStreamOverflow"),
	} {
		if !v.HasText(want) {
			t.Fatalf("live tab missing %q: %q", want, v.Texts())
		}
	}

	// Open stream for first worker.
	if err := v.Click(m.Text("liveViewStream")); err != nil {
		t.Fatalf("click stream button: %v; texts=%q", err, v.Texts())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sv := m.workerStreamSnapshot()
		if len(sv.entries) >= 6 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	v.Frame()
	for _, want := range []string{
		"Checking WorkerPool lock release ordering",
		"Pool snapshot reads inUse and waiters",
		"read_files",
		"42ms",
	} {
		if !strings.Contains(strings.Join(v.Texts(), " "), want) {
			t.Fatalf("worker stream missing %q: %q", want, v.Texts())
		}
	}

	// Steps-only toggle hides reasoning & text blocks while keeping tool entries.
	if err := v.Click(m.Text("liveStreamStepsOnly")); err != nil {
		t.Fatalf("click steps only: %v", err)
	}
	v.Frame()
	joined := strings.Join(v.Texts(), " ")
	if strings.Contains(joined, "Checking WorkerPool lock release ordering") {
		t.Fatalf("steps-only mode should hide reasoning block: %q", v.Texts())
	}
	if !strings.Contains(joined, "read_files") {
		t.Fatalf("steps-only mode should keep tool call: %q", v.Texts())
	}

	// Leaving Runs closes the active stream immediately.
	m.navigate(navReviews)
	v.Frame()
	if sv := m.workerStreamSnapshot(); sv.workerID != "" {
		t.Fatalf("leaving Runs should close worker stream, got workerID=%q", sv.workerID)
	}
}

func TestLiveAPINotFoundDegradesGracefully(t *testing.T) {
	fc, _ := liveTestFixture()
	fc.liveErr = &api.Error{Status: http.StatusNotFound, Message: "not found"}
	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, _, unsupported := m.liveSnapshot()
	if !unsupported {
		t.Fatal("expected 404 from /api/live to mark liveUnsupported")
	}
	before := fc.liveCalls
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fc.liveCalls != before {
		t.Fatalf("expected subsequent refreshes to skip unsupported /api/live, calls %d -> %d", before, fc.liveCalls)
	}

	// Upgrading/restarting daemon clears liveUnsupported and resumes polling /api/live.
	fc.liveErr = nil
	fc.status.Version = "v2-upgraded"
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, _, stillUnsupported := m.liveSnapshot(); stillUnsupported {
		t.Fatal("expected daemon upgrade to clear liveUnsupported")
	}
	if fc.liveCalls <= before {
		t.Fatalf("expected upgraded daemon refresh to query /api/live, calls=%d", fc.liveCalls)
	}
}

func TestJumpToLiveRunsClearsOverlaysAndTabSwitchClosesStream(t *testing.T) {
	fc, _ := liveTestFixture()
	fc.status.Language = "en"
	m := NewModel(fc)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Simulate an open notification and batch overlay before clicking Live shortcut.
	m.mu.Lock()
	m.notification = &notificationDetail{repo: "klarkxy/margo", number: 154}
	m.batch.Open = true
	m.mu.Unlock()

	m.JumpToLiveRuns()
	if m.ActivePage() != PageRuns || m.runsTab != runsLive || m.notificationView() != nil || m.batchSnapshot().Open {
		t.Fatalf("JumpToLiveRuns left overlay open: page=%d tab=%d notif=%v batch=%v",
			m.ActivePage(), m.runsTab, m.notificationView(), m.batchSnapshot().Open)
	}

	// Opening stream on Live tab and switching to Queue tab closes the stream immediately.
	m.openWorkerStream(fc.liveSnap.Workers[0])
	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	if err := v.Click(m.Text("runsTabQueue")); err != nil {
		t.Fatalf("click Queue tab: %v", err)
	}
	v.Frame()
	if sv := m.workerStreamSnapshot(); sv.workerID != "" {
		t.Fatalf("switching Runs tab should close active stream, got workerID=%q", sv.workerID)
	}
}

func TestLiveWorkersSectionSeparatesTerminalWorkersFromActive(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	fc.liveSnap.Workers = append(fc.liveSnap.Workers, review.LiveWorker{
		ID:         "att-101:survey",
		AttemptID:  "att-101",
		PR:         "klarkxy/margo#154",
		Name:       "survey",
		Kind:       "survey",
		State:      review.WorkerDone,
		Model:      "provider/deepseek-v4.1-flash",
		StartedAt:  now.Add(-45 * time.Second),
		UpdatedAt:  now.Add(-35 * time.Second),
		FinishedAt: now.Add(-35 * time.Second),
	})
	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	if !v.HasText(m.Text("liveActiveWorkersTitle")) || !v.HasText(m.Text("liveRecentWorkersTitle")) {
		t.Fatalf("expected separate active and recent worker sections: %q", v.Texts())
	}
}

func TestWorkbenchShotsLiveRuntime(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fc, _ := liveTestFixture()
	m := NewModel(fc)
	m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	renderShot := func(name string, w, h int) {
		t.Helper()
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if err := png.Encode(file, img); err != nil {
			t.Fatal(err)
		}
	}

	renderShot("runs-live-overview", 1180, 760)

	// Open worker stream side-by-side.
	m.openWorkerStream(fc.liveSnap.Workers[0])
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 6 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	renderShot("runs-live-stream", 1180, 760)
	renderShot("runs-live-stream-compact", 480, 750)
	m.closeWorkerStream()
}
