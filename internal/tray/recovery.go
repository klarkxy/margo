package tray

import (
	"strconv"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/feedback"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

func (a *App) retrySummary(it PRItem) string {
	cur := it.View.Current
	if cur == nil || it.Historical || it.Kind != kindQueued || cur.State != "retry" || cur.Retry <= 0 || cur.RetryLimit < cur.Retry {
		return ""
	}
	text := a.Tf("retry.ordinal", cur.Retry, cur.RetryLimit)
	if prev := cur.LastFailure; prev != nil && !prev.Canceled() && prev.Head != "" && strings.EqualFold(prev.Head, it.View.Head) {
		reason := a.failureText(prev)
		if key := "brief." + failureKey(prev); catalog[key] != (msg{}) {
			reason = a.T(key)
		}
		if reason != "" {
			text += " · " + firstLine(reason)
		}
	}
	return text
}

func (a *App) attemptDiagnostic(at *engine.AttemptView) {
	c := ui.Current()
	if at.Canceled() {
		muted(at.Error).Style(fillW).Selectable()
	} else {
		ui.Text(at.Error).Style(fillW, s.TextColor(colDangerInk)).Selectable()
	}
	actionButton(a.T("run.copy"), func() { c.WriteClipboard(at.Error); a.toast(a.T("common.copied")) })
}

func directionFraction(stage string) (float64, bool) {
	counts, ok := strings.CutPrefix(stage, "directions ")
	if !ok {
		return 0, false
	}
	first, last, ok := strings.Cut(counts, "/")
	if !ok {
		return 0, false
	}
	done, e1 := strconv.Atoi(first)
	total, e2 := strconv.Atoi(last)
	if e1 != nil || e2 != nil || done < 0 || total <= 0 || done > total {
		return 0, false
	}
	return float64(done) / float64(total), true
}

func (a *App) directionProgress(stage string) {
	if v, ok := directionFraction(stage); ok {
		feedback.ProgressBar(func() string { return a.stage(stage) }, func() float64 { return v }).Style(fillW)
	}
}

func init() {
	register(map[string]msg{
		"usage.retries":  {"自动重试 %d 次，成功 %d 次", "Automatic retries %d · Succeeded %d", "自動再試行 %d 件・成功 %d 件"},
		"usage.stopped":  {"已取消 %d 次", "Canceled %d", "キャンセル %d 件"},
		"retry.settings": {"重试设置", "Retry settings", "再試行設定"},
		"retry.ordinal":  {"第 %d 次重试，最多 %d 次", "Retry %d of %d", "再試行 %d / %d"},
		"run.copy":       {"复制错误信息", "Copy error", "エラーをコピー"},
	})
}
