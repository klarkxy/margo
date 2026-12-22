package tray

import (
	"strings"

	"github.com/klarkxy/margo/internal/engine"
)

const (
	queueFilterAll = iota
	queueFilterActive
	queueFilterFailed
	queueFilterDone
	queueFilterHistory
)

func queueState(pr engine.PRView) string {
	if pr.Current == nil || pr.Current.State == "" {
		return "unknown"
	}
	return pr.Current.State
}

func queueLatest(pr engine.PRView) *engine.AttemptView {
	if pr.Current == nil {
		return nil
	}
	a := pr.Current.Latest
	if a == nil || a.ID == "" || !strings.EqualFold(a.PR, pr.Key.String()) || pr.Head != "" && !strings.EqualFold(a.Head, pr.Head) {
		return nil
	}
	return a
}

func matchesQueueFilter(pr engine.PRView, filter int) bool {
	if prIsClosed(pr) {
		return false
	}
	state := queueState(pr)
	switch filter {
	case queueFilterActive:
		switch state {
		case "candidate", "ci", "verify", "github", "retry", "running":
			return true
		}
	case queueFilterFailed:
		return state == "failed"
	case queueFilterDone:
		return state == "done"
	case queueFilterAll:
		return true
	}
	return false
}

func queueTone(state string) tone {
	switch state {
	case "running":
		return toneInfo
	case "failed", "publish":
		return toneDanger
	case "done":
		return toneSuccess
	case "retry", "github":
		return toneWarning
	default:
		return toneNeutral
	}
}
