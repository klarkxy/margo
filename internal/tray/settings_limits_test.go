package tray

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func chooseLimit(t *testing.T, v *ui.Tester, label, mode string) {
	t.Helper()
	v.Frame()
	if err := v.Click(label + ": " + mode); err != nil {
		t.Fatal(err)
	}
	v.Frame()
}

func hasLimitEditor(v *ui.Tester, label string) bool {
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField && a.Name == label {
			return true
		}
	}
	return false
}

func localizedCustomMode(v *ui.Tester, label string) string {
	for _, a := range v.AccessAll() {
		for _, table := range stringTable {
			mode := table["limitCustomValue"]
			if a.Name == label+": "+mode {
				return mode
			}
		}
	}
	return "Custom"
}

func editLimit(t *testing.T, v *ui.Tester, label, raw string) {
	t.Helper()
	v.Frame()
	if !hasLimitEditor(v, label) {
		chooseLimit(t, v, label, localizedCustomMode(v, label))
	}
	for _, a := range v.AccessAll() {
		if a.Role == ui.RoleTextField && a.Name == label {
			v.ClickAt(a.Bounds.X+a.Bounds.W/2, a.Bounds.Y+a.Bounds.H/2)
			v.Key(ui.Cmd, ui.KeyA)
			v.Key(0, ui.KeyBackspace)
			if raw != "" {
				v.Type(raw)
			}
			v.Key(0, ui.KeyEnter)
			v.Frame()
			return
		}
	}
	t.Fatalf("no editor for %q", label)
}

// Use the real file/revision boundary, with all non-config calls kept local.
type limitDiskClient struct{ *fakeClient }

func (c limitDiskClient) Config(context.Context) (api.ConfigSnapshot, error) {
	cfg, rev, err := store.LoadConfigRevision()
	return api.ConfigSnapshot{Config: cfg, Revision: rev}, err
}

func (c limitDiskClient) SaveConfig(ctx context.Context, cfg store.Config, rev string) (api.ConfigSnapshot, error) {
	if _, err := store.SaveConfigAtRevision(cfg, rev); err != nil {
		return api.ConfigSnapshot{}, err
	}
	return c.Config(ctx)
}

func TestEditableQuotaRoundTrip(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	cfg := store.DefaultConfig()
	cfg.Watch.Limits.PerHour, cfg.Watch.Limits.PerDay = 1000, 10000
	cfg.IdleTimeout, cfg.Watch.Interval = "90s", "1m30s"
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	start := func() (*Model, *ui.Tester) {
		f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}}
		f.status.Watch.Hour, f.status.Watch.HourLimit = 42, 1000
		m := NewModel(limitDiskClient{f})
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return m, ui.NewTester(m.View, 1164, 900)
	}
	m, v := start()
	baseline := m.cfgBase
	done := make(chan struct{}, 2)
	m.Redraw = func() { done <- struct{}{} }
	apply := func(hour int) {
		t.Helper()
		checkDraftFields(t, m, "watch.limits.per_hour")
		clickConfigApply(t, m, v)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("Apply did not finish: %v", m.configApplyError())
		}
		v.Frame()
		checkDraftFields(t, m)
		want := baseline
		want.Watch.Limits.PerHour = hour
		if !reflect.DeepEqual(m.cfgBase, want) {
			t.Fatalf("expected only the hourly limit to change: got %#v; want %#v", m.cfgBase, want)
		}
	}
	editLimit(t, v, m.Text("quotaHour"), "10")
	v.Frame()
	for _, label := range []string{fmt.Sprintf(m.Text("limitUsage"), 42, "1000"), fmt.Sprintf(m.Text("limitCandidate"), 10), m.Text("limitWait")} {
		if !v.HasText(label) {
			t.Fatalf("missing %q: %v", label, v.Texts())
		}
	}
	apply(10)
	editLimit(t, v, m.Text("quotaHour"), "1000")
	apply(1000)
	restarted, _ := start()
	if !reflect.DeepEqual(restarted.cfgBase, baseline) || restarted.cfgForm.LimitPerHour != "1000" || restarted.cfgForm.LimitPerDay != "10000" {
		t.Fatalf("configuration drift after restart: %#v", restarted.cfgBase)
	}
}

