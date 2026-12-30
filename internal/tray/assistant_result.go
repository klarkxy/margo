package tray

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/store"
)

// Only a complete structured tool result can produce navigation. Never
// interpret assistant prose as an executable command or arbitrary URL.
func (a *App) assistantResult(tb *assistant.ToolBlock) bool {
	if tb.Status != assistant.ToolStatusDone || tb.IsError || tb.Output == "" {
		return false
	}
	switch tb.Name {
	case "get_usage":
		var m api.Metrics
		if json.Unmarshal([]byte(tb.Output), &m) != nil {
			return false
		}
		idx := slices.Index(metricWindows, m.Range)
		if idx < 0 {
			return false
		}
		ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp2, 0)).Children(func() {
			ui.Row().Style(fillW, s.Gap(sp2), s.Align(s.Center)).Children(func() {
				ui.Text(a.focusLabel(assistant.Focus{Area: "usage", Window: m.Range})).Style(grow1, s.FontWeight(s.Semibold))
				actionButton(a.T("insight.details"), func() {
					a.usage.rangeIdx = idx
					a.usage.insights = true
					a.navigate(PageUsage)
					a.publishHints()
				})
			})
			total := reportedTokens(int64(m.Usage.Total()), m.UsageJobs > 0 || m.Usage.Total() > 0)
			ui.Text(a.Tf("guide.totals", m.DoneJobs+m.ErrorJobs, total)).Style(fillW)
			if line := a.usageHeadline(m); line != "" {
				muted(line).Style(fillW)
			}
			if m.MissingUsageJobs > 0 {
				muted(a.Tf("usage.missing", m.MissingUsageJobs)).Style(fillW)
			}
		})
		return true
	case "test_rules":
		var result []store.EffectiveSetting
		var params struct {
			Ref    string `json:"ref"`
			Author string `json:"author"`
		}
		if json.Unmarshal([]byte(tb.Output), &result) != nil || len(result) == 0 || json.Unmarshal(tb.Args, &params) != nil || params.Ref == "" {
			return false
		}
		ui.Column().Style(fillW, s.Gap(sp1), s.Padding(sp2, 0)).Children(func() {
			ui.Text(a.Tf("guide.ruleResult", params.Ref)).Style(fillW, s.FontWeight(s.Semibold)).Selectable()
			if author := strings.TrimSpace(strings.TrimPrefix(params.Author, "@")); author != "" {
				muted("@" + author).Style(fillW).Selectable()
			}
			a.ruleSummaryLine(api.RuleEffect{Before: result, After: result})
			if st := settingOf(result, "timeout"); st.Source != "" {
				muted(a.T("field.timeout") + " · " + a.settingOrigin(st)).Style(fillW)
			}
		})
		return true
	case "list_pulls":
		var result struct {
			Pulls []struct {
				PR    string `json:"pr"`
				State string `json:"state"`
			} `json:"pulls"`
		}
		if json.Unmarshal([]byte(tb.Output), &result) != nil || len(result.Pulls) == 0 {
			return false
		}
		type ref struct {
			repo   string
			number int
			status string
		}
		var refs []ref
		for _, p := range result.Pulls {
			repo, n, ok := pastedPR(p.PR)
			if !ok {
				continue
			}
			label := ""
			if k := kindKey(prKind(p.State)); catalog[k] != (msg{}) {
				label = a.T(k)
			}
			refs = append(refs, ref{repo, n, label})
			if len(refs) == 3 {
				break
			}
		}
		if len(refs) == 0 {
			return false
		}
		ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
			for _, r := range refs {
				ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
					muted(r.status)
					actionButton(prRef(r.repo, r.number), func() { a.openPR(r.repo, r.number) }).Style(grow1)
				})
			}
		})
		return true
	}
	return false
}

// A repository in a proposal is one aggregate config change. Expand only
// the actual differences to avoid making people compare JSON objects.
func (a *App) changeDisplay(change assistant.FieldChange) []assistant.FieldChange {
	name, repo := strings.CutPrefix(change.Field, "repo:")
	if !repo {
		return []assistant.FieldChange{change}
	}
	lookup := func(raw string) (map[string]json.RawMessage, store.RepoConfig, bool) {
		if raw == "—" {
			return nil, store.RepoConfig{}, true
		}
		var row map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &row) != nil {
			return nil, store.RepoConfig{}, false
		}
		var cfg store.RepoConfig
		if json.Unmarshal([]byte(raw), &cfg) != nil {
			return nil, store.RepoConfig{}, false
		}
		return row, cfg, true
	}
	before, beforeCfg, ok := lookup(change.Before)
	after, afterCfg, ok2 := lookup(change.After)
	if !ok || !ok2 {
		return []assistant.FieldChange{change}
	}
	var out []assistant.FieldChange
	if before == nil || after == nil {
		left, right := a.T("common.none"), a.T("guide.override")
		if after == nil {
			left, right = right, left
		}
		out = append(out, assistant.FieldChange{Field: name, Before: left, After: right})
	}
	beforeMode, afterMode := beforeCfg.EffectiveWatchMode(), afterCfg.EffectiveWatchMode()
	if beforeMode != afterMode {
		watchValue := func(mode string) string {
			if mode == "" {
				return "follow"
			}
			return mode
		}
		out = append(out, assistant.FieldChange{
			Field:  fmt.Sprintf("repo:%s|watch_mode", name),
			Before: watchValue(beforeMode),
			After:  watchValue(afterMode),
		})
	}
	var keys []string
	for k := range before {
		keys = append(keys, k)
	}
	for k := range after {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	show := func(v json.RawMessage) string {
		if len(v) == 0 {
			return "—"
		}
		var value string
		if json.Unmarshal(v, &value) == nil {
			return value
		}
		var values []string
		if json.Unmarshal(v, &values) == nil {
			return strings.Join(values, ", ")
		}
		return string(v)
	}
	for _, k := range slices.Compact(keys) {
		if k == "name" || k == "watch" || k == "watch_mode" || string(before[k]) == string(after[k]) {
			continue
		}
		out = append(out, assistant.FieldChange{Field: fmt.Sprintf("repo:%s|%s", name, k), Before: show(before[k]), After: show(after[k])})
	}
	return out
}
