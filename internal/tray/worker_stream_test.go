package tray

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const sampleStreamPR = "example/core#414"

func showSampleDirections(app *App) {
	app.drain()
	app.openPR("example/core", 414)
	snapshot := *app.snap
	snapshot.Live, snapshot.LiveLoaded = sampleLiveWorkers(), true
	plan := []review.LiveDirection{
		{WorkerName: "reviewer-d1", Label: "1. 并发调度与槽位回收", Focus: "检查请求取消或超时后，槽位能否及时归还。", Questions: []string{"重试会不会重复占用槽位？"}, Files: []string{"internal/review/pool.go"}},
		{WorkerName: "reviewer-d2", Label: "2. 等待队列的调度顺序", Focus: "核对并行上限和队列顺序。"},
		{WorkerName: "reviewer-d3", Label: "3. 中断后的队列恢复", State: "failed"},
		{WorkerName: "reviewer-d4", Label: "4. 配置向后兼容性", State: "reused"},
	}
	for index := range 3 {
		worker := &snapshot.Live.Workers[index]
		worker.PR, worker.Kind, worker.Name, worker.Label = sampleStreamPR, "reviewer", plan[index].WorkerName, plan[index].Label
	}
	snapshot.Live.PRs = []api.LivePR{{PR: sampleStreamPR, AttemptID: "att-run", Directions: plan}}
	for index, item := range snapshot.Items {
		if item.Key == sampleStreamPR {
			running := *item.View.Running
			running.Stage = "directions 1/4"
			snapshot.Items[index].View.Running = &running
			snapshot.Items[index].Title = "fix: release worker slots on canceled requests"
		}
	}
	app.snap = &snapshot
}

func showSampleWorkerStream(app *App) {
	showSampleDirections(app)
	feed := &workerFeed{pr: sampleStreamPR, cancel: func() {}, epoch: app.snap.accountEpoch, generation: app.snap.generation, viewer: streamViewer{open: true, follow: true}}
	feed.worker = app.snap.Live.Workers[0]
	feed.worker.Usage = &llm.Usage{CacheRead: 180000, UncachedInput: 20000, Output: 4200}
	for index, entry := range []review.LiveStreamEntry{
		{Kind: "turn_start", Turn: 7},
		{Kind: "reasoning", Turn: 7, Text: "检查请求取消和重试是否走同一条释放路径，重点核对持有槽位时的提前返回。"},
		{Kind: "tool_start", Tool: "read_file", ArgsSummary: "internal/review/pool.go  ·  120–185"},
		{Kind: "tool_done", Tool: "read_file", DurationMs: 42},
		{Kind: "text", Turn: 7, Text: "正常完成时会释放槽位。接下来核对等待队列收到取消信号的分支。"},
		{Kind: "turn_done", Turn: 7, Usage: llm.Usage{CacheRead: 35840, UncachedInput: 3400, Output: 574}},
		{Kind: "turn_start", Turn: 8},
		{Kind: "tool_start", Tool: "read_file", ArgsSummary: "internal/review/pool_test.go  ·  58–96"},
	} {
		entry.Seq, entry.At = uint64(index+1), time.Now().Add(time.Duration(index-8)*time.Second)
		feed.apply(review.LiveStreamPacket{Op: "add", Entry: &entry})
	}
	app.workerFeed = feed
}

