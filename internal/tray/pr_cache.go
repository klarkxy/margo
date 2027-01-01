package tray

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/ELY-Open-Source/CrychicUI/icon"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
)

type prCacheClient interface {
	PRCache(context.Context, state.PRKey, string) (api.PRCacheDetail, error)
}

// Entries live with one PR detail and its timeline revision. The empty key
// covers all recorded attempts, independently of the timeline cursor.
type prCacheState struct {
	key                    state.PRKey
	epoch, generation      uint64
	summaryRev, attemptRev uint64
	entries                map[string]*prCacheEntry
	unsupported            bool
}

func (c *prCacheState) bump(id string) {
	if id == "" {
		c.summaryRev++
	} else {
		c.attemptRev++
	}
}

type prCacheEntry struct {
	detail          api.PRCacheDetail
	loading, failed bool
}

func (e *prCacheEntry) ready() bool { return e != nil && !e.loading && !e.failed }

func (c *prCacheState) matches(s *Snapshot) bool {
	return c.epoch == s.accountEpoch && c.generation == s.generation
}

func (a *App) loadPRCache(d *prDetails, id string) *prCacheEntry {
	c := &d.cache
	client, ok := a.client.(prCacheClient)
	if !ok || c.unsupported || !a.snap.Status.Workbench || !a.snap.Online || a.snap.accountPending ||
		a.prs.detail != d || !c.matches(a.snap) || !sameLogin(a.identity(), d.account) || !a.currentAccount(c.epoch) {
		return nil
	}
	if entry := c.entries[id]; entry != nil {
		return entry
	}
	if c.entries == nil {
		c.entries = make(map[string]*prCacheEntry)
	}
	entry := &prCacheEntry{loading: true}
	c.entries[id] = entry
	key := c.key
	var result api.PRCacheDetail
	a.query("", func(ctx context.Context) error {
		var err error
		result, err = client.PRCache(ctx, key, id)
		return err
	}, a.accountCallback(func(err error) {
		if a.prs.detail != d || c.entries[id] != entry {
			return
		}
		if !a.snap.Online || a.snap.accountPending || !c.matches(a.snap) || !sameLogin(a.identity(), d.account) {
			delete(c.entries, id)
			c.bump(id)
			return
		}
		entry.loading = false
		var apiErr *api.Error
		if id == "" && errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			c.unsupported = true
			c.bump(id)
			return
		}
		if err != nil || !strings.EqualFold(result.PR, d.key) || result.AttemptID != id {
			entry.failed = true
			c.bump(id)
			return
		}
		entry.detail = result
		c.bump(id)
	}))
	return entry
}

// Match the local cache API's attribution check before using embedded attempt
// usage as a fallback: reject conflicting review/publish accounts and
// unattributed account-change skips.
func cacheAttemptOwned(at *engine.AttemptView, account string) bool {
	if at == nil {
		return false
	}
	if at.ReviewLogin != "" && !sameLogin(at.ReviewLogin, account) {
		return false
	}
	if at.Publish != nil {
		if at.Publish.Account != "" && !sameLogin(at.Publish.Account, account) {
			return false
		}
		if at.ReviewLogin == "" && at.Publish.Account == "" &&
			(at.Publish.Reason == engine.ReasonAccountChanged || at.Publish.Reason == engine.ReasonAccountUnverified) {
			return false
		}
	}
	return true
}

func addCacheUsage(d *api.PRCacheDetail, u *state.Usage) {
	d.Attempts++
	if u == nil {
		return
	}
	input := d.Input
	for _, n := range [...]int{u.UncachedInput, u.CacheRead, u.CacheWrite} {
		if n < 0 || int64(n) > math.MaxInt64-input {
			return
		}
		input += int64(n)
	}
	if input > d.Input {
		d.Reported++
		d.Input = input
		d.Read += int64(u.CacheRead)
		d.Write += int64(u.CacheWrite)
	}
}

func cacheUsage(at *engine.AttemptView) api.PRCacheDetail {
	var detail api.PRCacheDetail
	addCacheUsage(&detail, at.Usage)
	return detail
}

func (d *prDetails) attemptCache(at *engine.AttemptView) api.PRCacheDetail {
	if entry := d.cache.entries[at.ID]; at.ID != "" && entry.ready() {
		return entry.detail
	}
	if !cacheAttemptOwned(at, d.account) {
		return api.PRCacheDetail{}
	}
	return cacheUsage(at)
}

// Older services only expose usage embedded in the account-filtered timeline.
// Count missing samples towards coverage, never towards an average of rates.
func (d *prDetails) loadedCache(it PRItem) (api.PRCacheDetail, string) {
	var total api.PRCacheDetail
	for _, ev := range d.timeline.Events {
		if ev.Attempt == nil || !cacheAttemptOwned(ev.Attempt, d.account) {
			continue
		}
		addCacheUsage(&total, ev.Attempt.Usage)
	}
	if total.Attempts == 0 {
		if at := it.View.Running; at != nil && cacheAttemptOwned(at, d.account) {
			return cacheUsage(at), "prcache.current"
		}
		if at := it.View.Last; at != nil && cacheAttemptOwned(at, d.account) {
			return cacheUsage(at), "prcache.last"
		}
	}
	return total, "prcache.loaded"
}