func TestEditableLimitErrorsBlockApply(t *testing.T) {
	for _, tc := range []struct {
		page              int
		key, label, value string
	}{
		{ConfigSubPolling, "concurrency", "cfgConcurrency", ""},
		{ConfigSubPolling, "concurrency", "cfgConcurrency", "4.5"},
		{ConfigSubPolling, "worker_concurrency", "cfgWorkerConcurrency", ""},
		{ConfigSubPolling, "worker_concurrency", "cfgWorkerConcurrency", "4.5"},
		{ConfigSubReview, "timeout", "cfgTimeout", "90days"},
		{ConfigSubReview, "idle_timeout", "qIdleTimeout", "-1s"},
		{ConfigSubPolling, "watch.interval", "qInterval", "0s"},
		{ConfigSubPolling, "watch.debounce", "qDebounce", "9999999999999999999999h"},
		{ConfigSubPolling, "watch.job_timeout", "qJobTimeout", "0"},
		{ConfigSubPolling, "watch.limits.per_hour", "quotaHour", "-1"},
		{ConfigSubPolling, "watch.limits.per_day", "quotaDay", "999999999999999999999999"},
		{ConfigSubUI, "logs.keep_days", "qKeepDays", "106752"},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			cfg := store.DefaultConfig()
			if tc.key == "worker_concurrency" && tc.value == "" {
				cfg.WorkerConcurrency = store.DefaultWorkerConcurrency
			}
			m, f := phaseBFixture(t, cfg)
			m.SetConfigSubPage(tc.page)
			m.advReviewOpen, m.advPollingOpen = true, true
			m.SetExpanded("diagnostics:settings", true)
			v := ui.NewTester(m.View, 1164, 1200)
			editLimit(t, v, m.Text(tc.label), tc.value)
			if m.configApplyError() != nil || !m.cfgDirty {
				t.Fatal("edit should be staged without a submit error")
			}
			clickConfigApply(t, m, v)
			v.Frame()
			if !m.hasConfigFieldError(tc.key) || !v.HasText(m.configApplyError().Error()) || f.saveCalls != 0 {
				t.Fatalf("error not shown on %s or saved invalid data: %v, %v", tc.key, m.configApplyError(), v.Texts())
			}
		})
	}
}

func TestLimitResetAndExplicitDefault(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Concurrency = 0
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPolling)
	v := ui.NewTester(m.View, 1164, 900)
	editLimit(t, v, m.Text("cfgConcurrency"), "4")
	checkDraftFields(t, m, "concurrency")
	editLimit(t, v, m.Text("cfgConcurrency"), "2")
	checkDraftFields(t, m, "concurrency")
	chooseLimit(t, v, m.Text("cfgConcurrency"), m.Text("limitFollowDefault"))
	v.Frame()
	checkDraftFields(t, m)
	if f.saveCalls != 0 || m.cfgForm.Concurrency != "" {
		t.Fatal("reset should restore inheritance without saving")
	}
	m.SetConfigSubPage(ConfigSubReview)
	editLimit(t, v, m.Text("cfgTimeout"), "90s")
	editLimit(t, v, m.Text("cfgTimeout"), "0")
	checkDraftFields(t, m, "timeout")
	m.SetConfigSubPage(ConfigSubPolling)
	chooseLimit(t, v, m.Text("qDebounce"), m.Text("limitImmediately"))
	editLimit(t, v, m.Text("quotaDay"), "0")
	checkDraftFields(t, m, "timeout", "watch.debounce")
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil || validateConfigDraft(next) != nil || next.Timeout != "0" || next.Watch.Debounce != "0s" || next.Watch.Limits.PerDay != 0 {
		t.Fatalf("legal zeros did not round-trip: %#v %v", next, err)
	}
}

func TestLimitKeyboardRestoreOriginal(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Concurrency = 4
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPolling)
	v := ui.NewTester(m.View, 480, 750)
	for range 60 {
		v.Key(0, ui.KeyTab)
		for _, a := range v.AccessAll() {
			if a.Role != ui.RoleTextField || !a.Focused || a.Name != m.Text("cfgConcurrency") {
				continue
			}
			v.Key(ui.Cmd, ui.KeyA)
			v.Type("1")
			v.Type("3")
			v.Frame()
			if m.cfgForm.Concurrency != "13" || !m.cfgDirty {
				t.Fatalf("typing lost focus: %q", m.cfgForm.Concurrency)
			}
			v.Key(ui.Cmd, ui.KeyA)
			v.Type("4")
			v.Key(0, ui.KeyTab)
			v.Frame()
			checkDraftFields(t, m)
			if f.saveCalls != 0 {
				t.Fatal("Tab saved the draft")
			}
			return
		}
	}
	t.Fatal("Tab never reached the concurrency editor")
}

func TestTimeoutDefaultRestoresInheritanceAfterEmptyInput(t *testing.T) {
	m, client := phaseBFixture(t, store.DefaultConfig())
	m.SetConfigSubPage(ConfigSubReview)
	v := ui.NewTester(m.View, 1164, 900)
	editLimit(t, v, m.Text("cfgTimeout"), "10m")
	v.Frame()
	checkDraftFields(t, m, "timeout")
	editLimit(t, v, m.Text("cfgTimeout"), "")
	if !m.cfgForm.emptyLimits["timeout"] {
		t.Fatal("clearing text was treated as reset")
	}
	chooseLimit(t, v, m.Text("cfgTimeout"), m.Text("limitFollowDefault"))
	v.Frame()
	checkDraftFields(t, m)
	if m.cfgForm.Timeout != "" || client.saveCalls != 0 {
		t.Fatalf("preset undo pinned a literal or saved: %q calls=%d", m.cfgForm.Timeout, client.saveCalls)
	}
}