func TestWorkerStreamDirectionsAndSwitch(t *testing.T) {
	client := sampleClient()
	stopped := make(chan string, 3)
	client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
		emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "turn_start", Turn: 2}})
		emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 2, Kind: "text", Text: id}})
		emit(review.LiveStreamPacket{Op: "append", Entry: &review.LiveStreamEntry{Seq: 2, Kind: "text", Text: "-live"}})
		<-ctx.Done()
		emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 3, Kind: "text", Text: "obsolete"}})
		stopped <- id
		return ctx.Err()
	}
	app, tester := newWindow(t, client)
	defer app.closeWorkerStream()
	showSampleDirections(app)
	syncFrame(app, tester)
	click(t, tester, app.T("pr.directionDetails"))
	if !tester.HasText("审查方向 1/4") || tester.HasText("配置向后兼容性") || !tester.HasText(app.Tf("stream.finished", 1)) || tester.HasText("Unrelated job") {
		t.Fatal(tester.Texts())
	}
	click(t, tester, app.snap.Live.Workers[0].Label)
	if !tester.HasText("重试会不会重复占用槽位") || !tester.HasText("internal/review/pool.go") {
		t.Fatal(tester.Texts())
	}
	click(t, tester, app.T("stream.view"))
	framesUntil(t, tester, func() bool { return tester.HasText("active-live") })
	click(t, tester, app.T("stream.steps"))
	if tester.HasText("active-live") || !tester.HasText(app.Tf("stream.turn", 2)) {
		t.Fatal(tester.Texts())
	}
	click(t, tester, app.T("stream.all"))
	click(t, tester, app.T("stream.switch"))
	click(t, tester, app.snap.Live.Workers[1].Label)
	framesUntil(t, tester, func() bool { return tester.HasText("waiting-live") })
	if tester.HasText("active-live") || tester.HasText("obsolete") {
		t.Fatal("events crossed workers")
	}
	checkStopped := func(want string) {
		t.Helper()
		select {
		case id := <-stopped:
			if id != want {
				t.Fatalf("canceled %s, want %s", id, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("stream was not canceled")
		}
	}
	checkStopped("active")
	click(t, tester, app.T("common.close"))
	checkStopped("waiting")
	app.openWorkerStream(sampleStreamPR, app.snap.Live.Workers[2])
	app.SetWindowVisible(false)
	checkStopped("failed")
	if app.activeWorkerFeed() != nil {
		t.Fatal("hidden window retained stream")
	}
}

func TestWorkerStreamThroughLocalAPI(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	dir := t.TempDir()
	journal, err := state.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(journal, nil)
	if err != nil {
		t.Fatal(err)
	}
	reviewer, err := engine.New(engine.Options{Store: journal, Book: book, LoadConfig: func() (store.Config, error) { return store.DefaultConfig(), nil }})
	if err != nil {
		t.Fatal(err)
	}
	live := review.NewLiveTracker()
	handler := api.NewServer(api.Backend{Engine: reviewer, Live: live, StateDir: dir})
	_, stop, err := api.ListenIn(t.Context(), handler, "127.0.0.1:0", dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	service, err := api.DiscoverIn(dir)
	if err != nil {
		t.Fatal(err)
	}
	worker := live.StartWorker("att-run", sampleStreamPR, "reviewer-d1", "reviewer", "1. Stream cleanup", "test/model")
	worker.SlotAcquired("test/model", false)
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnStart, Turn: 1})
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "partial response"})
	client := sampleClient()
	client.streamWorker = service.StreamWorker
	app, tester := newWindow(t, client)
	defer app.closeWorkerStream()
	app.openPR("example/core", 414)
	syncFrame(app, tester)
	client.live, err = service.Live(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	click(t, tester, app.T("pr.directionDetails"))
	click(t, tester, "1. Stream cleanup")
	click(t, tester, app.T("stream.view"))
	framesUntil(t, tester, func() bool { return tester.HasText("partial response") })
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnRetry, Turn: 1})
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: "complete"})
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTextDelta, Turn: 1, Text: " response"})
	worker.OnAgentEvent(agent.LiveEvent{Kind: agent.LiveEventTurnDone, Turn: 1, Usage: &llm.Usage{CacheRead: 650, UncachedInput: 300, CacheWrite: 50, Output: 500}})
	worker.Finish(nil)
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("stream.ended")) })
	if tester.HasText("partial response") || !tester.HasText("complete response") || !tester.HasText("65.0%") {
		t.Fatal(tester.Texts())
	}
	click(t, tester, app.T("common.close"))
	click(t, tester, app.T("stream.view"))
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("stream.ended")) })
	if !tester.HasText("complete response") || tester.HasText("partial response") {
		t.Fatal("terminal replay differs from live stream")
	}
}

