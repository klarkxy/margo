package tray

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
)

func init() {
	for key, labels := range map[string][3]string{
		"queueCurrent": {"当前 PR %d", "Current PRs %d", "現在の PR %d"},
		"queueHistory": {"本页历史 %d", "History (%d on page)", "履歴 %d 件"},
		"older":        {"更早记录", "Older runs", "過去の履歴"},
		"recent":       {"最新记录", "Latest runs", "最新の履歴"},
		"end":          {"已到最早记录", "End of history", "最初の履歴です"},
		"counts":       {"执行中 %d · 待推进 %d", "Running %d · Pending %d", "実行中 %d · 待機中 %d"},
		"inventory":    {"仓库清单 %s · %d/%d", "Inventory %s · %d/%d", "リポジトリ一覧 %s · %d/%d"},
		"stale":        {"仓库清单待更新", "Inventory awaiting refresh", "一覧の更新待ち"},
		"unknown":      {"当前 PR 状态未知", "Current PR status unavailable", "現在の PR 状態は不明です"},
		"github":       {"GitHub 暂不可用，%d 个任务已顺延", "GitHub unavailable · %d deferred", "GitHub 一時停止中 · %d 件延期"},
		"probe":        {"最早 %s 再探测", "Next probe from %s", "次の確認は最短で %s"},
		"wait":         {"等待 GitHub 恢复", "Waiting for GitHub recovery", "GitHub の復旧待ち"},
		"scan":         {"最近完整扫描 %s", "Last full scan %s", "前回の完全スキャン %s"},
		"retry":        {"下次尝试 %s", "Next attempt %s", "次回の試行 %s"},
		"poll":         {"下轮扫描 %s", "Next poll %s", "次のスキャン %s"},
		"access":       {"请检查 PR 读取权限和仓库邀请", "Check PR read access and repository invitations", "PR の読み取り権限と招待を確認してください"},
		"scope":        {"请检查仓库监控范围", "Check watch scope", "監視範囲を確認してください"},
		"pending":      {"等待下一轮扫描", "Waiting for the next scan", "次のスキャン待ち"},
		"model":        {"模型暂缓至 %s", "Model paused until %s", "モデルは %s まで待機"},
	} {
		for i, lang := range []string{"zh", "en", "ja"} {
			stringTable[lang]["runs_"+key] = labels[i]
		}
	}
}

func (m *Model) runText(key string, args ...any) string {
	s := m.Text("runs_" + key)
	if len(args) > 0 {
		return fmt.Sprintf(s, args...)
	}
	return s
}

func (m *Model) runHealthLabels(prs []engine.PRView, d discoveryRead, status api.Status, fresh bool) []string {
	inv := d.inventory
	inventory := m.runText("stale")
	if d.err == nil && !d.updating && inv.State != "" && inv.State != "loading" && (status.InventoryVersion == "" || status.InventoryVersion == inv.InventoryVersion) {
		inventory = m.runText("inventory", m.discoveryLabel(inv.State), inv.Summary.Success, inv.Summary.InScope)
	}
	lines := []string{inventory}
	if !fresh {
		return append(lines, m.runText("unknown"))
	}
	var running, pending, deferred int
	var next time.Time
	unknown := false
	for _, pr := range prs {
		if prIsClosed(pr) {
			continue
		}
		if queueState(pr) == "unknown" {
			unknown = true
			continue
		}
		switch pr.Current.State {
		case "running":
			running++
		case "candidate", "ci", "verify", "retry":
			pending++
		case "github":
			pending++
			if pr.Current.Reason != "github_read_server" {
				continue
			}
			deferred++
			if at := pr.Current.NextAt; !at.IsZero() && (next.IsZero() || at.Before(next)) {
				next = at
			}
		}
	}
	if !unknown || running+pending > 0 {
		lines = append(lines, m.runText("counts", running, pending))
	}
	if status.Concurrency > 0 || status.Workers != nil {
		parts := make([]string, 0, 2)
		if status.Concurrency > 0 {
			parts = append(parts, fmt.Sprintf("%s %d/%d", m.Text("statusPRSlots"), running, status.Concurrency))
		}
		if w := status.Workers; w != nil {
			ws := fmt.Sprintf("%s %d/%d", m.Text("statusWorkerSlots"), w.Active, w.Limit)
			if w.Waiting > 0 {
				ws += fmt.Sprintf(" (+%d)", w.Waiting)
			}
			parts = append(parts, ws)
		}
		if len(parts) > 0 {
			lines = append(lines, strings.Join(parts, " · "))
		}
	}
	if unknown {
		lines = append(lines, m.runText("unknown"))
	}
	if deferred > 0 {
		probe := m.runText("wait")
		if !next.IsZero() {
			probe = m.runText("probe", next.Local().Format("15:04"))
		}
		lines = append(lines, m.runText("github", deferred)+" · "+probe)
	}
	if at := status.BreakerOpenUntil; at != nil && at.After(time.Now()) {
		lines = append(lines, m.runText("model", at.Local().Format("15:04")))
	}
	return lines
}

func (m *Model) runHealth(c *ui.Context, prs []engine.PRView) {
	m.mu.Lock()
	d, status, fresh := m.discovery, m.status, m.online && m.refresh.prs.err == nil
	m.mu.Unlock()
	p := pal(c)
	ui.Column(c).FillWidth().Gap(2).Children(func() {
		normalLimit := 1
		if status.Concurrency > 0 || status.Workers != nil {
			normalLimit = 2
		}
		for i, s := range m.runHealthLabels(prs, d, status, fresh) {
			color := p.TextMuted
			if i > normalLimit {
				color = p.Warning
			}
			ui.Text(c, s).FontSize(12).TextColor(color).FillWidth().Tooltip(s)
		}
	})
}

func (m *Model) scanProgress(r api.WatchRepo, d discoveryRead) string {
	inv := d.inventory
	parts := []string{m.runText("scan", watchTime(r.LastSuccessAt)), m.scanStatusLabel(r)}
	switch {
	case !r.InScope:
		parts = append(parts, m.runText("scope"))
	case scanDenied(r):
		parts = append(parts, m.runText("access"))
	case d.err != nil || d.updating:
		parts = append(parts, m.runText("stale"))
	case inv.Paused || inv.State == "paused":
		parts = append(parts, m.Text("discoveryPaused"))
	case r.NextRetryAt != nil:
		parts = append(parts, m.runText("retry", watchTime(r.NextRetryAt)))
	case inv.NextPollAt != nil:
		parts = append(parts, m.runText("poll", watchTime(inv.NextPollAt)))
	default:
		parts = append(parts, m.runText("pending"))
	}
	return strings.Join(parts, " · ")
}
