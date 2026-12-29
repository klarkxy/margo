package tray

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	"github.com/ELY-Open-Source/CrychicUI/kit"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

type keyCleanupClient interface {
	RetryProviderKeyCleanup(context.Context, string) (api.KeyCleanupResult, error)
}

// Cleanup is separate from save errors. A poll, a discarded draft, or a
// second save must not erase a failure, or make a committed edit dirty.
type keyCleanupNotice struct {
	failed, check []string
	id, revision  string
}

func (n *keyCleanupNotice) record(previous store.Config, saved api.ConfigSnapshot) {
	removed := store.RemovedProviderNames(previous, saved.Config)
	// Any intervening save expires the prior receipt. Keep the unresolved
	// names visible, but never transfer their authority to a new receipt.
	check := append(slices.Clone(n.check), n.failed...)
	// Older services may suppress case-only removals without a warning.
	ambiguous := store.ProviderNamesToCheck(previous, saved.Config)
	if saved.KeyCleanup != nil {
		ambiguous = append(ambiguous, saved.KeyCleanup.Check...)
	}
	for _, name := range ambiguous {
		if !slices.Contains(check, name) {
			check = append(check, name)
		}
	}
	*n = keyCleanupNotice{check: slices.DeleteFunc(check, func(name string) bool { return slices.Contains(removed, name) })}
	if r := saved.KeyCleanup; r != nil && r.Failed != nil {
		n.failed = slices.Clone(r.Failed)
		n.id, n.revision = r.RetryID, saved.Revision
	} else {
		// A legacy daemon's HTTP 200 acknowledges the configuration only.
		n.check = append(n.check, removed...)
	}
}

func (n keyCleanupNotice) retryable(d *configDraft) bool {
	if n.id == "" || n.revision != d.revision || d.remoteRev != "" || len(n.failed) == 0 {
		return false
	}
	for _, p := range d.work.Providers {
		for _, name := range n.failed {
			if strings.EqualFold(p.Name, name) {
				return false
			}
		}
	}
	return true
}

func (a *App) retryKeyCleanup() {
	n := &a.cfg.keyCleanup
	client, ok := a.client.(keyCleanupClient)
	if !ok || !a.configReady() || !n.retryable(&a.cfg) || a.isBusy("provider.key") {
		return
	}
	id := n.id
	var result api.KeyCleanupResult
	a.do("provider.cleanup", func(ctx context.Context) error {
		var err error
		result, err = client.RetryProviderKeyCleanup(ctx, id)
		return err
	}, func(err error) {
		if n.id != id {
			return
		}
		if err != nil || result.Failed == nil {
			var e *api.Error
			if errors.Is(err, store.ErrConfigConflict) || errors.As(err, &e) && (e.Status == http.StatusConflict || e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed) {
				n.id = ""
			}
			a.toast(a.T("cleanup.retryFailed"))
			return
		}
		n.failed, n.id = slices.Clone(result.Failed), result.RetryID
		if len(n.failed) > 0 {
			a.toast(a.T("cleanup.retryFailed"))
		} else {
			a.toast(a.T("cleanup.done"))
		}
		a.requestReload(func(r *reloadFlags) { r.providers = true })
	})
}