func TestWorkerStreamReplayErrorAndIdentity(t *testing.T) {
	client := sampleClient()
	count := 0
	client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
		count++
		if count == 1 {
			return errors.New("interrupted")
		}
		if count == 2 {
			return &api.Error{Status: 404}
		}
		meta := review.LiveWorker{ID: id, AttemptID: "other", PR: sampleStreamPR}
		emit(review.LiveStreamPacket{Op: "worker", Worker: &meta})
		emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "text", Text: "wrong attempt"}})
		return ctx.Err()
	}
	app, tester := newWindow(t, client)
	showSampleDirections(app)
	app.openWorkerStream(sampleStreamPR, app.snap.Live.Workers[0])
	syncFrame(app, tester)
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("stream.interrupted")) })
	click(t, tester, app.T("common.retry"))
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("stream.expired")) })
	app.openWorkerStream(sampleStreamPR, app.snap.Live.Workers[0])
	syncFrame(app, tester)
	framesUntil(t, tester, func() bool { return tester.HasText(app.T("pr.changed")) })
	if tester.HasText("wrong attempt") {
		t.Fatal("mismatched stream accepted")
	}
	app.snap.accountEpoch++
	syncFrame(app, tester)
	if app.activeWorkerFeed() != nil {
		t.Fatal("old account still subscribed")
	}
}

func TestWorkerStreamBufferAndFollow(t *testing.T) {
	feed := &workerFeed{}
	push := func(op string, seq uint64, kind, text string) {
		feed.apply(review.LiveStreamPacket{Op: op, Entry: &review.LiveStreamEntry{Seq: seq, Turn: 1, Kind: kind, Text: text}})
	}
	push("add", 1, "text", "one")
	push("append", 1, "text", "!")
	push("add", 2, "text", "two")
	push("append", 4, "text", "orphan")
	rows := coalesceStreamEntries(feed.entries, false)
	if len(rows) != 2 || rows[0].Text != "one!two" || !rows[1].gapBefore || rows[1].Text != "orphan" {
		t.Fatal(rows)
	}
	push("truncate_turn", 0, "", "")
	if len(feed.entries) != 0 {
		t.Fatal("retried output survived")
	}
	for index := range maxStreamEntries + 3 {
		push("add", uint64(index+5), "status", fmt.Sprintf("event %d", index))
	}
	if len(feed.entries) != maxStreamEntries || !feed.truncated {
		t.Fatal("unbounded stream")
	}
	viewer := &feed.viewer
	scroll := viewer.scrollState()
	contentH := ui.NewSignal(float32(300))
	tt := openTester(t, func() {
		ui.ScrollView().TrackScroll(scroll).Style(s.Width(s.Px(200)), s.Height(s.Px(200))).Children(func() {
			ui.Box().Style(s.Width(s.Px(200)), s.Height(func() s.Length { return s.Px(contentH.Get()) }))
		})
	}, 200, 200, ui.TesterOptions{})
	scroll.ScrollTo(0, 100)
	tt.Frame()
	if scroll.MaxY() != 100 || scroll.Y() != 100 {
		t.Fatalf("unexpected initial scroll: y=%v maxY=%v", scroll.Y(), scroll.MaxY())
	}
	viewer.track(1)
	scroll.ScrollTo(0, 55)
	tt.Frame()
	viewer.track(2)
	tt.Frame()
	if viewer.follow || scroll.Y() != 55 {
		t.Fatalf("scroll jumped while reading: follow=%v y=%v", viewer.follow, scroll.Y())
	}
	scroll.ScrollTo(0, 100)
	tt.Frame()
	contentH.Set(360)
	viewer.track(3)
	tt.Frame()
	if !viewer.follow || scroll.Y() <= 100 {
		t.Fatalf("did not resume following: follow=%v y=%v maxY=%v", viewer.follow, scroll.Y(), scroll.MaxY())
	}
}