func TestLimitUndoKeepsLegacyRoleGate(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Authors = []string{" owner "}
	m, f := phaseBFixture(t, cfg)
	m.SetConfigSubPage(ConfigSubPolling)
	v := ui.NewTester(m.View, 1164, 900)
	editLimit(t, v, m.Text("cfgConcurrency"), "")
	if !m.cfgDirty || !m.cfgForm.emptyLimits["concurrency"] {
		t.Fatal("cleared input not staged")
	}
	editLimit(t, v, m.Text("cfgConcurrency"), "2")
	if m.cfgDirty || f.saveCalls != 0 {
		t.Fatal("restoring original input should be clean without writing")
	}
	if _, err := m.cfgForm.toConfig(m.cfgBase); err == nil {
		t.Fatal("undo bypassed the legacy role repair gate")
	}
}

func TestGlobalDailyTokenBudgetRoundTripAndValidation(t *testing.T) {
	if got := formatEditableTokenBudget(0); got != "" {
		t.Fatalf("formatEditableTokenBudget(0) = %q, want empty", got)
	}
	if got := formatEditableTokenBudget(500_000); got != "500K" {
		t.Fatalf("formatEditableTokenBudget(500000) = %q, want 500K", got)
	}
	if got := formatEditableTokenBudget(2_000_000); got != "2M" {
		t.Fatalf("formatEditableTokenBudget(2000000) = %q, want 2M", got)
	}
	if got := formatEditableTokenBudget(1_234_567); got != "1234567" {
		t.Fatalf("formatEditableTokenBudget(1234567) = %q, want exact 1234567", got)
	}

	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	cfg := store.DefaultConfig()
	cfg.Watch.Limits.TokensPerDay = 5_000_000
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	start := func() (*Model, *ui.Tester) {
		f := &fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion}}
		f.status.Watch.DayTokens = 2_500_000
		f.status.Watch.DayTokenLimit = 5_000_000
		m := NewModel(limitDiskClient{f})
		m.SetWindowVisible(true)
		m.SetActivePage(PageConfig)
		m.SetConfigSubPage(ConfigSubPolling)
		if _, err := m.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		return m, ui.NewTester(m.View, 1164, 1200)
	}

	m, v := start()
	done := make(chan struct{}, 2)
	m.Redraw = func() { done <- struct{}{} }
	apply := func(wantTokens int64) {
		t.Helper()
		checkDraftFields(t, m, "watch.limits.tokens_per_day")
		clickConfigApply(t, m, v)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("Apply did not finish: %v", m.configApplyError())
		}
		v.Frame()
		checkDraftFields(t, m)
		if m.cfgBase.Watch.Limits.TokensPerDay != wantTokens {
			t.Fatalf("TokensPerDay = %d, want %d", m.cfgBase.Watch.Limits.TokensPerDay, wantTokens)
		}
	}

	editLimit(t, v, m.Text("quotaTokensDay"), "2M")
	v.Frame()
	for _, want := range []string{
		fmt.Sprintf(m.Text("tokenUsage"), "2.5M", "5M"),
		fmt.Sprintf(m.Text("tokenCandidate"), "2M"),
		m.Text("tokenWait"),
	} {
		if !v.HasText(want) {
			t.Fatalf("missing %q in %v", want, v.Texts())
		}
	}
	// Undo via configChange restores baseline 5M.
	base := newConfigForm(m.cfgBase)
	change := m.configChange("watch.limits.tokens_per_day", &base)
	if change.from != "5M" || change.to != "2M" || change.undo == nil {
		t.Fatalf("unexpected change = %+v", change)
	}
	change.undo()
	m.stageConfigEdit()
	checkDraftFields(t, m)

	// Edit shorthand "500k", apply, then exact "1234567", apply and verify lossless reload.
	editLimit(t, v, m.Text("quotaTokensDay"), "500k")
	apply(500_000)
	editLimit(t, v, m.Text("quotaTokensDay"), "1234567")
	apply(1_234_567)

	restarted, _ := start()
	if restarted.cfgBase.Watch.Limits.TokensPerDay != 1_234_567 || restarted.cfgForm.LimitTokensPerDay != "1234567" {
		t.Fatalf("lossless round-trip failed: base=%d form=%q", restarted.cfgBase.Watch.Limits.TokensPerDay, restarted.cfgForm.LimitTokensPerDay)
	}

	// Invalid values block Apply cleanly.
	for _, bad := range []string{"", "-5", "abc", "1.5"} {
		t.Run("invalid/"+bad, func(t *testing.T) {
			cfg2 := store.DefaultConfig()
			cfg2.Watch.Limits.TokensPerDay = 500_000
			m2, f2 := phaseBFixture(t, cfg2)
			m2.SetConfigSubPage(ConfigSubPolling)
			v2 := ui.NewTester(m2.View, 1164, 1200)
			editLimit(t, v2, m2.Text("quotaTokensDay"), bad)
			if !m2.cfgDirty {
				t.Fatalf("invalid input %q not staged", bad)
			}
			clickConfigApply(t, m2, v2)
			v2.Frame()
			if !m2.hasConfigFieldError("watch.limits.tokens_per_day") || f2.saveCalls != 0 {
				t.Fatalf("invalid token budget %q was not blocked: err=%v saves=%d", bad, m2.configApplyError(), f2.saveCalls)
			}
		})
	}
}
