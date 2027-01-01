package tray

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

func showManyDirections(a *App) {
	showSampleDirections(a)
	a.prs.filter, a.prs.scope, a.prs.filterChosen = prFilterActive, queueRunning, true
	labels := []string{"配置加载与默认值", "任务取消后释放名额", "断点恢复与记录完整性", "标签和状态更新", "同版本重复提交", "诊断信息脱敏", "仓库访问范围", "清理旧缓存", "分组边界", "手动重试", "发布前的版本检查"}
	s := a.snap
	plan := make([]review.LiveDirection, len(labels))
	var workers []review.LiveWorker
	for i, title := range labels {
		d := review.LiveDirection{WorkerName: fmt.Sprintf("reviewer-d%d", i+1), Label: fmt.Sprintf("%d. %s", i+1, title), State: "done", Focus: "核对 " + title, Questions: []string{"状态变更后是否还能继续操作？"}, Files: []string{"internal/example/jobs.go"}}
		if i == 1 || i == 8 {
			d.State = ""
			w := review.LiveWorker{PR: sampleStreamPR, AttemptID: "att-run", ID: d.WorkerName, Name: d.WorkerName, Kind: "reviewer", Label: d.Label, State: review.WorkerThinking,
				Model: "example/review", Turn: 6, UpdatedAt: time.Now(), Usage: &llm.Usage{UncachedInput: 7200, CacheRead: 64800, Output: 360}}
			if i == 8 {
				w.State = review.WorkerStreaming
				w.Turn = 4
			}
			workers = append(workers, w)
		}
		plan[i] = d
	}
	s.Live.PRs[0].Directions = plan
	s.Live.Workers = workers
	for i, item := range s.Items {
		if item.Key == sampleStreamPR {
			item.View.Running.Stage = "directions 9/11"
			s.Items[i].Title = "fix: resume reviews after a service restart"
		}
	}
}

func TestLiveHandoffRequiresExplicitWorkerState(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	a.snap.Live.Workers[0].HomeModel = "provider/previous"
	a.snap.Live.Workers[0].Retry = 1
	for _, outcome := range []string{"", "resumed", "compacted", "restarted", "unknown", ""} {
		a.snap.Live.Workers[0].Handoff = outcome
		syncFrame(a, tt)
		if tt.HasText(a.snap.Live.PRs[0].Directions[1].Label) || !tt.HasText(a.stage("directions 9/11")) {
			t.Fatalf("handoff %q changed visible progress: %v", outcome, tt.Texts())
		}
		for _, key := range []string{"resumed", "compacted", "restarted"} {
			if tt.HasText(a.T("pr.handoff."+key)) != (outcome == key) {
				t.Fatalf("handoff %q, incorrect %q notice: %v", outcome, key, tt.Texts())
			}
		}
	}
}

func TestLiveDirectionsStayReadableOnRefresh(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	syncFrame(a, tt)
	plan := a.snap.Live.PRs[0].Directions
	click(t, tt, a.T("pr.directionDetails"))
	finished := a.Tf("stream.finished", 9)
	if !tt.HasText(finished) || tt.HasText(plan[0].Label) || tt.HasText(a.T("stream.view")) || tt.HasText("example/review") || tt.HasText(a.Tf("pr.progress", 2, 0)) {
		t.Fatal(tt.Texts())
	}
	click(t, tt, plan[1].Label)
	if !tt.HasText(plan[1].Focus) || !tt.HasText("example/review") || !tt.HasText("90.0%") || !tt.HasText(a.T("stream.view")) {
		t.Fatal(tt.Texts())
	}
	a.snap.Live.Workers[0].State = review.WorkerDone
	plan[1].State = "done"
	syncFrame(a, tt)
	if !tt.HasText(plan[1].Focus) {
		t.Fatal("expanded worker disappeared on completion")
	}
	a.snap.Live.Workers = a.snap.Live.Workers[1:]
	syncFrame(a, tt)
	if !tt.HasText(plan[1].Focus) || tt.HasText(a.T("stream.view")) {
		t.Fatal("expired stream kept a stale action or lost the plan")
	}
	click(t, tt, plan[8].Label)
	if tt.HasText(plan[1].Focus) || !tt.HasText(plan[8].Focus) {
		t.Fatal("more than one row expanded")
	}
	click(t, tt, a.Tf("stream.finished", 10))
	if !tt.HasText(plan[0].Label) {
		t.Fatal("completed directions no longer accessible")
	}
	click(t, tt, plan[0].Label)
	if !tt.HasText(plan[0].Focus) || tt.HasText(plan[8].Focus) {
		t.Fatal("wrong task details")
	}
}