func TestWorkerStreamModalScrollAndTranscript(t *testing.T) {
	app, tester := newWindow(t, sampleClient())
	showSampleWorkerStream(app)
	feed := app.activeWorkerFeed()
	for index := range 35 {
		feed.apply(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: uint64(index + 9), Kind: "status", Text: "row"}})
	}
	syncFrame(app, tester)
	settleFrames(tester)
	scroll := feed.viewer.scrollState()
	if scroll.MaxY() == 0 || scroll.Y() != scroll.MaxY() {
		t.Fatalf("expected bottom, got y=%v maxY=%v", scroll.Y(), scroll.MaxY())
	}
	scroll.ScrollTo(0, 50)
	tester.Frame()
	tester.Frame()
	if !tester.HasText(app.T("stream.bottom")) {
		t.Fatal(tester.Texts())
	}
	click(t, tester, app.T("stream.bottom"))
	tester.Frame()
	if scroll.Y() != scroll.MaxY() {
		t.Fatalf("jump to bottom failed: y=%v maxY=%v", scroll.Y(), scroll.MaxY())
	}
	steps := app.streamTranscript(sampleStreamPR, feed.snapshot(), true)
	if !strings.Contains(steps, "read_file") || strings.Contains(steps, "正常完成") || !strings.Contains(steps, "90.0%") || !strings.Contains(steps, "91.3%") {
		t.Fatal("expected step details and independent worker and turn cache rates")
	}
	feed.apply(review.LiveStreamPacket{Op: "eof"})
	syncFrame(app, tester)
	if !tester.HasText(app.T("stream.ended")) {
		t.Fatal(tester.Texts())
	}
	app.openPR("example/chat", 7)
	syncFrame(app, tester)
	if app.activeWorkerFeed() != nil {
		t.Fatal("navigation retained stream")
	}
}

func showSampleRetryingWorkers(app *App) {
	showSampleDirections(app)
	snapshot := *app.snap
	workers := append([]review.LiveWorker(nil), snapshot.Live.Workers...)
	workers[1].State = review.WorkerRetrying
	workers[1].Turn = 4
	workers[1].Retry = 2
	workers[1].MaxRetries = 3
	workers[1].LastActivity = "retry 2/3 in 15s: stream truncated"
	snapshot.Live.Workers = workers
	app.snap = &snapshot
}

func TestWorkerRetryingDisplayAndWaitingCount(t *testing.T) {
	for _, tc := range []struct {
		lang   string
		status string
	}{
		{"zh", "重试中 2/3"},
		{"en", "Retrying 2/3"},
		{"ja", "再試行中 2/3"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			app, tester := newWindow(t, sampleClient())
			app.mu.Lock()
			app.lang = tc.lang
			app.mu.Unlock()
			showSampleRetryingWorkers(app)
			syncFrame(app, tester)
			click(t, tester, app.T("pr.directionDetails"))
			wantChip := app.Tf("pr.workerTurn", 4, tc.status)
			if !tester.HasText(wantChip) {
				t.Fatalf("missing retrying chip %q in %v", wantChip, tester.Texts())
			}
			// 1 active (worker 0) + 1 waiting (retrying worker 1); failed worker 2 is terminal.
			if !tester.HasText(app.Tf("pr.progress", 1, 1)) {
				t.Fatalf("expected active=1 waiting=1 progress badge, got %v", tester.Texts())
			}
			if !tester.HasText("retry 2/3 in 15s: stream truncated") {
				t.Fatalf("missing retry detail text in %v", tester.Texts())
			}
		})
	}
}