func prCacheRate(read, input int64) string {
	if input <= 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(read)/float64(input))
}

func (a *App) cacheHit(v api.PRCacheDetail) string {
	return a.Tf("prcache.hit", prCacheRate(v.Read, v.Input))
}

// Keep exact token counts legible in expanded rows.
func cacheCount(n int64) string {
	digits := fmt.Sprint(n)
	prefix := ""
	if strings.HasPrefix(digits, "-") {
		prefix = "-"
		digits = digits[1:]
	}
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return prefix + digits
}

func (a *App) cacheInput(input, read int64) string {
	return a.Tf("prcache.input", cacheCount(input), cacheCount(read))
}

func (a *App) prCacheSummary(it PRItem, d *prDetails) {
	entry := a.loadPRCache(d, "")
	var v api.PRCacheDetail
	scope := "prcache.total"
	if entry.ready() {
		v = entry.detail
	} else {
		v, scope = d.loadedCache(it)
	}
	label := a.T(scope) + " · " + a.cacheHit(v)
	extra := ""
	if v.Input > 0 {
		extra = "· " + a.Tf("prcache.summary", fmtTokens(v.Input), fmtTokens(v.Input-v.Read))
	} else if (entry != nil && entry.loading) || (entry == nil && d.loading && v.Attempts == 0) {
		label = a.Tf("prcache.hit", a.T("common.loading"))
	}
	a.collapsible("pr-cache", a.T("pr.usage"), d.expanded("pr-cache"), func() {
		muted(label + " " + extra).Style(fillW).Selectable()
		if it.View.Running != nil {
			ui.DynamicOn(func() int64 {
				a.watch()
				current, ok := a.selectedPR()
				at := current.View.Running
				if !ok || a.prs.detail != d || at == nil || at.ID != it.View.Running.ID {
					return 0
				}
				// Only the attempt includes workers evicted from the live snapshot.
				if at.Usage != nil && at.Usage.Total() > 0 {
					return at.Usage.Total()
				}
				var tokens int64
				for _, w := range a.attemptWorkers(current.Key, at.ID) {
					if w.Usage != nil {
						tokens += int64(w.Usage.Total())
					}
				}
				return tokens
			}, func(tokens int64) {
				if tokens > 0 {
					muted(a.Tf("pr.liveTokens", fmtTokens(tokens))).Tooltip(a.T("pr.liveUsage"))
				}
			})
		}
		if v.Attempts > 0 {
			muted(a.Tf("prcache.coverage", v.Reported, v.Attempts)).Style(fillW).Tooltip(a.T("usage.definition"))
		}
		a.cacheCounts(d, "", v, entry)
	})
}

func (a *App) attemptCacheDetails(d *prDetails, at *engine.AttemptView) {
	var entry *prCacheEntry
	if at.ID != "" {
		entry = a.loadPRCache(d, at.ID)
	}
	v := d.attemptCache(at)
	a.cacheCounts(d, at.ID, v, entry)
	for _, stage := range v.Stages {
		if stage.Input > 0 {
			a.cacheStage(stage)
		}
	}
}

func (a *App) cacheCounts(d *prDetails, id string, v api.PRCacheDetail, entry *prCacheEntry) {
	if v.Input > 0 {
		ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2)).Children(func() {
			muted(a.cacheInput(v.Input, v.Read)).Selectable()
			muted(a.Tf("prcache.misses", cacheCount(v.Input-v.Read), cacheCount(v.Write))).Selectable()
		})
	} else if entry == nil || !entry.loading {
		muted(a.T("prcache.missing")).Style(fillW)
	}
	if entry != nil && entry.loading {
		muted(a.T("common.loading"))
	} else if entry != nil && entry.failed {
		actionButton(a.T("prcache.retry"), func() {
			delete(d.cache.entries, id)
			d.cache.bump(id)
			a.bump()
		})
	}
}

