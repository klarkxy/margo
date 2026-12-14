package tray

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscoveryManualDraftAcrossRefresh(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/config"}}
	f := &fakeClient{hasCfg: true, cfg: cfg, status: api.Status{InventoryVersion: "v1", WatchedRepos: []string{"o/watch"}},
		inventory: &api.WatchInventory{InventoryVersion: "v1", Login: "one", State: "complete", Repos: []api.WatchRepo{{Name: "o/watch", InScope: true}, {Name: "o/manual"}, {Name: "o/private"}}}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.enqueueAdvOpen, m.selectedEnqRepo, m.enqueuePR = true, "o/manual", "#42"
	refresh := func() {
		t.Helper()
		if _, err := m.Refresh(t.Context()); err != nil && f.statusErr == nil {
			t.Fatal(err)
		}
	}
	refresh()
	v := ui.NewTester(m.manualReview, 880, 700)
	check := func(label string) {
		t.Helper()
		v.Frame()
		if m.selectedEnqRepo != "o/manual" || !v.HasText("o/manual#42") {
			t.Fatalf("%s: dropped draft: %q", label, v.Texts())
		}
	}
	check("initial")
	m.SetWindowVisible(false)
	f.status.InventoryVersion = "v2"
	f.inventory.InventoryVersion = "v2"
	refresh()
	m.SetWindowVisible(true)
	check("first frame after hiding")
	if m.discoverySnapshot().inventory.InventoryVersion != "v2" {
		t.Fatal("missing new generation")
	}
	for _, err := range []error{context.DeadlineExceeded, &api.Error{Status: 503, Message: "inventory unavailable"}} {
		f.watchErr = err
		refresh()
		check("read failure")
		if !v.HasText("o/config") || !v.HasText("o/watch") || !v.HasText(err.Error()) || v.HasText(m.Text("discoveryLegacy")) || strings.Contains(fmt.Sprint(v.Texts()), "o/private") {
			t.Fatal(v.Texts())
		}
	}
	f.statusErr = api.ErrNotRunning
	refresh()
	check("offline")
	if !v.HasText("o/config") || v.HasText("o/watch") {
		t.Fatal(v.Texts())
	}
	f.statusErr, f.watchErr = nil, nil
	f.inventory = &api.WatchInventory{State: "loading"}
	refresh()
	check("loading")
	if !v.HasText("o/config") || !v.HasText("o/watch") {
		t.Fatal(v.Texts())
	}
	f.inventory = &api.WatchInventory{Login: "two", State: "complete", Repos: []api.WatchRepo{{Name: "other/app", InScope: true}}}
	refresh()
	v.Frame()
	if m.selectedEnqRepo != "" || !v.HasText(m.Text("refInvalid")) || strings.Contains(fmt.Sprint(v.Texts()), "o/manual") {
		t.Fatal("retargeted across account change", v.Texts())
	}
	f.inventory.Repos = nil
	refresh()
	v.Frame()
	if v.HasText("o/config") || v.HasText("o/watch") {
		t.Fatal("fallback overrode authoritative empty inventory")
	}
	for _, code := range []int{401, 403} {
		m.selectedEnqRepo = "o/private"
		f.watchErr = &api.Error{Status: code, Message: "denied"}
		refresh()
		v.Frame()
		if !v.HasText("denied") || v.HasText("o/watch") || m.selectedEnqRepo != "" {
			t.Fatal(v.Texts())
		}
	}
	if f.saveCalls != 0 || f.postCalls != 0 || len(f.reviewRequests) > 0 {
		t.Fatal("rendering changed configuration or submitted work")
	}
}

func TestDiscoveryManualRowCannotRetargetSuspendedDraft(t *testing.T) {
	m, f := manualTestModel(t)
	inv := &api.WatchInventory{Login: "first", State: "complete", Repos: []api.WatchRepo{{Name: "old/private", InScope: true}}}
	f.inventory = inv
	m.setManualReviewOpen(true)
	m.enqueuePR, m.enqueueFull = "#17", true
	refresh := func() {
		t.Helper()
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	page := ui.NewTester(m.manualReview, 880, 700)
	if !page.HasText("old/private#17") {
		t.Fatal(page.Texts())
	}
	m.manualRepoQuery = "old/private"
	m.setManualReviewOpen(false)
	m.openManualOverrides(PRItem{Repo: "other/row", Number: 7})
	inv.Login, inv.Repos = "second", []api.WatchRepo{{Name: "new/only", InScope: true}}
	refresh()
	page.Frame()
	m.setManualReviewOpen(true)
	page.Frame()
	page.Frame()
	if m.enqueuePR != "#17" || !m.enqueueFull || m.manualRepoQuery != "" || m.selectedEnqRepo != "" || strings.Contains(fmt.Sprint(page.Texts()), "old/private") || m.prepareManualEnqueue() != nil {
		t.Fatal("retargeted suspended draft", page.Texts())
	}
	if err := page.Click("new/only"); err != nil {
		t.Fatal(err)
	}
	page.Frame()
	if !page.HasText("new/only#17") || f.postCalls != 0 || len(f.reviewRequests) != 0 || f.saveCalls != 0 {
		t.Fatal("manual selection must not submit or publish", page.Texts())
	}
}

func TestDiscoveryVerificationDoesNotOfferRetry(t *testing.T) {
	v := errorPRView("o/r", 7, "failed")
	v.Last.ErrorClass = policy.ErrClassUnverified
	v.VerificationPending = true
	v.Eligible = false
	f := &fakeClient{prs: []engine.PRView{v}, attempts: []engine.AttemptView{*v.Last}}
	m := NewModel(f)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.SetWBMode(wbModePRs)
	page := ui.NewTester(m.View, 1180, 760)
	if m.Groups()[0].Items[0].Badge == BadgeManual || !page.HasText(m.Text("reason_verification_pending")) || !page.HasText(m.Text("errClass_pr_unverified")) || page.HasText(m.Text("errClass_internal")) || len(attentionItems(m.Groups(), nil)) > 0 {
		t.Fatal(page.Texts())
	}
	for _, key := range []string{"retry", "retryAll", "manualTrigger", "rerun"} {
		if _, ok := page.AccessByRole(ui.RoleButton, m.Text(key)); ok {
			t.Fatal("unsafe action", key)
		}
	}
	if m.Retry(t.Context(), "o/r", 7, "failed") == nil || m.RetryAll(t.Context()) != nil || len(f.reviewRequests) != 0 {
		t.Fatal("retry bypassed verification")
	}
	v.VerificationPending = false
	if canRetryPR(v) {
		t.Fatal("unverified result offered retry")
	}
	v.Last.ErrorClass = policy.ErrClassTimeout
	v.Reason = policy.ReasonVerificationPending
	if canRetryPR(v) || m.validSuggestion(suggestRetry, v) != suggestNone {
		t.Fatal("old failure overrode verification hold")
	}
}

func TestDiscoveryStagedFilterAndKnownTotal(t *testing.T) {
	m := NewModel(&fakeClient{})
	inv := api.WatchInventory{State: "complete", Summary: api.WatchSummary{InScope: 1, Success: 1}, Repos: []api.WatchRepo{{Name: "o/live", InScope: true, ScopeReason: "explicit_include", WatchMode: "include", Scan: "success"}}}
	m.cfgForm.Repos = []store.RepoConfig{{Name: "o/new", WatchMode: "include"}, {Name: "o/excluded", WatchMode: "exclude"}, {Name: "o/inherit"}}
	m.repoQuery = "new"
	for _, tc := range []struct{ filter, n, total int }{{inventoryWatched, 1, 2}, {inventoryAll, 1, 4}, {inventoryExcluded, 0, 1}, {inventoryIssues, 0, 0}} {
		m.inventoryFilter = tc.filter
		v := ui.NewTester(func(c *ui.Context) { m.inventoryList(c, pal(c), discoveryRead{inventory: inv}, nil) }, 920, 740)
		if !v.HasText(fmt.Sprintf(m.Text("discoverySummary"), 1, 1, 1, 0)) || !v.HasText(fmt.Sprintf(m.Text("discoveryMatches"), tc.n, tc.total)) || v.HasText(m.Text("noMatches")) != (tc.n == 0) || v.HasText("o/new") != (tc.n == 1) {
			t.Fatalf("filter %d: %q", tc.filter, v.Texts())
		}
	}
}

func TestDiscoveryRemoveFocusedRule(t *testing.T) {
	for _, undo := range []bool{false, true} {
		m := NewModel(&fakeClient{})
		m.cfgForm.Repos = []store.RepoConfig{{Name: "o/first", WatchMode: "include"}, {Name: "o/second", Path: "next"}}
		for i, r := range m.cfgForm.Repos {
			m.cfgActiveFields["repo.path."+r.Name] = &cfgFieldEdit{value: &m.cfgForm.Repos[i].Path, start: r.Path, commit: func() { t.Error("shifted path committed") }}
		}
		if undo {
			m.undoMode(repoRows(m.cfgForm, nil)[0], store.RepoWatchInherit)
		} else {
			r := m.cfgForm.Repos[0]
			m.removeRepo = &r
			v := ui.NewTester(m.configConfirmDialog, 780, 640)
			if err := v.Click(m.Text("cfgDelete")); err != nil {
				t.Fatal(err)
			}
			v.Frame()
		}
		if len(m.cfgForm.Repos) != 1 || m.cfgActiveFields["repo.path.o/first"] != nil || m.cfgActiveFields["repo.path.o/second"].value != &m.cfgForm.Repos[0].Path {
			t.Fatalf("stale focused field, undo %t", undo)
		}
		m.flushUnmountedCfgFields()
	}
}

func TestDiscoveryErrorsAndRefreshLifecycle(t *testing.T) {
	for _, lang := range []string{"zh", "ja", "en"} {
		m := NewModel(&fakeClient{})
		m.status.Language = lang
		if m.modeLabel("") != m.Text("discovery_config_conflict") {
			t.Fatal("empty rule incorrectly inherited")
		}
		for _, code := range []string{"primary:timeout", "affiliated:http_403", "primary:rate_limited", "cancelled", "read_failed", "metadata_conflict", "open_pulls", "future_code"} {
			label := m.discoveryReadError(code)
			if label == "" || strings.Contains(label, code) || strings.Contains(code, "403") && !strings.Contains(label, "403") {
				t.Errorf("%s %q: %q", lang, code, label)
			}
		}
		m.confirmAutoPost = &autoPostConfirmation{done: true, previewErr: &api.Error{Status: 409}}
		v := ui.NewTester(m.configConfirmDialog, 810, 720)
		if !v.HasText(m.Text("discoveryConflict")) || v.HasText(m.Text("discoveryPreviewError")) || !watchConflict(store.ErrConfigConflict) {
			t.Fatal(v.Texts())
		}
		m.rediscovery = api.WatchRefresh{RefreshID: "manual", State: "running"}
		inv := api.WatchInventory{Paused: true, Refresh: &api.WatchRefresh{RefreshID: "manual", State: "complete", Mode: "discovery_only"}}
		m.updateRefreshProgress(inv)
		if m.refreshProgress().State != "complete" {
			t.Fatal("lost completion")
		}
		inv.Paused = false
		m.updateRefreshProgress(inv)
		if m.refreshProgress().RefreshID != "" {
			t.Fatal("retained terminal progress after resume")
		}
	}
}