func TestWorkerFeedSnapshotCachesEntries(t *testing.T) {
	feed := &workerFeed{}
	if snap := feed.snapshot(); len(snap.entries) != 0 {
		t.Fatalf("expected empty snapshot, got %d entries", len(snap.entries))
	}
	feed.apply(review.LiveStreamPacket{
		Op:    "add",
		Entry: &review.LiveStreamEntry{Seq: 1, Turn: 1, Kind: "text", Text: "hello"},
	})
	s1 := feed.snapshot()
	s2 := feed.snapshot()
	if len(s1.entries) != 1 || len(s2.entries) != 1 {
		t.Fatalf("unexpected snapshot lengths: %d, %d", len(s1.entries), len(s2.entries))
	}
	if &s1.entries[0] != &s2.entries[0] {
		t.Fatal("unchanged snapshot cloned entries slice")
	}
	if allocs := testing.AllocsPerRun(50, func() { _ = feed.snapshot() }); allocs != 0 {
		t.Fatalf("expected 0 allocs on cached snapshot, got %v", allocs)
	}

	// Metadata-only updates must preserve the cached entry slice.
	feed.apply(review.LiveStreamPacket{
		Op:     "worker",
		Worker: &review.LiveWorker{ID: "w1", Turn: 2, State: review.WorkerStreaming},
	})
	s3 := feed.snapshot()
	if &s3.entries[0] != &s1.entries[0] {
		t.Fatal("worker metadata packet invalidated cached entries slice")
	}

	// Appending to the tail must invalidate entriesSnap without mutating s1.
	feed.apply(review.LiveStreamPacket{
		Op:    "append",
		Entry: &review.LiveStreamEntry{Seq: 1, Turn: 1, Kind: "text", Text: " world"},
	})
	s4 := feed.snapshot()
	if &s4.entries[0] == &s1.entries[0] {
		t.Fatal("append reused stale entriesSnap backing array")
	}
	if s1.entries[0].Text != "hello" || s4.entries[0].Text != "hello world" {
		t.Fatalf("snapshot immutability broken: before=%q after=%q", s1.entries[0].Text, s4.entries[0].Text)
	}

	// truncate_turn must invalidate entriesSnap and return empty when all text is truncated.
	feed.apply(review.LiveStreamPacket{
		Op:    "truncate_turn",
		Entry: &review.LiveStreamEntry{Turn: 1},
	})
	s5 := feed.snapshot()
	if len(s5.entries) != 0 {
		t.Fatalf("expected empty snapshot after truncate_turn, got %+v", s5.entries)
	}

	// Verify sameStreamSnapshot compares all six scalar fields.
	base := streamSnapshot{revision: 1, connected: true}
	if !sameStreamSnapshot(base, base) {
		t.Fatal("identical snapshots compared unequal")
	}
	for name, mutated := range map[string]streamSnapshot{
		"revision":     {revision: 2, connected: true},
		"connected":    {revision: 1, connected: false},
		"ended":        {revision: 1, connected: true, ended: true},
		"truncated":    {revision: 1, connected: true, truncated: true},
		"reconnecting": {revision: 1, connected: true, reconnecting: 1},
		"err":          {revision: 1, connected: true, err: errors.New("drop")},
	} {
		if sameStreamSnapshot(base, mutated) {
			t.Fatalf("sameStreamSnapshot ignored %s change", name)
		}
	}
}

