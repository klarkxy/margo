package tray

import (
	"fmt"
	"strings"
)

var stringTable = map[string]map[string]string{
	"zh": {
		"serviceOffline": "服务未运行",
		"startService":   "启动服务",
		"pause":          "暂停轮询",
		"resume":         "恢复轮询",
		"retryAll":       "全部重试",
		"openMargo":      "打开 Margo",
		"quitTray":       "退出托盘",
		"openAtLogin":    "开机启动",
		"pull requests":  "PR 列表",
		"empty":          "暂无 PR",
		"running":        "运行中",
		"queued":         "排队中",
		"pending":        "待发布",
		"error":          "错误",
		"manual":         "等待手动触发",
		"publish":        "发布",
		"confirmPublish": "确认发布",
		"cancel":         "取消",
		"discardDraft":   "丢弃草稿",
		"rerun":          "重跑",
		"manualTrigger":  "手动触发",
		"retry":          "重试",
		"discard":        "丢弃",
		"rechecks":       "复查结果",
		"jobs":           "任务",
		"warnings":       "警告",
		"fullReview":     "完整复审",
		"details":        "详情",
		"author":         "作者",
		"tipOffline":     "Margo：服务离线",
		"tipCounts":      "Margo：%d 运行中，%d 排队中，%d 待发布，%d 错误",
		"draftReady0":    "Margo 看过 %s 了，没有意见",
		"draftReady1":    "Margo 对 %s 有 1 条意见",
		"draftReady":     "Margo 对 %s 有 %d 条意见",
		"draftPosted0":   "Margo 已在 %s 发布复查结果，没有新意见",
		"draftPosted1":   "Margo 已在 %s 发布了 1 条意见",
		"draftPosted":    "Margo 已在 %s 发布了 %d 条意见",
		"jobError":       "Margo 审查 %s 失败：%s",
	},
	"en": {
		"serviceOffline": "Service is not running",
		"startService":   "Start service",
		"pause":          "Pause polling",
		"resume":         "Resume polling",
		"retryAll":       "Retry all",
		"openMargo":      "Open Margo",
		"quitTray":       "Quit tray",
		"openAtLogin":    "Open at login",
		"pull requests":  "Pull requests",
		"empty":          "No pull requests",
		"running":        "Running",
		"queued":         "Queued",
		"pending":        "Ready to post",
		"error":          "Error",
		"manual":         "Manual trigger required",
		"publish":        "Post",
		"confirmPublish": "Confirm post",
		"cancel":         "Cancel",
		"discardDraft":   "Discard draft",
		"rerun":          "Run again",
		"manualTrigger":  "Trigger manually",
		"retry":          "Retry",
		"discard":        "Discard",
		"rechecks":       "Rechecks",
		"jobs":           "Jobs",
		"warnings":       "Warnings",
		"fullReview":     "Full review",
		"details":        "Details",
		"author":         "Author",
		"tipOffline":     "Margo: service offline",
		"tipCounts":      "Margo: %d running, %d queued, %d pending, %d errors",
		"draftReady0":    "Margo reviewed %s and has no comments",
		"draftReady1":    "Margo has 1 comment on %s",
		"draftReady":     "Margo has %d comments on %s",
		"draftPosted0":   "Margo posted a review on %s with no new comments",
		"draftPosted1":   "Margo posted 1 comment on %s",
		"draftPosted":    "Margo posted %d comments on %s",
		"jobError":       "Margo could not review %s: %s",
	},
}

func (m *Model) Language() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.Language == "en" {
		return "en"
	}
	return "zh"
}

func (m *Model) Text(key string) string {
	language := m.Language()
	if text := stringTable[language][key]; text != "" {
		return text
	}
	return stringTable["zh"][key]
}

func prRef(repo string, number int) string {
	return fmt.Sprintf("%s#%d", repo, number)
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(line)
}

func NotificationText(language string, event Event) (title, body, id string) {
	if language != "en" {
		language = "zh"
	}
	table := stringTable[language]
	switch event := event.(type) {
	case EventDraftReady:
		ref := prRef(event.Repo, event.Number)
		if event.Findings == 0 {
			body = fmt.Sprintf(table["draftReady0"], ref)
		} else if language == "en" {
			if event.Findings == 1 {
				body = fmt.Sprintf(table["draftReady1"], ref)
			} else {
				body = fmt.Sprintf(table["draftReady"], event.Findings, ref)
			}
		} else {
			body = fmt.Sprintf(table["draftReady"], ref, event.Findings)
		}
		return "Margo", body, "draft:" + event.DraftID
	case EventDraftPosted:
		ref := prRef(event.Repo, event.Number)
		if event.Findings == 0 {
			body = fmt.Sprintf(table["draftPosted0"], ref)
		} else if language == "en" {
			if event.Findings == 1 {
				body = fmt.Sprintf(table["draftPosted1"], ref)
			} else {
				body = fmt.Sprintf(table["draftPosted"], event.Findings, ref)
			}
		} else {
			body = fmt.Sprintf(table["draftPosted"], ref, event.Findings)
		}
		return "Margo", body, "draft:" + event.DraftID
	case EventJobError:
		return "Margo", fmt.Sprintf(table["jobError"], prRef(event.Repo, event.Number), firstLine(event.Error)), fmt.Sprintf("job:%d", event.JobID)
	}
	return "Margo", "", ""
}