func TestLiveDirectionLegacyCompletion(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	d := &a.snap.Live.PRs[0].Directions[1]
	syncFrame(a, tt)
	click(t, tt, a.T("pr.directionDetails"))
	click(t, tt, d.Label)
	// The worker can finish one refresh before the direction does.
	a.snap.Live.Workers[0].State = review.WorkerDone
	syncFrame(a, tt)
	if !tt.HasText(a.T("stream.view")) {
		t.Fatal("lost the standalone replay")
	}
	d.State = "done"
	syncFrame(a, tt)
	if !tt.HasText(d.Focus) || !tt.HasText(a.T("stream.view")) {
		t.Fatal("lost the selected replay when it rejoined the plan")
	}
	click(t, tt, d.Label)
	syncFrame(a, tt)
	if tt.HasText(a.T("stream.view")) {
		t.Fatal("explicitly closed replay reopened")
	}
}

func TestLiveDirectionCompletedSnapshot(t *testing.T) {
	d := review.LiveDirection{WorkerName: "reviewer-d1", Label: "1. Scope", State: "done"}
	w := review.LiveWorker{ID: "first", Name: d.WorkerName, Label: d.Label, State: review.WorkerRunning, ActiveTools: []string{"read_file"}}
	for _, pass := range []uint64{0, 1} {
		d.PassID, w.PassID = pass, pass
		workers := []review.LiveWorker{w}
		rows := liveRows("run", []review.LiveDirection{d}, workers)
		if len(rows) != 1 || rows[0].worker.ID != w.ID || rows[0].worker.State != review.WorkerDone || len(rows[0].worker.ActiveTools) != 0 {
			t.Errorf("pass %d: stale worker outlived completion: %+v", pass, rows)
		}
		if workers[0].State != w.State || len(workers[0].ActiveTools) != 1 {
			t.Fatal("modified the service snapshot")
		}
	}
}

func TestLiveDirectionEarlierSnapshot(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	live := &a.snap.Live
	for i := range live.PRs[0].Directions {
		live.PRs[0].Directions[i].PassID = 2
	}
	live.Workers[0].PassID, live.Workers[1].PassID = 1, 2
	syncFrame(a, tt)
	click(t, tt, a.T("pr.directionDetails"))
	for _, state := range []review.WorkerState{review.WorkerRunning, review.WorkerQueued} {
		live.Workers[0].State = state
		syncFrame(a, tt)
		if !tt.HasText(a.Tf("stream.earlier", 1)) {
			t.Errorf("previous pass still grouped as %s", state)
		}
	}
}

func TestLiveDirectionPicker(t *testing.T) {
	for _, change := range []string{"reorder", "replace", "refresh"} {
		t.Run(change, func(t *testing.T) {
			a, tt := newWindow(t, sampleClient())
			defer a.closeWorkerStream()
			showSampleWorkerStream(a)
			current := review.LiveWorker{AttemptID: "att-run", ID: "plan", Kind: "planner", State: review.WorkerDone}
			a.workerFeed.worker = current
			old := review.LiveWorker{AttemptID: current.AttemptID, ID: "first", PassID: 1, Kind: "reviewer",
				Name: "reviewer-d1", Label: "1. Scope", State: review.WorkerFailed}
			next := old
			next.ID, next.PassID, next.State = "second", 2, review.WorkerRunning
			a.snap.Live.Workers = []review.LiveWorker{next, old, current}
			syncFrame(a, tt)
			click(t, tt, a.T("stream.switch"))
			option := old.Label + " (2)"
			a.snap.Live.Workers[0].Turn++
			syncFrame(a, tt)
			if !tt.HasText(option) {
				t.Fatal("ordinary progress closed the menu")
			}
			next.State = review.WorkerFailed
			a.snap.Live.Workers = []review.LiveWorker{old, next, current}
			if change == "refresh" {
				syncFrame(a, tt)
				if tt.HasText(option) {
					t.Fatal("stale menu remained open after same-label workers swapped")
				}
				return
			}
			want := old
			if change == "replace" {
				a.snap.Live.Workers[0].PassID = 3
				want = current
			}
			// A click may arrive before the next frame rebuilds the menu.
			click(t, tt, option)
			if got := a.activeWorkerFeed().snapshot().worker; !sameLiveWorker(got, want) {
				t.Fatalf("opened %s pass %d, want %s pass %d", got.ID, got.PassID, want.ID, want.PassID)
			}
		})
	}
}

