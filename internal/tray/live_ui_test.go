package tray

import (
	"context"
	"fmt"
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
	if !v.HasText("klarkxy/margo#154") || v.HasText(m.Text("liveWorkerLimitTitle")) {
		t.Fatalf("expected visible PRs and collapsed worker details: %q", v.Texts())
	}
	if err := v.Click(m.Text("liveFilterPR")); err != nil {
		t.Fatal(err)
	}
	v.Frame()
	if disc, ok := v.AccessByRole(ui.RoleDisclosure, m.Text("liveWorkerDetails")); !ok || !disc.Expanded {
		t.Fatalf("PR worker filter did not open details: %+v", disc)
	}
	if err := v.Click(m.Text("liveFilterPRClear")); err != nil {
		t.Fatal(err)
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
	if err := v.Click(m.Text("liveWorkerDetails")); err != nil {
		t.Fatal(err)
	}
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

	// Queue detail inline stream panel placed directly beneath the selected worker,
	// plus scrolled-up state showing the Bottom button.
	m.runsTab = runsQueue
	m.openJob(fc.attempts[0])
	gen := m.workerStreamSnapshot().gen
	for i := 7; i <= 26; i++ {
		m.applyWorkerStreamPacket(gen, review.LiveStreamPacket{
			Op: "add",
			Entry: &review.LiveStreamEntry{
				Seq:  uint64(i),
				At:   time.Now(),
				Kind: "status",
				Text: fmt.Sprintf("stream line %02d for inline scroll check", i),
			},
		})
	}
	renderShot("runs-queue-inline-stream", 1180, 760)
	// Simulate scrolled-up state to inspect the Bottom button in the header.
	m.streamFollow = false
	m.streamScroll.Y = 0
	renderShot("runs-queue-inline-stream-paused", 1180, 760)
	renderShot("runs-queue-inline-stream-compact", 480, 750)
	m.closeWorkerStream()
}

func TestWorkerStreamCoalescesSplitChunks(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	w1 := fc.liveSnap.Workers[0]
	fc.liveStreamPackets[w1.ID] = []review.LiveStreamPacket{
		{Op: "worker", Worker: &w1},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, At: now, Kind: "turn_start", Turn: 1}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 2, At: now, Kind: "reasoning", Turn: 1, Text: "so for survey the real hard window is"}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 3, At: now, Kind: "reasoning", Turn: 1, Text: " 2x cfg and 12.5% of cfg"}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 4, At: now, Kind: "tool_start", Turn: 1, Tool: "read_files", ArgsSummary: "internal/review/live.go"}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 5, At: now, Kind: "reasoning", Turn: 1, Text: "After tool reasoning."}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 6, At: now, Kind: "text", Turn: 1, Text: "Part one"}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 7, At: now, Kind: "text", Turn: 1, Text: " and part two."}},
	}

	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openWorkerStream(w1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 7 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()

	texts := v.Texts()
	reasoningHeaders := 0
	outputHeaders := 0
	foundJoinedReasoning := false
	foundJoinedOutput := false
	for _, txt := range texts {
		if txt == m.Text("liveStreamReasoning") {
			reasoningHeaders++
		}
		if txt == m.Text("liveStreamOutput") {
			outputHeaders++
		}
		if strings.Contains(txt, "so for survey the real hard window is 2x cfg and 12.5% of cfg") {
			foundJoinedReasoning = true
		}
		if strings.Contains(txt, "Part one and part two.") {
			foundJoinedOutput = true
		}
	}
	if !foundJoinedReasoning {
		t.Fatalf("expected coalesced reasoning sentence with preserved space, texts=%q", texts)
	}
	if !foundJoinedOutput {
		t.Fatalf("expected coalesced text block, texts=%q", texts)
	}
	if reasoningHeaders != 2 {
		t.Fatalf("reasoning card count = %d, want 2 (1 merged pre-tool + 1 post-tool); texts=%q", reasoningHeaders, texts)
	}
	if outputHeaders != 1 {
		t.Fatalf("output card count = %d, want 1; texts=%q", outputHeaders, texts)
	}
	m.closeWorkerStream()
}

