package tray

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestRunHealthSeparation(t *testing.T) {
	m := NewModel(&fakeClient{})
	at := time.Date(2030, 1, 1, 9, 45, 0, 0, time.Local)
	inv := api.WatchInventory{State: "complete", Summary: api.WatchSummary{InScope: 20, Success: 20}, NextPollAt: &at}
	d := discoveryRead{inventory: inv}
	var prs []engine.PRView
	for i, reason := range []string{"server", "timeout", "permission", "rate_limit", "permit", "server"} {
		pr := testPRView("o/r", i+1)
		pr.Current = &engine.RunStatus{State: "github", Reason: "github_read_" + reason, NextAt: at.Add(-time.Duration(i) * time.Minute)}
		prs = append(prs, pr)
	}
	failed := errorPRView("o/r", 8, "terminal")
	failed.Current = &engine.RunStatus{State: "failed", Latest: failed.Last}
	prs = append(prs, failed)
	text := strings.Join(m.runHealthLabels(prs, d, api.Status{}, true), " ")
	for _, want := range []string{"20/20", m.runText("github", 2), "09:40", m.runText("counts", 0, 6)} {
		if !strings.Contains(text, want) {
			t.Fatalf("%q missing %q", text, want)
		}
	}
	if !matchesQueueFilter(failed, queueFilterFailed) {
		t.Fatal("scan recovery cleared a failed PR")
	}
	r := api.WatchRepo{InScope: true, ReadPulls: "no_access", LastSuccessAt: &at}
	if got := m.scanProgress(r, d); !strings.Contains(got, m.runText("access")) || strings.Contains(got, m.runText("poll", watchTime(&at))) {
		t.Fatal(got)
	}
	d.updating = true
	if got := m.runHealthLabels(prs, d, api.Status{}, false); len(got) != 2 || got[0] != m.runText("stale") || got[1] != m.runText("unknown") {
		t.Fatal(got)
	}
}

func TestRunPartialRefresh(t *testing.T) {
	pr := errorPRView("o/r", 1, "one")
	pr.Current = &engine.RunStatus{State: "failed", Latest: pr.Last}
	f := &fakeClient{prs: []engine.PRView{pr}, attempts: []engine.AttemptView{*pr.Last}}
	m := NewModel(f)
	m.Refresh(t.Context())
	f.prsErr = errors.New("partial")
	m.Refresh(t.Context())
	_, history, prs, _, _, _ := m.Snapshot()
	if len(prs) != 1 || len(history) != 1 || queueState(prs[0]) != "unknown" || canRetryPR(prs[0]) || pr.Current.State != "failed" {
		t.Fatalf("partial refresh: %+v", prs)
	}
}

func TestRunHistoryCursor(t *testing.T) {
	f := &fakeClient{attempts: make([]engine.AttemptView, 127)}
	m := NewModel(f)
	m.selectedAttempt.ID = "selected"
	if err := m.olderRuns(context.Background(), "200"); err != nil {
		t.Fatal(err)
	}
	p := m.historySnapshot()
	if len(p.rows) != 127 || !p.end || f.lastAttemptBefore != "200" || m.selectedAttempt.ID != "selected" || len(m.attempts) != 0 {
		t.Fatalf("cursor=%s count=%d", p.cursor, len(p.rows))
	}
}

func TestWorkbenchShotsRunDecision(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		now := time.Date(2026, 12, 21, 14, 10, 0, 0, time.Local)
		pr := errorPRView("team/gateway", 284, "check-284")
		pr.Title = "Refresh repository permissions"
		a := pr.Last
		a.ErrorClass = policy.ErrClassGitHubTransient
		a.Error = "HTTP 503 Service Unavailable"
		a.StartedAt = now
		a.FinishedAt = now
		pr.Current = &engine.RunStatus{State: "github", Reason: "github_read_server", Latest: a, LastFailure: a, Attempts: 1, NextAt: now.Add(time.Minute)}
		f := &fakeClient{hasCfg: true, cfg: store.DefaultConfig(), status: api.Status{Language: lang, APIVersion: api.APIVersion, Version: "dev", Health: &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &now}}, prs: []engine.PRView{pr}, attempts: []engine.AttemptView{*a}, inventory: &api.WatchInventory{State: "partial", Summary: api.WatchSummary{InScope: 20, Success: 19, Failed: 1}}}
		for i, s := range []string{"ci", "verify", "retry", "candidate", "done"} {
			v := testPRView("team/gateway", 285+i)
			v.Title = []string{"Update build checks", "Sync review metadata", "Handle empty responses", "Check new pull requests", "Update documentation"}[i]
			v.Current = &engine.RunStatus{State: s}
			f.prs = append(f.prs, v)
		}
		m := NewModel(f)
		m.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		m.navigate(navRuns)
		m.selectedAttempt = *a
		for _, size := range []struct {
			w, h   int
			detail bool
		}{{1164, 751, false}, {480, 750, false}, {480, 750, true}} {
			m.compactDetail = size.detail
			ui.Render(m.View, size.w, size.h, 1)
			time.Sleep(90 * time.Millisecond)
			img := ui.Render(m.View, size.w, size.h, 1)
			name := fmt.Sprintf("runs-%s-%dx%d", lang, size.w, size.h)
			if size.detail {
				name += "-detail"
			}
			file, err := os.Create(filepath.Join(dir, name+".png"))
			if err != nil {
				t.Fatal(err)
			}
			err = png.Encode(file, img)
			file.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
}