func TestLiveDirectionFollowsQueuedRowAcrossGroups(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	plan := a.snap.Live.PRs[0].Directions
	for _, i := range []int{0, 2, 3, 4} {
		plan[i].State = ""
	}
	plan[0].PassID = 1
	syncFrame(a, tt)
	click(t, tt, a.T("pr.directionDetails"))
	click(t, tt, a.Tf("stream.queued", 4))
	click(t, tt, plan[0].Label)
	if !tt.HasText(plan[0].Focus) {
		t.Fatal("queued details missing")
	}
	w := review.LiveWorker{ID: "first", AttemptID: "att-run", PassID: 1, Name: plan[0].WorkerName, Label: plan[0].Label, State: review.WorkerRunning}
	a.snap.Live.Workers = append(a.snap.Live.Workers, w)
	syncFrame(a, tt)
	if !tt.HasText(plan[0].Focus) || !tt.HasText(a.T("stream.view")) {
		t.Fatal("selection did not follow the running worker")
	}
	a.snap.Live.Workers[2].State = review.WorkerDone
	plan[0].State = "done"
	syncFrame(a, tt)
	if !tt.HasText(plan[0].Focus) || !tt.HasText(a.Tf("stream.finished", 5)) {
		t.Fatal("selection was hidden by the completed group", tt.Texts())
	}
	a.snap.Live.Workers = a.snap.Live.Workers[:2]
	syncFrame(a, tt)
	if !tt.HasText(plan[0].Focus) || tt.HasText(a.T("stream.view")) {
		t.Fatal("expired replay replaced the selected plan")
	}
	click(t, tt, a.Tf("stream.finished", 5))
	click(t, tt, a.Tf("stream.finished", 6))
	syncFrame(a, tt)
	if tt.HasText(plan[0].Focus) {
		t.Fatal("explicitly folded group reopened on refresh")
	}
}

func TestLiveReviewScopeRestoresVisibleSelection(t *testing.T) {
	// All restores a distant row. Active moves the running review to the top.
	for _, tc := range []struct {
		name              string
		filter, row, next int
	}{
		{"all", prFilterAll, 24, 25},
		{"active", prFilterActive, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, tt := newWindow(t, sampleClient())
			showManyDirections(a)
			a.prs.filter = tc.filter
			target, ok := a.selectedPR()
			if !ok || target.Key != sampleStreamPR {
				t.Fatal("missing running PR")
			}
			items := make([]PRItem, 30)
			for i := range items {
				key := prKey("example/app", i+1)
				items[i] = PRItem{Key: key, Repo: "example/app", Number: i + 1, Title: key, Kind: kindQueued}
			}
			items[24] = target
			a.snap.Items = items
			syncFrame(a, tt)
			pickStatus(t, tt, a, scopeButton(a, queueRunning))
			settleFrames(tt)
			label := target.Key + " " + target.Title + " " + a.T(kindKey(target.Kind))
			row, found := tt.AccessByRole(ui.RoleListItem, label)
			if a.prs.selected != target.Key || a.prs.row != tc.row || !found || !row.Selected || row.Offscreen || row.Bounds.H <= 0 {
				t.Fatalf("selected %q at %d, found=%v, bounds=%v", a.prs.selected, a.prs.row, found, row.Bounds)
			}
			tt.ClickAt(ui.Point{X: row.Bounds.X + row.Bounds.W/2, Y: row.Bounds.Y + row.Bounds.H/2})
			tt.Frame()
			tt.Key(0, ui.KeyDown)
			settleFrames(tt)
			if a.prs.selected != items[tc.next].Key {
				t.Fatalf("keyboard moved to %q, want %q", a.prs.selected, items[tc.next].Key)
			}
		})
	}
}

func TestLiveDirectionKeepsOpenReplayOnFailover(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		a, tt := newWindow(t, sampleClient())
		showManyDirections(a)
		live := &a.snap.Live
		d := &live.PRs[0].Directions[1]
		old := &live.Workers[0]
		old.State, old.Error, d.State = review.WorkerFailed, "first pass failed", "failed"
		if !legacy {
			d.PassID, old.PassID = 1, 1
		}
		syncFrame(a, tt)
		click(t, tt, a.T("pr.directionDetails"))
		click(t, tt, d.Label)
		next := *old
		next.ID, next.Model, next.State, next.Error = "second", "example/second", review.WorkerRunning, ""
		d.State = ""
		if !legacy {
			d.PassID, next.PassID = 2, 2
		}
		live.Workers = append(live.Workers, next)
		syncFrame(a, tt)
		if !tt.HasText(old.Model) || tt.HasText(next.Model) || !tt.HasText(a.T("stream.view")) {
			t.Fatalf("legacy=%v: expanded replay switched models: %v", legacy, tt.Texts())
		}
		live.Workers = live.Workers[1:]
		syncFrame(a, tt)
		if tt.HasText(a.T("stream.view")) || tt.HasText(old.Error) {
			t.Fatalf("legacy=%v: expired replay left a stale action", legacy)
		}
	}
}