func (a *App) keyCleanupBar() {
	n := &a.cfg.keyCleanup
	canRetry := func() bool {
		_, supported := a.client.(keyCleanupClient)
		return supported && n.retryable(&a.cfg)
	}
	names := func(keys []string) string {
		out := make([]string, len(keys))
		for i, k := range keys {
			out[i] = fallback(k, a.T("common.default"))
		}
		return strings.Join(out, ", ")
	}
	fg, bg := toneColors(toneWarning)

	ui.Show(func() bool {
		a.watch()
		return len(n.failed)+len(n.check) > 0
	}, func() {
		bar := ui.Row().Key("key-cleanup").Style(
			fillW, s.Gap(sp3), s.Padding(sp3, sp5), s.Align(s.Center),
			s.Background(bg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(fg.Alpha(0.25)),
		).Role(ui.RoleStatus)
		kit.Arrive(bar, kit.From{Y: 12, Fade: 1}, 0).Children(func() {
			ui.Icon(icon.Must(toneIconName(toneWarning))).
				Style(s.Width(16), s.Height(16), s.NoShrink(true), s.TextColor(fg))
			ui.Column().Style(grow1, s.Gap(sp1)).Children(func() {
				line := func(get func() string) {
					ui.Text(get).
						Style(fillW, s.FontSize(fsBody), s.MaxLines(3), s.TextColor(s.Palette.Text)).
						Selectable().
						Tooltip(get)
				}
				ui.Show(func() bool {
					a.watch()
					return len(n.failed) > 0
				}, func() {
					line(func() string {
						a.watch()
						return a.Tf("cleanup.failed", names(n.failed))
					})
					ui.Show(func() bool {
						a.watch()
						return !canRetry()
					}, func() {
						msg := a.T("cleanup.check")
						ui.Text(msg).
							Style(fillW, s.FontSize(fsSmall), s.MaxLines(3), s.TextColor(fg)).
							Selectable().
							Tooltip(msg)
					})
				})
				ui.Show(func() bool {
					a.watch()
					return len(n.check) > 0
				}, func() {
					line(func() string {
						a.watch()
						return a.Tf("cleanup.unknown", names(n.check))
					})
				})
			})
			ui.Row().Style(s.Gap(sp2), s.Align(s.Center), s.NoShrink(true)).Children(func() {
				ui.Show(func() bool {
					a.watch()
					return canRetry()
				}, func() {
					actionButton(a.T("cleanup.retry"), func() {
						a.retryKeyCleanup()
					}).Disabled(func() bool {
						a.watch()
						return a.isBusy("provider.cleanup") || !a.configReady() || a.isBusy("provider.key")
					})
				})
				actionButton(a.T("common.close"), func() {
					*n = keyCleanupNotice{}
					a.bump()
				}).Disabled(func() bool {
					a.watch()
					return a.isBusy("provider.cleanup")
				})
			})
		})
	})
}

func init() {
	register(map[string]msg{
		"cleanup.savedWarning": {"配置已保存，部分系统密钥清理失败。", "Configuration saved. Some stored keys could not be deleted.", "設定を保存しました。一部のキーを削除できませんでした。"},
		"cleanup.savedUnknown": {"配置已保存，请核实旧密钥的清理结果。", "Configuration saved. Check whether the old keys were removed.", "設定を保存しました。以前のキーの削除状況を確認してください。"},
		"cleanup.failed":       {"配置已保存。以下供应商的系统密钥清理失败　%s", "Configuration saved. Stored keys could not be deleted for %s.", "設定を保存しました。次のプロバイダーの保存済みキーを削除できませんでした　%s"},
		"cleanup.check":        {"请在系统凭据库中核实，注意保留重新添加的同名供应商密钥。", "Check the OS credential store. Keep keys for providers you have added back.", "OS の資格情報を確認し、同名で再登録したプロバイダーのキーは残してください。"},
		"cleanup.unknown":      {"配置已保存。请在系统凭据库中核实以下供应商的旧密钥是否已清理　%s", "Configuration saved. Check the OS credential store for old keys belonging to %s.", "設定を保存しました。次のプロバイダーの古いキーが OS の資格情報に残っていないか確認してください　%s"},
		"cleanup.retry":        {"重试清理", "Retry cleanup", "削除を再試行"},
		"cleanup.retryFailed":  {"未能确认密钥已清理，请检查系统凭据库。", "Could not confirm removal. Check the OS credential store.", "キーの削除を確認できません。OS の資格情報を確認してください。"},
		"cleanup.done":         {"已清理本次重试的系统密钥。", "The retried keys were removed.", "再試行したキーを削除しました。"},
	})
}
