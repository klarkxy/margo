package tray

import (
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/store"
)

func init() {
	maps.Copy(stringTable["zh"], map[string]string{
		"cfgProviderHidden": "连接信息有变更（已隐藏路径和凭据）",
		"cfgExecution":      "执行细节",
		"cfgAdvancedLimits": "高级限制",
		"cfgTotalLimit":     "后台任务总时限：%s",
		"cfgEditTotal":      "调整总时限",
		"cfgTotalWarning":   "后台任务还要等待模型名额，可能在审查预算用完前就截止。",
		"cfgInvalidTotal":   "请检查后台任务总时限",
		"cfgChangeCount":    "查看更改 (%d)",
		"cfgRevertOne":      "撤回",
		"cfgLocate":         "定位错误",
		"cfgOn":             "开",
		"cfgOff":            "关",
		"cfgEmpty":          "空",
		"cfgUnfinished":     "未填完",
		"cfgMissing":        "未配置",
		"cfgRepoOrder":      "仓库顺序",
		"cfgModelOverrides": "模型覆盖",
	})
	maps.Copy(stringTable["ja"], map[string]string{
		"cfgProviderHidden": "接続設定を変更（パスと認証情報は非表示）",
		"cfgExecution":      "実行の詳細",
		"cfgAdvancedLimits": "詳細な制限",
		"cfgTotalLimit":     "タスク全体の制限：%s",
		"cfgEditTotal":      "制限時間を変更",
		"cfgTotalWarning":   "モデル枠の待ち時間も含むため、実働時間の上限より先に終了する場合があります。",
		"cfgInvalidTotal":   "タスク全体の制限時間を確認してください",
		"cfgChangeCount":    "変更内容 (%d)",
		"cfgRevertOne":      "元に戻す",
		"cfgLocate":         "エラーへ移動",
		"cfgOn":             "オン",
		"cfgOff":            "オフ",
		"cfgEmpty":          "空",
		"cfgUnfinished":     "未入力",
		"cfgMissing":        "未設定",
		"cfgRepoOrder":      "リポジトリの順序",
		"cfgModelOverrides": "モデルの上書き",
	})
	maps.Copy(stringTable["en"], map[string]string{
		"cfgProviderHidden": "Connection changed (path and credentials hidden)",
		"cfgExecution":      "Execution details",
		"cfgAdvancedLimits": "Advanced limits",
		"cfgTotalLimit":     "Overall job limit: %s",
		"cfgEditTotal":      "Edit job limit",
		"cfgTotalWarning":   "Time waiting for a model slot counts toward the job limit. The job may end before the review budget runs out.",
		"cfgInvalidTotal":   "Check the overall job limit",
		"cfgChangeCount":    "Changes (%d)",
		"cfgRevertOne":      "Undo",
		"cfgLocate":         "Go to field",
		"cfgOn":             "On",
		"cfgOff":            "Off",
		"cfgEmpty":          "Empty",
		"cfgUnfinished":     "Incomplete",
		"cfgMissing":        "Not set",
		"cfgRepoOrder":      "Repository order",
		"cfgModelOverrides": "Model overrides",
	})
}

func (m *Model) reviewJobLimit(c *ui.Context) {
	colors := pal(c)
	raw := strings.TrimSpace(m.cfgForm.WatchTimeout)
	if raw == "" && !m.cfgForm.emptyLimits["watch.job_timeout"] {
		defaults, _ := store.ResolveWatch(store.Config{})
		raw = defaults.JobTimeout.String()
		if strings.HasSuffix(raw, "m0s") {
			raw = strings.TrimSuffix(raw, "0s")
		}
	}
	total, err := time.ParseDuration(raw)
	label := fmt.Sprintf(m.Text("cfgTotalLimit"), raw)
	if err != nil || total <= 0 {
		label = m.Text("cfgInvalidTotal")
	}
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, label).FontSize(12).Bold().TextColor(colors.TextMuted)
		if uiButtonSmall(c, m.Text("cfgEditTotal"), btnSecondary).Clicked() {
			m.jumpToConfigField("watch.job_timeout")
		}
	})
	if budget, e := time.ParseDuration(strings.TrimSpace(m.cfgForm.Timeout)); e == nil && total > 0 && budget >= total {
		ui.Text(c, m.Text("cfgTotalWarning")).FontSize(12).TextColor(colors.Warning)
	}
}