func TestWorkerStreamDialogKeyedRowReuseAndUpdates(t *testing.T) {
	app, tester := newWindow(t, sampleClient())
	defer app.closeWorkerStream()
	showSampleDirections(app)

	feed := &workerFeed{
		pr:         sampleStreamPR,
		cancel:     func() {},
		epoch:      app.snap.accountEpoch,
		generation: app.snap.generation,
		viewer:     streamViewer{open: true, follow: true},
	}
	feed.worker = app.snap.Live.Workers[0]
	app.workerFeed = feed

	// Connecting -> empty -> reconnecting -> interrupted error transitions without revision bumps.
	syncFrame(app, tester)
	if !tester.HasText(app.T("stream.connecting")) {
		t.Fatalf("expected connecting state, got %v", tester.Texts())
	}
	feed.mu.Lock()
	feed.connected = true
	feed.mu.Unlock()
	syncFrame(app, tester)
	if !tester.HasText(app.T("stream.empty")) || tester.HasText(app.T("stream.connecting")) {
		t.Fatalf("expected empty state after connect, got %v", tester.Texts())
	}
	feed.mu.Lock()
	feed.reconnecting = 2
	feed.mu.Unlock()
	syncFrame(app, tester)
	if !tester.HasText(app.Tf("stream.reconnecting", 2, maxWorkerReconnects)) {
		t.Fatalf("expected reconnecting banner, got %v", tester.Texts())
	}
	feed.mu.Lock()
	feed.reconnecting = 0
	feed.err = errors.New("stream lost")
	feed.mu.Unlock()
	syncFrame(app, tester)
	if !tester.HasText(app.T("stream.interrupted")) || tester.HasText(app.T("stream.empty")) {
		t.Fatalf("expected interrupted banner without empty state, got %v", tester.Texts())
	}
	feed.mu.Lock()
	feed.err = nil
	feed.mu.Unlock()

	// Populate 30 entries ending with a streaming text entry.
	for i := 1; i <= 29; i++ {
		feed.apply(review.LiveStreamPacket{
			Op:    "add",
			Entry: &review.LiveStreamEntry{Seq: uint64(i), Turn: 1, Kind: "tool_start", Tool: fmt.Sprintf("tool-%02d", i)},
		})
	}
	feed.apply(review.LiveStreamPacket{
		Op:    "add",
		Entry: &review.LiveStreamEntry{Seq: 30, Turn: 1, Kind: "text", Text: "alpha"},
	})
	syncFrame(app, tester)
	settleFrames(tester)
	if !tester.HasText("alpha") || !tester.HasText("tool-01") {
		t.Fatalf("missing initial rows: %v", tester.Texts())
	}

	// Unrelated app.bump() must neither clone entries nor rebuild any row widgets.
	snapBefore := feed.snapshot()
	statsBefore := tester.Stats()
	app.bump()
	tester.Frame()
	statsAfter := tester.Stats()
	snapAfter := feed.snapshot()
	if &snapBefore.entries[0] != &snapAfter.entries[0] {
		t.Fatal("unrelated app.bump() cloned entries slice")
	}
	if made := statsAfter.Made - statsBefore.Made; made != 0 {
		t.Fatalf("unrelated app.bump() rebuilt %d UI nodes, want 0", made)
	}

	// Single-token append must update the tail row while keeping earlier rows mounted.
	statsBefore = tester.Stats()
	feed.apply(review.LiveStreamPacket{
		Op:    "append",
		Entry: &review.LiveStreamEntry{Seq: 30, Turn: 1, Kind: "text", Text: "-beta"},
	})
	app.bump()
	tester.Frame()
	statsAfter = tester.Stats()
	if !tester.HasText("alpha-beta") {
		t.Fatalf("append did not update rendered text: %v", tester.Texts())
	}
	// Each streamRow creates ~6-10 nodes; 30 rebuilt rows would create ~180+ nodes.
	if made := statsAfter.Made - statsBefore.Made; made == 0 || made > 30 {
		t.Fatalf("single-token append made %d nodes, expected only tail row rebuild (1..30)", made)
	}

	// Switching between Steps and All filters and restores text rows accurately.
	click(t, tester, app.T("stream.steps"))
	if tester.HasText("alpha-beta") || !tester.HasText("tool-29") {
		t.Fatalf("Steps mode failed to filter text rows: %v", tester.Texts())
	}
	click(t, tester, app.T("stream.all"))
	if !tester.HasText("alpha-beta") {
		t.Fatalf("All mode failed to restore text rows: %v", tester.Texts())
	}

	// truncate_turn removes turn-1 text while keeping tool steps.
	feed.apply(review.LiveStreamPacket{
		Op:    "truncate_turn",
		Entry: &review.LiveStreamEntry{Turn: 1},
	})
	syncFrame(app, tester)
	if tester.HasText("alpha-beta") || !tester.HasText("tool-29") {
		t.Fatalf("truncate_turn did not update rendered rows: %v", tester.Texts())
	}

	// gapBefore renders the gap indicator and entry text.
	feed.apply(review.LiveStreamPacket{
		Op:    "append",
		Entry: &review.LiveStreamEntry{Seq: 35, Turn: 2, Kind: "text", Text: "after-gap"},
	})
	syncFrame(app, tester)
	if !tester.HasText(app.T("stream.gap")) || !tester.HasText("after-gap") {
		t.Fatalf("gapBefore entry not rendered: %v", tester.Texts())
	}

	// Buffer eviction beyond maxStreamEntries sets truncated and evicts oldest entry.
	for i := 36; i <= 36+maxStreamEntries; i++ {
		feed.apply(review.LiveStreamPacket{
			Op:    "add",
			Entry: &review.LiveStreamEntry{Seq: uint64(i), Turn: 3, Kind: "status", Text: fmt.Sprintf("evict-%d", i)},
		})
	}
	syncFrame(app, tester)
	if !feed.truncated || !tester.HasText(app.T("stream.gap")) || tester.HasText("tool-01") || !tester.HasText(fmt.Sprintf("evict-%d", 36+maxStreamEntries)) {
		t.Fatalf("buffer eviction did not update view: truncated=%v", feed.truncated)
	}
}

