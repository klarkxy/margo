package tray

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestCaseOnlyProviderChangeAlwaysNeedsManualCheck(t *testing.T) {
	prior := store.Config{Providers: []store.ProviderConfig{{Name: "Gateway"}}}
	for _, result := range []*api.KeyCleanupResult{nil, {Failed: []string{}}, {Failed: []string{}, Check: []string{"Gateway"}}} {
		var notice keyCleanupNotice
		saved := api.ConfigSnapshot{Config: store.Config{Providers: []store.ProviderConfig{{Name: "gateway"}}}, KeyCleanup: result}
		notice.record(prior, saved)
		if !slices.Equal(notice.check, []string{"Gateway"}) || len(notice.failed) != 0 || notice.id != "" {
			t.Fatalf("unsafe notice: %+v", notice)
		}
	}
}

type cleanupFake struct {
	*fakeClient
	saveResult  *api.KeyCleanupResult
	retryResult api.KeyCleanupResult
	retryErr    error
}

func (f *cleanupFake) SaveConfig(ctx context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	saved, err := f.fakeClient.SaveConfig(ctx, cfg, revision)
	saved.KeyCleanup = f.saveResult
	return saved, err
}

func (f *cleanupFake) RetryProviderKeyCleanup(_ context.Context, id string) (api.KeyCleanupResult, error) {
	f.record("cleanup " + id)
	return f.retryResult, f.retryErr
}

func cleanupApp(t *testing.T) (*App, *cleanupFake) {
	t.Helper()
	f := &cleanupFake{fakeClient: sampleClient(), saveResult: &api.KeyCleanupResult{Failed: []string{"staging"}, RetryID: "failed-save"}, retryResult: api.KeyCleanupResult{Failed: []string{}}}
	f.config.Config.Providers = append(f.config.Config.Providers, store.ProviderConfig{Name: "staging", BaseURL: "https://test.invalid/v1"})
	a := newTestApp(f.fakeClient)
	a.client = f
	a.drain()
	a.cfg.work.Providers = slices.Delete(a.cfg.work.Providers, 1, 2)
	return a, f
}

func finishCleanupSave(t *testing.T, a *App) {
	t.Helper()
	a.saveConfig()
	settle(t, a, func() bool { return !a.isBusy("config.save") && !a.isBusy("config.preview") })
	if a.cfg.dirty() || a.cfg.saveErr != "" || a.cfg.revision != "rev-1+1" || len(a.cfg.base.Providers) != 1 {
		t.Fatalf("did not accept committed configuration: rev=%q dirty=%t error=%q", a.cfg.revision, a.cfg.dirty(), a.cfg.saveErr)
	}
}

