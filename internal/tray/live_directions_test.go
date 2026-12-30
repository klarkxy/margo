package tray

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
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

func TestLiveDirectionsStayReadableOnRefresh(t *testing.T) {
	a, tt := newWindow(t, sampleClient())
	showManyDirections(a)
	syncFrame(a, tt)
	plan := a.snap.Live.PRs[0].Directions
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
			tt, done := newScopedTester(t, a.View, dim[0], dim[1], ui.TesterOptions{Dark: dark})
			shot := func(name string) {
				tt.MoveTo(ui.Point{X: 1, Y: 1})
				settleFrames(tt)
				if dark {
					name += "-dark"
				}
				writePNG(t, filepath.Join(dir, fmt.Sprintf("live-%.0f-%s.png", dim[0], name)), tt)
			}
			shot("active")
			click(t, tt, a.snap.Live.PRs[0].Directions[1].Label)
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
			done()
		}
	}
}