func TestWorkerFeedWorkerMutationsIncrementRevision(t *testing.T) {
	t.Run("apply worker and eof packets", func(t *testing.T) {
		app, tester := newWindow(t, sampleClient())
		defer app.closeWorkerStream()
		showSampleDirections(app)

		initial := app.snap.Live.Workers[0]
		initial.Turn = 1
		initial.Model = "model/initial"
		initial.State = review.WorkerThinking
		initial.Usage = nil

		feed := &workerFeed{
			pr:             sampleStreamPR,
			cancel:         func() {},
			epoch:          app.snap.accountEpoch,
			generation:     app.snap.generation,
			streamSnapshot: streamSnapshot{worker: initial, connected: true},
			viewer:         streamViewer{open: true, follow: true},
		}
		app.workerFeed = feed
		syncFrame(app, tester)
		settleFrames(tester)
		if !tester.HasText("model/initial") || !tester.HasText(app.Tf("stream.turn", 1)) {
			t.Fatalf("missing initial worker metadata: %v", tester.Texts())
		}

		// Op "worker" mutating worker metadata must increment revision and update viewMemo.
		before := feed.snapshot()
		updated := initial
		updated.Turn = 4
		updated.Model = "model/upgraded"
		updated.State = review.WorkerStreaming
		updated.Usage = &llm.Usage{CacheRead: 9000, UncachedInput: 1000, Output: 500}
		feed.apply(review.LiveStreamPacket{Op: "worker", Worker: &updated})
		after := feed.snapshot()
		if after.revision != before.revision+1 {
			t.Fatalf("worker packet did not increment revision: %d -> %d", before.revision, after.revision)
		}
		if sameStreamSnapshot(before, after) {
			t.Fatal("sameStreamSnapshot treated worker metadata update as unchanged")
		}
		syncFrame(app, tester)
		if !tester.HasText("model/upgraded") || !tester.HasText(app.Tf("stream.turn", 4)) || !tester.HasText("90.0%") {
			t.Fatalf("worker metadata update did not refresh dialog: %v", tester.Texts())
		}

		// Op "eof" with updated worker metadata must also increment revision and refresh dialog.
		beforeEOF := feed.snapshot()
		done := updated
		done.Turn = 5
		done.State = review.WorkerDone
		feed.apply(review.LiveStreamPacket{Op: "eof", Worker: &done})
		afterEOF := feed.snapshot()
		if afterEOF.revision != beforeEOF.revision+1 {
			t.Fatalf("eof packet did not increment revision: %d -> %d", beforeEOF.revision, afterEOF.revision)
		}
		if sameStreamSnapshot(beforeEOF, afterEOF) {
			t.Fatal("sameStreamSnapshot treated eof worker update as unchanged")
		}
		syncFrame(app, tester)
		if !tester.HasText(app.Tf("stream.turn", 5)) || !tester.HasText(app.T("stream.ended")) {
			t.Fatalf("eof worker metadata update did not refresh dialog: %v", tester.Texts())
		}
	})

	t.Run("reconnect replay swap updates worker metadata and revision", func(t *testing.T) {
		client := sampleClient()
		app, tester := newWindow(t, client)
		defer app.closeWorkerStream()
		showSampleDirections(app)

		baseWorker := app.snap.Live.Workers[0]
		baseWorker.Turn = 2
		baseWorker.Model = "model/before-reconnect"
		baseWorker.State = review.WorkerThinking

		replayedWorker := baseWorker
		replayedWorker.Turn = 7
		replayedWorker.Model = "model/after-reconnect"
		replayedWorker.State = review.WorkerStreaming
		replayedWorker.EventCount = 1

		attempt := 0
		client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
			attempt++
			if attempt == 1 {
				w := baseWorker
				emit(review.LiveStreamPacket{Op: "worker", Worker: &w})
				emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Turn: 2, Kind: "text", Text: "first-chunk"}})
				return io.ErrUnexpectedEOF
			}
			w := replayedWorker
			emit(review.LiveStreamPacket{Op: "worker", Worker: &w})
			emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Turn: 2, Kind: "text", Text: "first-chunk"}})
			<-ctx.Done()
			return ctx.Err()
		}

		app.openWorkerStream(sampleStreamPR, baseWorker)
		framesUntil(t, tester, func() bool {
			return tester.HasText("model/after-reconnect") && tester.HasText(app.Tf("stream.turn", 7))
		})
		feed := app.activeWorkerFeed()
		if feed == nil {
			t.Fatal("expected active worker feed after reconnect")
		}
		snap := feed.snapshot()
		if snap.worker.Model != "model/after-reconnect" || snap.worker.Turn != 7 {
			t.Fatalf("unexpected worker metadata after replay swap: %+v", snap.worker)
		}
		if snap.revision < 3 {
			t.Fatalf("expected revision to advance across initial packets and replay swap, got %d", snap.revision)
		}
	})
}