func TestProviderCleanupWarningRetryKeepsUnrelatedEdits(t *testing.T) {
	a, f := cleanupApp(t)
	finishCleanupSave(t, a)
	if !slices.Contains(a.toasts, a.T("cleanup.savedWarning")) || slices.Contains(a.toasts, a.T("common.saved")) {
		t.Fatal(a.toasts)
	}
	if _, err := a.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	a.drain()
	a.cfg.work.Effort = "high"
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	settleFrames(tt)
	if !tt.HasText(a.Tf("cleanup.failed", "staging")) || slices.Contains(tt.Texts(), a.T("common.save")) {
		t.Fatal(tt.Texts())
	}
	f.retryErr = errors.New("private credential backend diagnostics")
	click(t, tt, a.T("cleanup.retry"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.cleanup") })
	settleFrames(tt)
	if !tt.HasText(a.Tf("cleanup.failed", "staging")) || strings.Contains(strings.Join(tt.Texts(), " "), "private credential") {
		t.Fatal("incorrect failure feedback")
	}
	f.retryErr = nil
	click(t, tt, a.T("cleanup.retry"))
	framesUntil(t, tt, func() bool { return !a.isBusy("provider.cleanup") })
	settleFrames(tt)
	if tt.HasText(a.T("cleanup.retry")) || len(a.cfg.keyCleanup.failed) != 0 || !a.cfg.dirty() || a.cfg.work.Effort != "high" || a.cfg.base.Effort == "high" || a.cfg.revision != "rev-1+1" {
		t.Fatal("cleanup lost edits or rewrote config")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.calls, []string{"save config", "cleanup failed-save", "cleanup failed-save"}) {
		t.Fatalf("unexpected calls: %v", f.calls)
	}
}

func TestProviderCleanupFallbackAndStaleReceipt(t *testing.T) {
	for _, mode := range []string{"legacy", "readded", "edited elsewhere", "expired", "confirmed"} {
		t.Run(mode, func(t *testing.T) {
			a, f := cleanupApp(t)
			if mode == "legacy" {
				f.saveResult = nil
			}
			if mode == "confirmed" {
				f.saveResult = &api.KeyCleanupResult{Failed: []string{}}
			}
			finishCleanupSave(t, a)
			switch mode {
			case "legacy":
				if !slices.Contains(a.toasts, a.T("cleanup.savedUnknown")) {
					t.Fatal("unreported cleanup implied success")
				}
			case "readded":
				a.cfg.work.Providers = append(a.cfg.work.Providers, store.ProviderConfig{Name: "STAGING", BaseURL: "https://new.invalid/v1"})
			case "edited elsewhere":
				f.config.Revision = "newer"
				if _, err := a.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				a.drain()
			case "expired":
				f.retryErr = &api.Error{Status: http.StatusConflict}
				a.retryKeyCleanup()
				settle(t, a, func() bool { return !a.isBusy("provider.cleanup") })
			case "confirmed":
				if !slices.Contains(a.toasts, a.T("common.saved")) {
					t.Fatal("successful save lost its normal feedback")
				}
			}
			tt := openTester(t, a.View, 800, 560, ui.TesterOptions{})
			settleFrames(tt)
			a.retryKeyCleanup()
			syncFrame(a, tt)
			if tt.HasText(a.T("cleanup.retry")) || a.isBusy("provider.cleanup") {
				t.Fatal("exposed invalid retry", tt.Texts())
			}
			if mode == "legacy" && !tt.HasText(a.Tf("cleanup.unknown", "staging")) {
				t.Fatal(tt.Texts())
			}
			if mode == "readded" || mode == "edited elsewhere" || mode == "expired" {
				if !tt.HasText(a.T("cleanup.check")) {
					t.Fatalf("missing manual check guidance: %q", tt.Texts())
				}
			}
			if mode == "confirmed" {
				return
			}
			click(t, tt, a.T("common.close"))
			settleFrames(tt)
			if tt.HasText(a.Tf("cleanup.failed", "staging")) || tt.HasText(a.Tf("cleanup.unknown", "staging")) || a.cfg.dirty() != (mode == "readded") {
				t.Fatal("dismissing warning changed draft")
			}
		})
	}
}

func TestProviderCleanupFailedSaveCanStillRetryNormally(t *testing.T) {
	a, f := cleanupApp(t)
	f.saveErr = errors.New("disk full")
	a.saveConfig()
	settle(t, a, func() bool { return !a.isBusy("config.save") })
	if !a.cfg.dirty() || a.cfg.revision != "rev-1" || !strings.Contains(a.cfg.saveErr, "disk full") || len(a.cfg.keyCleanup.failed) > 0 {
		t.Fatal("treated an unsuccessful save as an incomplete cleanup")
	}
	f.saveErr = nil
	finishCleanupSave(t, a)
	if !a.cfg.keyCleanup.retryable(&a.cfg) {
		t.Fatal("retry did not report cleanup result")
	}
}

func TestWorkbenchShotsKeyCleanup(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ mode, lang string }{{"warning", "zh"}, {"legacy", "en"}, {"readded", "ja"}, {"remove", "zh"}} {
		t.Run(tc.mode, func(t *testing.T) {
			for _, dark := range []bool{false, true} {
				a, f := cleanupApp(t)
				a.mu.Lock()
				a.lang = tc.lang
				a.mu.Unlock()
				if tc.mode == "legacy" {
					f.saveResult = nil
				}
				if tc.mode == "remove" {
					a.cfg.discard()
				} else {
					finishCleanupSave(t, a)
					a.toasts = nil
					if tc.mode == "readded" {
						a.cfg.work.Providers = append(a.cfg.work.Providers, store.ProviderConfig{Name: "staging", BaseURL: "https://new.invalid/v1"})
					}
				}
				a.jumpSettings("models")
				if tc.mode == "remove" {
					a.models.provider = providerForm{remove: true, name: "staging", index: 1, rev: a.cfg.revision}
				}
				tt, done := newScopedTester(t, a.View, 800, 560, ui.TesterOptions{Dark: dark})
				settleFrames(tt)
				a.stopAssistantStream()
				if dir != "" {
					name := "key-cleanup-" + tc.mode
					if dark {
						name += "-dark"
					}
					writePNG(t, filepath.Join(dir, name+".png"), tt)
				}
				done()
			}
		})
	}
}