func (a *App) cacheStage(st api.PRCacheStage) {
	kind := st.Kind
	switch kind {
	case "planner":
		kind = "plan"
	case "reviewer":
		kind = "directions"
	}
	name := a.stage(kind)
	if name == "" {
		name = st.Model
	} else if st.Model != "" {
		name += " · " + st.Model
	}
	ui.Column().Style(fillW, s.Gap(sp1)).Children(func() {
		ui.Row().Style(fillW, s.Align(s.Center), s.Gap(sp2)).Children(func() {
			ui.Text(name).Style(grow1, s.FontWeight(s.Semibold), s.SingleLine(true)).TruncateMiddle().Tooltip(name).Selectable()
			ui.Text(prCacheRate(st.Read, st.Input)).Style(s.NoShrink(true), s.FontWeight(s.Semibold))
		})
		ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2)).Children(func() {
			muted(a.cacheInput(st.Input, st.Read)).Selectable()
			muted(a.Tf("prcache.turns", st.Turns))
			drops := muted(a.Tf("prcache.drops", st.Drops))
			if st.Drops > 0 {
				drops.Style(s.TextColor(s.Palette.Warning))
			}
		})
		if st.FirstInput+st.PriorInput+st.GrowthInput > 0 {
			ui.Row().Style(fillW, s.Wrap(true), s.Gap(sp2)).Children(func() {
				bucket := func(label string, input, read int64) {
					if input <= 0 {
						return
					}
					tip := a.cacheInput(input, read)
					if label == "prcache.prior" {
						tip += "\n" + a.T("prcache.estimate")
					}
					muted(a.Tf(label, prCacheRate(read, input))).Tooltip(tip)
				}
				bucket("prcache.first", st.FirstInput, st.FirstRead)
				bucket("prcache.prior", st.PriorInput, st.PriorRead)
				bucket("prcache.growth", st.GrowthInput, st.GrowthRead)
			})
		}
	})
}

// Keep the rate with its scope. Move secondary counts or model information
// onto the next line as a unit when the detail pane is narrow.
func (a *App) cacheDisclosure(key, label, extra string, open *bool, content func()) ui.Element {
	sig := a.disclosureSignal(open)
	return ui.Column().Key(key).Style(fillW).Children(func() {
		parts := ui.CollapsibleBase(sig)
		parts.Trigger.Label(strings.TrimSpace(label+" "+extra)).Style(fillW, s.Align(s.Start), s.Gap(sp1),
			s.Padding(sp1, 0), s.Radius(radius), s.Hover(s.Background(s.Palette.SurfaceHover))).Children(func() {
			ui.Icon(func() *ui.SVG {
				if sig.Get() {
					return icon.Must("chevron-down")
				}
				return icon.Must("chevron-right")
			}).Style(s.Width(14), s.Height(14), s.Margin(2, 0, 0, 0), s.NoShrink(true), s.TextColor(colFaint))
			ui.Row().Style(grow1, s.Align(s.Center), s.Wrap(true), s.Gap(sp1)).Children(func() {
				ui.Text(label).Style(s.FontWeight(s.Medium))
				if extra != "" {
					muted(extra).TruncateMiddle().Style(s.SingleLine(true), s.MinWidth(0)).Tooltip(extra)
				}
			})
		})
		parts.Panel(func(panel ui.Element) {
			panel.Style(fillW, s.Gap(sp1), s.Padding(sp1, 0, sp1, 14+sp1))
			content()
		})
	})
}

func init() {
	register(map[string]msg{
		"prcache.total":    {"本 PR 累计", "PR total", "PR 計"},
		"prcache.loaded":   {"已加载记录", "Loaded attempts", "読み込み済み"},
		"prcache.current":  {"本次尝试", "Current attempt", "今回の試行"},
		"prcache.last":     {"最近已完成", "Last completed", "直近の完了分"},
		"prcache.hit":      {"缓存命中 %s", "Cache hit %s", "キャッシュ命中 %s"},
		"prcache.summary":  {"输入 %s · 未命中 %s", "Input %s · Misses %s", "入力 %s · ミス %s"},
		"prcache.coverage": {"%d / %d 次尝试已报告输入用量", "Input reported for %d of %d attempts", "入力の報告あり %d / %d 試行"},
		"prcache.input":    {"输入 %s · 读取 %s", "Input %s · Reads %s", "入力 %s · 読み取り %s"},
		"prcache.misses":   {"未命中 %s（含写入 %s）", "Misses %s (including %s writes)", "ミス %s（うち書き込み %s）"},
		"prcache.turns":    {"%d 轮", "Turns %d", "%d ターン"},
		"prcache.drops":    {"命中骤降 %d 次", "Hit rate drops %d", "命中率の急落 %d 回"},
		"prcache.first":    {"首轮 %s", "First turn %s", "初回 %s"},
		"prcache.prior":    {"重复前缀（估）%s", "Est. prefix reuse %s", "推定プレフィックス再利用 %s"},
		"prcache.estimate": {"按不超过上一轮输入量的部分估算，未比较实际前缀。", "Estimated from the previous input size. Actual prefixes are not compared.", "前回の入力長を上限とした推定値です。実際の接頭辞は比較していません。"},
		"prcache.growth":   {"新增 %s", "Growth %s", "増分 %s"},
		"prcache.missing":  {"暂无输入用量", "No input usage reported", "入力の報告なし"},
		"prcache.retry":    {"重试加载缓存数据", "Retry cache details", "キャッシュ情報を再取得"},
	})
}