// Focus once, after the destination page and any disclosure have mounted.
// The UI scrolls the focused editor into view, even in compact windows.
func (m *Model) focusConfigEditor(key string, editor ui.Element) {
	if m.focusConfigKey == key && key != "" {
		m.focusConfigKey = ""
		editor.Focus()
	}
}

func (m *Model) locateRepoTab(tab int) {
	if m.ActivePage() != PageRepos {
		m.repoReturn, m.repoResume = nil, nil
	}
	m.repoTab = tab
	m.SetActivePage(PageRepos)
}

func (m *Model) jumpToConfigField(key string) {
	m.changesOpen = false
	m.focusConfigKey = key
	sub := ConfigSubPolling
	switch {
	case key == "watch.owners" || strings.HasPrefix(key, "watch.owners["):
		m.focusConfigKey = "watch.owners"
		m.locateRepoTab(reposDiscovery)
		return
	case key == "routes" || strings.HasPrefix(key, "routes[") || strings.HasPrefix(key, "routes.") || key == "people" || strings.HasPrefix(key, "people["):
		m.focusConfigKey = ""
		m.locateRepoTab(reposRoutes)
		return
	case key == "watch.who" || key == "watch.authors" || strings.HasPrefix(key, "watch.authors["):
		m.locateRepoTab(reposScope)
		m.focusConfigKey = ""
		return
	case strings.HasPrefix(key, "repos."):
		rest := strings.TrimPrefix(key, "repos.")
		repoName := rest
		field := ""
		if dot := strings.LastIndexByte(rest, '.'); dot >= 0 {
			repoName = rest[:dot]
			field = rest[dot+1:]
		}
		prefix := "repo-advanced:" + store.RepoKey(repoName) + ":"
		switch field {
		case "model", "intensity", "effort", "plan", "language":
			m.SetExpanded(prefix+"model", true)
		case "inline_min_severity":
			m.SetExpanded(prefix+"inline", true)
		case "timeout", "idle_timeout", "max_lines", "tokens_per_day":
			m.SetExpanded(prefix+"resources", true)
		}
		m.openRepoList(repoName)
		return
	case strings.HasPrefix(key, "repos["):
		index, ok := strings.CutSuffix(strings.TrimPrefix(key, "repos["), "].name")
		if i, err := strconv.Atoi(index); ok && err == nil && i >= 0 && i < len(m.cfgForm.Repos) {
			name := strings.TrimSpace(m.cfgForm.Repos[i].Name)
			if len(store.RepoIndices(store.Config{Repos: m.cfgForm.Repos}, name)) > 1 {
				m.focusConfigKey = ""
			}
			m.openRepoList(name)
			return
		}
		m.focusConfigKey = ""
		m.openRepoList("")
		return
	case strings.HasPrefix(key, "models.") && strings.HasSuffix(key, ".max_concurrency"):
		modelKey := strings.TrimSuffix(strings.TrimPrefix(key, "models."), ".max_concurrency")
		sub = ConfigSubModel
		sel := strings.TrimSpace(m.cfgForm.Model)
		if sel != "" && !store.IsPoolSyntax(sel) {
			if defKey, _ := m.getModelConcurrencyInput(sel, ""); defKey == modelKey {
				m.setModelSection(modelsDefault)
				m.focusConfigKey = key
				break
			}
		}
		findPool := func(poolName string) bool {
			pool, ok := m.cfgForm.Pools[poolName]
			if !ok {
				return false
			}
			for _, member := range pool.Models {
				if mk, _ := m.getModelConcurrencyInput(member, ""); mk == modelKey {
					m.SetExpanded("pool:"+poolName, true)
					m.setModelSection(modelsPools)
					m.focusConfigKey = poolMemberConcurrencyFocusKey(poolName, modelKey)
					return true
				}
			}
			return false
		}
		matchedPool := false
		if store.IsPoolSyntax(sel) {
			if name, ok := store.ParsePoolRef(sel); ok {
				if _, exact, found := store.LookupPool(m.cfgForm.Pools, name); found {
					matchedPool = findPool(exact)
				}
			}
		}
		if !matchedPool {
			for _, poolName := range sortedPoolNames(m.cfgForm.Pools) {
				if findPool(poolName) {
					matchedPool = true
					break
				}
			}
		}
		if matchedPool {
			break
		}
		if prov, modelID, ok := strings.Cut(modelKey, "/"); ok && prov != "" && modelID != "" && containsString(m.orderedProviderNames(), prov) {
			m.selectedProvider = prov
			m.setModelSection(modelsProviders)
			m.providerPaneExpanded = false
			st := m.modelEditor("provider-detail:" + prov)
			st.source = prov
			st.text = modelID
			m.focusConfigKey = key
			break
		}
		m.setModelSection(modelsDefault)
		m.focusConfigKey = key
	case strings.HasPrefix(key, "provider.url."):
		name := strings.TrimPrefix(key, "provider.url.")
		provCfg, hasProv := m.providerConfigFor(name)
		targetChanged := hasProv && m.providerDetailTarget != provCfg
		// Match a sidebar selection even when returning to the same detail
		// target: the dismissed add form can still own a pending key.
		if m.customProvOpen || m.providerAddKey != "" || m.selectedProvider != name || targetChanged {
			m.closeProviderAdd()
		}
		m.selectedProvider = name
		m.setModelSection(modelsProviders)
		m.providerPaneExpanded = false
		m.providerDetailAdvanced = true
		if hasProv {
			// Align the detail target so the first frame does not reset the
			// advanced disclosure before the URL editor mounts.
			m.providerDetailTarget = provCfg
		}
		sub = ConfigSubModel
	case key == "idle_timeout" || key == "timeout" || key == "max_lines":
		sub = ConfigSubReview
		if key == "idle_timeout" {
			m.advReviewOpen = true
		}
	case key == "logs.keep_days":
		sub = ConfigSubUI
	case key == "watch.job_timeout":
		m.advPollingOpen = true
	}
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(sub)
}