func TestWorkerStreamAutoFollowsBottomAndPausesOnScrollUp(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	w1 := fc.liveSnap.Workers[0]
	packets := []review.LiveStreamPacket{{Op: "worker", Worker: &w1}}
	for i := 1; i <= 24; i++ {
		packets = append(packets, review.LiveStreamPacket{
			Op: "add",
			Entry: &review.LiveStreamEntry{
				Seq:  uint64(i),
				At:   now,
				Kind: "status",
				Text: fmt.Sprintf("stream line %02d with enough detail to overflow the viewport", i),
			},
		})
	}
	fc.liveStreamPackets[w1.ID] = packets

	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openWorkerStream(w1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 24 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	if m.streamScroll.MaxY <= 0 {
		t.Fatalf("expected stream viewport to overflow, scroll=%+v", m.streamScroll)
	}
	if m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected initial stream to follow bottom: Y=%v MaxY=%v", m.streamScroll.Y, m.streamScroll.MaxY)
	}
	if v.HasText(m.Text("liveStreamBottom")) {
		t.Fatalf("did not expect jump-to-bottom button while already following bottom")
	}

	// Appending more entries keeps the viewport pinned to the new bottom.
	prevMax := m.streamScroll.MaxY
	gen := m.workerStreamSnapshot().gen
	for i := 25; i <= 30; i++ {
		m.applyWorkerStreamPacket(gen, review.LiveStreamPacket{
			Op: "add",
			Entry: &review.LiveStreamEntry{
				Seq:  uint64(i),
				At:   now,
				Kind: "status",
				Text: fmt.Sprintf("stream line %02d appended live", i),
			},
		})
	}
	v.Frame()
	if m.streamScroll.MaxY <= prevMax {
		t.Fatalf("expected MaxY to grow after appending entries: %v -> %v", prevMax, m.streamScroll.MaxY)
	}
	if m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected live append to stay at bottom: Y=%v MaxY=%v", m.streamScroll.Y, m.streamScroll.MaxY)
	}

	// Smooth mouse-wheel scrolling up must not be canceled by idle frames,
	// and must pause auto-follow while revealing the Bottom button.
	lineRect, ok := v.Find("stream line 30 appended live")
	if !ok {
		t.Fatalf("could not find bottom line in stream: %q", v.Texts())
	}
	cx, cy := lineRect.X+lineRect.W/2, lineRect.Y+lineRect.H/2
	v.Move(cx, cy)
	v.Wheel(cx, cy, 0, -160)
	v.Advance(300 * time.Millisecond)
	v.Frame()
	pausedY := m.streamScroll.Y
	pausedMax := m.streamScroll.MaxY
	if pausedY >= pausedMax {
		t.Fatalf("expected upward scroll to move off bottom: Y=%v MaxY=%v", pausedY, pausedMax)
	}
	if !v.HasText(m.Text("liveStreamBottom")) {
		t.Fatalf("expected jump-to-bottom button when scrolled up: %q", v.Texts())
	}

	// Appending while scrolled up must NOT yank the user back down.
	for i := 31; i <= 34; i++ {
		m.applyWorkerStreamPacket(gen, review.LiveStreamPacket{
			Op: "add",
			Entry: &review.LiveStreamEntry{
				Seq:  uint64(i),
				At:   now,
				Kind: "status",
				Text: fmt.Sprintf("stream line %02d while paused", i),
			},
		})
	}
	v.Frame()
	if m.streamScroll.Y != pausedY {
		t.Fatalf("expected scroll position to stay paused at %v, moved to %v (MaxY=%v)", pausedY, m.streamScroll.Y, m.streamScroll.MaxY)
	}

	// Clicking Bottom jumps to the end and resumes auto-follow.
	if err := v.Click(m.Text("liveStreamBottom")); err != nil {
		t.Fatalf("click bottom button: %v", err)
	}
	v.Frame()
	if m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected Bottom button to jump to end: Y=%v MaxY=%v", m.streamScroll.Y, m.streamScroll.MaxY)
	}
	m.applyWorkerStreamPacket(gen, review.LiveStreamPacket{
		Op: "add",
		Entry: &review.LiveStreamEntry{
			Seq:  35,
			At:   now,
			Kind: "status",
			Text: "stream line 35 resumed follow",
		},
	})
	v.Frame()
	if m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected auto-follow to stay active after jumping to bottom: Y=%v MaxY=%v", m.streamScroll.Y, m.streamScroll.MaxY)
	}
	m.closeWorkerStream()
}

