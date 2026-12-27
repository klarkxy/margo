package tray

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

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

func (a *App) keyCleanupBar(c *ui.Context) {
	n := &a.cfg.keyCleanup
	if len(n.failed)+len(n.check) == 0 {
		return
	}
	p := pal(c)
	_, supported := a.client.(keyCleanupClient)
	retry := supported && n.retryable(&a.cfg)
	busy := a.isBusy("provider.cleanup")
	names := func(keys []string) string {
		out := make([]string, len(keys))
		for i, k := range keys {
			out[i] = fallback(k, a.T("common.default"))
		}
		return strings.Join(out, ", ")
	}
	ui.Row(c.Key("key-cleanup")).FillWidth().Gap(sp2).Padding(sp3, sp4).AlignItems(ui.Center).Background(p.WarningSoft).Children(func() {
		ui.Column(c).Grow(1).Gap(sp1).Children(func() {
			line := func(msg string) { ui.Text(c, msg).FillWidth().Selectable().MaxLines(3).Tooltip(msg).TextColor(p.Text) }
			if len(n.failed) > 0 {
				line(a.Tf("cleanup.failed", names(n.failed)))
				if !retry {
					line(a.T("cleanup.check"))
				}
			}
			if len(n.check) > 0 {
				line(a.Tf("cleanup.unknown", names(n.check)))
			}
		})
		if retry && ui.Button(c, a.T("cleanup.retry")).Disabled(busy || !a.configReady() || a.isBusy("provider.key")).Clicked() {
			a.retryKeyCleanup()
		}
		if ui.Button(c, a.T("common.close")).Disabled(busy).Clicked() {
			*n = keyCleanupNotice{}
		}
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