func (m *Model) configActionBarSlot(c *ui.Context, ready, dirty, canSave bool, savedMsg string) {
	if !dirty {
		m.changesOpen = false
	}
	if !ready || !m.hasConfigSaveActions(dirty, savedMsg) {
		return
	}
	colors := pal(c)
	var fields []string
	if dirty {
		fields = m.pendingConfigFields()
	}
	ui.Column(c).Key("settings:fixed-actions").FillWidth().Shrink(0).Padding(8, 16).Gap(6).
		Background(colors.Surface).BorderWidth(1, 0, 0, 0).BorderColor(colors.Border).Children(func() {
		if m.changesOpen && len(fields) > 0 {
			m.configChangeList(c, fields, canSave && !m.configSaveInFlight())
		}
		ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
			if width, _ := c.Size(); width < 600 {
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					if len(fields) > 0 && uiDisclosure(c, fmt.Sprintf(m.Text("cfgChangeCount"), len(fields)), m.changesOpen).Clicked() {
						m.changesOpen = !m.changesOpen
					}
					ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Children(func() {
						m.renderConfigSaveStatus(c, dirty, savedMsg)
					})
				})
				ui.Row(c).FillWidth().Wrap().Gap(8).AlignItems(ui.Center).Children(func() {
					ui.Spacer(c)
					m.renderConfigSaveActions(c, dirty, canSave, savedMsg)
				})
				return
			}
			if len(fields) > 0 && uiDisclosure(c, fmt.Sprintf(m.Text("cfgChangeCount"), len(fields)), m.changesOpen).Clicked() {
				m.changesOpen = !m.changesOpen
			}
			ui.Row(c).Grow(1).MinWidth(0).AlignItems(ui.Center).Children(func() {
				m.renderConfigSaveStatus(c, dirty, savedMsg)
			})
			m.renderConfigSaveActions(c, dirty, canSave, savedMsg)
		})
	})
}

func (m *Model) configChangeList(c *ui.Context, fields []string, editable bool) {
	_, height := c.Size()
	groups := m.changeImpact(fields)
	ui.Scroll(c).Key("settings:change-list").FillWidth().Height(min(height/4, float32(min(len(fields), 3))*56+60)).Children(func() {
		ui.Column(c).FillWidth().Padding(0, 12, 0, 0).Gap(6).Children(func() { m.renderImpact(c, groups, editable) })
	})
}