func TestJobLiveWorkersPlacesStreamDirectlyBelowSelectedWorker(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	w1 := fc.liveSnap.Workers[0] // reviewer-d1 (att-101)
	w2 := fc.liveSnap.Workers[1] // reviewer-d2 (att-101)
	fc.liveStreamPackets[w2.ID] = []review.LiveStreamPacket{
		{Op: "worker", Worker: &w2},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, At: now, Kind: "status", Text: "worker-2 unique stream marker"}},
	}

	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsQueue
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openJob(fc.attempts[0])
	m.openWorkerStream(w1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 6 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	v := ui.NewTester(m.View, 1180, 960)
	v.Frame()

	row1, ok1 := v.Find("reviewer-d1 · 1. Concurrency and lock ordering")
	streamText, okStream := v.Find("Pool snapshot reads inUse and waiters under one mutex lock.")
	row2, ok2 := v.Find("reviewer-d2 · 2. SSE cancellation & memory bounds")
	if !ok1 || !okStream || !ok2 {
		t.Fatalf("missing expected elements ok1=%v okStream=%v ok2=%v texts=%q", ok1, okStream, ok2, v.Texts())
	}
	if !(row1.Y < streamText.Y && streamText.Y < row2.Y) {
		t.Fatalf("expected w1 stream panel directly below w1 and above w2: row1.Y=%v stream.Y=%v row2.Y=%v", row1.Y, streamText.Y, row2.Y)
	}

	// Switching to w2 moves the inline stream panel directly below w2 and above w3.
	m.openWorkerStream(w2)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 1 && m.workerStreamSnapshot().workerID == w2.ID {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	v.Frame()

	row2, ok2 = v.Find("reviewer-d2 · 2. SSE cancellation & memory bounds")
	stream2, okStream2 := v.Find("worker-2 unique stream marker")
	row3, ok3 := v.Find("reviewer-d3 · 3. Tray layout regressions")
	if !ok2 || !okStream2 || !ok3 {
		t.Fatalf("missing expected elements after switching to w2: ok2=%v okStream2=%v ok3=%v", ok2, okStream2, ok3)
	}
	if !(row2.Y < stream2.Y && stream2.Y < row3.Y) {
		t.Fatalf("expected w2 stream panel directly below w2 and above w3: row2.Y=%v stream2.Y=%v row3.Y=%v", row2.Y, stream2.Y, row3.Y)
	}
	m.closeWorkerStream()
}

func TestWorkerStreamDoesNotCoalesceAcrossSeqGaps(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	w1 := fc.liveSnap.Workers[0]
	fc.liveStreamPackets[w1.ID] = []review.LiveStreamPacket{
		{Op: "worker", Worker: &w1},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 10, At: now, Kind: "reasoning", Turn: 1, Text: "before gap"}},
		// Seq 11 and 12 dropped due to slow subscriber channel overflow.
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 13, At: now, Kind: "reasoning", Turn: 1, Text: "after gap"}},
		{Op: "add", Entry: &review.LiveStreamEntry{Seq: 14, At: now, Kind: "reasoning", Turn: 1, Text: " continued"}},
		// Orphaned append whose initial add (Seq 15) was dropped.
		{Op: "append", Entry: &review.LiveStreamEntry{Seq: 15, At: now, Kind: "reasoning", Turn: 1, Text: "orphaned tail"}},
	}

	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openWorkerStream(w1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()

	texts := v.Texts()
	reasoningCards := 0
	foundBefore := false
	foundAfterJoined := false
	foundOrphan := false
	for _, txt := range texts {
		if txt == m.Text("liveStreamReasoning") {
			reasoningCards++
		}
		if txt == "before gap" {
			foundBefore = true
		}
		if txt == "after gap continued" {
			foundAfterJoined = true
		}
		if txt == "orphaned tail" {
			foundOrphan = true
		}
		if strings.Contains(txt, "before gapafter gap") || strings.Contains(txt, "continuedorphaned") {
			t.Fatalf("coalesced across dropped packet gap: %q", txt)
		}
	}
	if reasoningCards != 3 || !foundBefore || !foundAfterJoined || !foundOrphan {
		t.Fatalf("expected 3 separate reasoning cards around gaps (cards=%d before=%v afterJoined=%v orphan=%v), texts=%q",
			reasoningCards, foundBefore, foundAfterJoined, foundOrphan, texts)
	}
	m.closeWorkerStream()
}

func TestWorkerStreamStaysPinnedAfterViewportResizeAndLiveToDetailReveal(t *testing.T) {
	fc, now := liveTestFixture()
	fc.status.Language = "en"
	w1 := fc.liveSnap.Workers[0]
	packets := []review.LiveStreamPacket{{Op: "worker", Worker: &w1}}
	for i := 1; i <= 20; i++ {
		packets = append(packets, review.LiveStreamPacket{
			Op: "add",
			Entry: &review.LiveStreamEntry{
				Seq:  uint64(i),
				At:   now,
				Kind: "reasoning",
				Turn: 1,
				Text: fmt.Sprintf("Long reasoning paragraph %02d that wraps differently when the viewport narrows significantly.\n", i),
			},
		})
	}
	fc.liveStreamPackets[w1.ID] = packets

	m := NewModel(fc)
	m.SetWindowVisible(true)
	m.navigate(navRuns)
	m.runsTab = runsLive
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.openWorkerStream(w1)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(m.workerStreamSnapshot().entries) >= 20 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	v := ui.NewTester(m.View, 1180, 760)
	v.Frame()
	if m.streamScroll.MaxY <= 0 || m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected pinned at bottom before resize: %+v", m.streamScroll)
	}

	// Simulate viewport narrowing (MaxY grows without user scrolling): must stay following bottom.
	v.Frame() // settle pinned flag
	v.SetSize(960, 560)
	v.Frame()
	v.Frame()
	if !m.streamFollow || m.streamScroll.Y != m.streamScroll.MaxY {
		t.Fatalf("expected viewport resize to keep bottom follow active: follow=%v scroll=%+v", m.streamFollow, m.streamScroll)
	}

	// Navigating from Live tab to Queue detail for the same attempt resets inline reveal tracking.
	m.openLiveAttemptDetail(fc.liveSnap.PRs[0], fc.attempts)
	if m.streamInlineRevealKey != "" {
		t.Fatalf("expected openLiveAttemptDetail -> openJob to clear inline reveal key, got %q", m.streamInlineRevealKey)
	}
	v.Frame()
	if m.streamInlineRevealKey == "" {
		t.Fatalf("expected Queue detail render to mark inline stream revealed")
	}
	m.closeWorkerStream()
}