func seedBenchmarkWorkerStream(b *testing.B, rows int) (*App, *ui.Tester, *workerFeed, uint64) {
	b.Helper()
	app, tester := newWindow(b, sampleClient())
	b.Cleanup(app.closeWorkerStream)
	showSampleDirections(app)
	feed := &workerFeed{
		pr:         sampleStreamPR,
		cancel:     func() {},
		epoch:      app.snap.accountEpoch,
		generation: app.snap.generation,
		viewer:     streamViewer{open: true, follow: true},
	}
	feed.worker = app.snap.Live.Workers[0]
	feed.worker.Usage = &llm.Usage{CacheRead: 180000, UncachedInput: 20000, Output: 4200}
	base := time.Now().Add(-time.Duration(rows) * time.Second)
	for i := 1; i < rows; i++ {
		turn := (i-1)/4 + 1
		var entry review.LiveStreamEntry
		switch i % 4 {
		case 1:
			entry = review.LiveStreamEntry{Seq: uint64(i), At: base.Add(time.Duration(i) * time.Second), Kind: "turn_start", Turn: turn}
		case 2:
			entry = review.LiveStreamEntry{Seq: uint64(i), At: base.Add(time.Duration(i) * time.Second), Kind: "tool_start", Turn: turn, Tool: "read_file", ArgsSummary: fmt.Sprintf("internal/review/file_%d.go  ·  1–80", i)}
		case 3:
			entry = review.LiveStreamEntry{Seq: uint64(i), At: base.Add(time.Duration(i) * time.Second), Kind: "tool_done", Turn: turn, Tool: "read_file", DurationMs: 24}
		default:
			entry = review.LiveStreamEntry{Seq: uint64(i), At: base.Add(time.Duration(i) * time.Second), Kind: "text", Turn: turn, Text: fmt.Sprintf("Checked branch %d for slot release.", i)}
		}
		feed.apply(review.LiveStreamPacket{Op: "add", Entry: &entry})
	}
	tailSeq := uint64(rows)
	feed.apply(review.LiveStreamPacket{
		Op:    "add",
		Entry: &review.LiveStreamEntry{Seq: tailSeq, At: time.Now(), Kind: "text", Turn: rows/4 + 2, Text: "streaming"},
	})
	app.workerFeed = feed
	syncFrame(app, tester)
	settleFrames(tester)
	return app, tester, feed, tailSeq
}

func BenchmarkWorkerStreamDialogTick(b *testing.B) {
	for _, rows := range []int{50, 150, 300} {
		b.Run(fmt.Sprintf("unrelated_bump/%d", rows), func(b *testing.B) {
			app, tester, _, _ := seedBenchmarkWorkerStream(b, rows)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				app.bump()
				tester.Frame()
			}
		})
		b.Run(fmt.Sprintf("append_token/%d", rows), func(b *testing.B) {
			app, tester, feed, tailSeq := seedBenchmarkWorkerStream(b, rows)
			now := time.Now()
			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				i++
				feed.mu.Lock()
				if i%64 == 0 && len(feed.entries) > 0 {
					feed.entries[len(feed.entries)-1].Text = "streaming"
				}
				feed.apply(review.LiveStreamPacket{
					Op:    "append",
					Entry: &review.LiveStreamEntry{Seq: tailSeq, At: now.Add(time.Duration(i) * time.Millisecond), Kind: "text", Text: " x"},
				})
				feed.mu.Unlock()
				app.bump()
				tester.Frame()
			}
		})
	}
}