func TestLiveDirectionStreamRejectsRecycledID(t *testing.T) {
	client := sampleClient()
	a, tt := newWindow(t, client)
	defer a.closeWorkerStream()
	showManyDirections(a)
	a.snap.Live.PRs[0].Directions[1].PassID = 2
	a.snap.Live.Workers[0].PassID = 2
	current := a.snap.Live.Workers[0]
	old := current
	old.PassID = 1
	client.streamWorker = func(ctx context.Context, id string, emit func(review.LiveStreamPacket)) error {
		emit(review.LiveStreamPacket{Op: "worker", Worker: &current})
		emit(review.LiveStreamPacket{Op: "add", Entry: &review.LiveStreamEntry{Seq: 1, Kind: "text", Text: "second pass output"}})
		emit(review.LiveStreamPacket{Op: "eof", Worker: &current})
		return ctx.Err()
	}
	a.openWorkerStream(sampleStreamPR, old)
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return tt.HasText(a.T("pr.changed")) })
	if tt.HasText("second pass output") {
		t.Fatal("accepted output from a later pass")
	}
	click(t, tt, a.T("stream.switch"))
	click(t, tt, current.Label)
	framesUntil(t, tt, func() bool { return tt.HasText("second pass output") })
}

func TestLiveDirectionReplayAcrossPasses(t *testing.T) {
	old := review.LiveWorker{ID: "first", PassID: 1, Name: "reviewer-d1", Kind: "reviewer", Label: "1. Scope", State: review.WorkerFailed, Error: "old error"}
	d := review.LiveDirection{WorkerName: old.Name, Label: old.Label, Focus: "scope", State: "failed", PassID: old.PassID}
	first := liveRows("run", []review.LiveDirection{d}, []review.LiveWorker{old})[0]
	d.PassID = 2
	for _, state := range []string{"", "reused", "failed", "done"} {
		d.State = state
		rows := liveRows("run", []review.LiveDirection{d}, []review.LiveWorker{old})
		if len(rows) != 2 || rows[0].worker.ID != "" || rows[0].worker.State != review.WorkerState(fallback(state, "queued")) ||
			rows[0].key == first.key || rows[1].key != first.key || rows[1].worker.ID != old.ID {
			t.Fatalf("previous replay leaked into %q: %+v", state, rows)
		}
	}
	d.State = ""
	queued := liveRows("run", []review.LiveDirection{d}, nil)[0]
	next := old
	next.ID, next.PassID, next.State, next.Error = "second", d.PassID, review.WorkerRunning, ""
	rows := liveRows("run", []review.LiveDirection{d}, []review.LiveWorker{old, next})
	if len(rows) != 2 || rows[0].key != queued.key || rows[0].worker.ID != next.ID || rows[1].key != first.key {
		t.Fatalf("selection jumped between passes: %+v", rows)
	}
	d.PassID, old.PassID = 0, 0 // Older services do not identify the current pass.
	for _, state := range []string{"", "reused", "done"} {
		d.State = state
		rows = liveRows("run", []review.LiveDirection{d}, []review.LiveWorker{old})
		if len(rows) != 2 || rows[0].worker.ID != "" || rows[1].worker.ID != old.ID {
			t.Fatalf("legacy %q plan inherited a stale failure: %+v", state, rows)
		}
	}
}

func TestLiveDirectionStateAndReplayIdentity(t *testing.T) {
	d := review.LiveDirection{WorkerName: "reviewer-d1", Label: "1. Scope", State: "failed"}
	w := review.LiveWorker{ID: "new", Name: d.WorkerName, Label: d.Label, State: review.WorkerDone, StartedAt: time.Now()}
	old := w
	old.ID, old.StartedAt = "old", w.StartedAt.Add(-time.Minute)
	unrelated := w
	unrelated.Label, unrelated.ID = "another plan", "different"
	workers := []review.LiveWorker{old, unrelated, w}
	rows := liveRows("one", []review.LiveDirection{d}, workers)
	var ids []string
	for _, r := range rows {
		ids = append(ids, r.worker.ID)
	}
	if !slices.Equal(ids, []string{"new", "old", "different"}) || rows[0].worker.State != review.WorkerFailed || workers[2].State != review.WorkerDone {
		t.Fatalf("wrong plan or lost stream: %+v", rows)
	}
	if liveRows("two", []review.LiveDirection{d}, workers)[0].key == rows[0].key {
		t.Fatal("expanded state crossed attempts")
	}
}

func TestLiveDirectionExpiredLegacyReplayDoesNotHijackReusedID(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showSampleDirections(a)
	attemptID := a.snap.Live.PRs[0].AttemptID
	a.snap.Live.PRs = nil
	a.snap.Live.Workers = []review.LiveWorker{{
		ID:        attemptID + ":reviewer-d1",
		AttemptID: attemptID,
		PR:        sampleStreamPR,
		Name:      "reviewer-d1",
		Kind:      "reviewer",
		Label:     "Old direction",
		State:     review.WorkerFailed,
		Error:     "old model failed",
		StartedAt: time.Unix(100, 0),
	}}
	syncFrame(a, tt)
	click(t, tt, a.T("pr.directionDetails"))
	click(t, tt, "Old direction")
	if a.prs.detail == nil || a.prs.detail.liveReplay == "" {
		t.Fatal("expected standalone legacy replay to be selected")
	}
	// Replay expires, then a new pass reuses the same worker ID with a new
	// StartedAt and plan row.
	a.snap.Live.Workers = nil
	syncFrame(a, tt)
	if a.prs.detail.liveReplay != "" || a.prs.detail.liveRow != "" {
		t.Fatalf("expired standalone replay remained selected: row=%q replay=%q", a.prs.detail.liveRow, a.prs.detail.liveReplay)
	}
	a.snap.Live.PRs = []api.LivePR{{
		AttemptID: attemptID,
		PR:        sampleStreamPR,
		Directions: []review.LiveDirection{{
			WorkerName: "reviewer-d1",
			Label:      "New direction",
			Focus:      "Brand new focus text",
		}},
	}}
	a.snap.Live.Workers = []review.LiveWorker{{
		ID:        attemptID + ":reviewer-d1",
		AttemptID: attemptID,
		PR:        sampleStreamPR,
		Name:      "reviewer-d1",
		Kind:      "reviewer",
		Label:     "New direction",
		State:     review.WorkerRunning,
		StartedAt: time.Unix(250, 0),
	}}
	syncFrame(a, tt)
	if tt.HasText("Brand new focus text") || a.prs.detail.liveRow != "" {
		t.Fatalf("reused worker ID hijacked selection: row=%q", a.prs.detail.liveRow)
	}
}

func TestWorkbenchShotsLiveProgress(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render live progress")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, dark := range []bool{false, true} {
		for _, dim := range [][2]float32{{1168, 720}, {800, 560}} {
			a := newTestApp(sampleClient())
			showManyDirections(a)
			a.snap.Live.PRs[0].Directions[1].PassID = 2
			a.snap.Live.Workers[0].PassID = 2
			tt, done := newScopedTester(t, a.View, dim[0], dim[1], ui.TesterOptions{Dark: dark})
			shot := func(name string) {
				tt.MoveTo(ui.Point{X: 1, Y: 1})
				settleFrames(tt)
				if dark {
					name += "-dark"
				}
				writePNG(t, filepath.Join(dir, fmt.Sprintf("live-%.0f-%s.png", dim[0], name)), tt)
			}
			a.snap.Live.Workers[0].Handoff = "resumed"
			syncFrame(a, tt)
			shot("handoff")
			click(t, tt, a.T("pr.directionDetails"))
			shot("active")
			click(t, tt, a.snap.Live.PRs[0].Directions[1].Label)
			if !tt.HasText(a.snap.Live.PRs[0].Directions[1].Focus) {
				t.Fatal("live detail screenshot requires an expanded direction")
			}
			shot("details")
			for i := range a.snap.Live.PRs[0].Directions {
				a.snap.Live.PRs[0].Directions[i].State = ""
			}
			for i, it := range a.snap.Items {
				if it.Key == sampleStreamPR {
					a.snap.Items[i].View.Running.Stage = "directions 0/11"
				}
			}
			a.snap.Live.PRs[0].Directions[7].Label = strings.Repeat("Long review title ", 9)
			syncFrame(a, tt)
			shot("queue")
			click(t, tt, a.Tf("stream.queued", 9))
			shot("queue-open")
			click(t, tt, a.Tf("stream.queued", 9))
			previous := a.snap.Live.Workers[0]
			previous.ID, previous.Model, previous.PassID = "earlier", "example/previous", 1
			previous.State, previous.Error = review.WorkerFailed, "Model unavailable"
			a.snap.Live.Workers = append(a.snap.Live.Workers, previous)
			syncFrame(a, tt)
			shot("earlier")
			click(t, tt, a.Tf("stream.earlier", 1))
			shot("earlier-open")
			done()
		}
	}
}
