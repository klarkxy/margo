package tray

import (
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Baseline fixtures for the desktop UI. Every scenario renders the same data
// at the same three window sizes in the same three languages, so a later
// visual change can be compared against a fixed reference. The assertions
// always run; PNGs are written only when MARGO_WORKBENCH_SHOTS names a
// directory, so a plain go test leaves nothing in the worktree.

type baselineSize struct {
	name string
	w, h int
}

var baselineSizes = []baselineSize{
	{name: "wide", w: 1180, h: 760},
	{name: "detail", w: 480, h: 750},
	{name: "list", w: 360, h: 550},
}

var baselineLanguages = []string{"zh", "en", "ja"}

// Long text in the three UI languages, long enough to wrap or truncate at
// every baseline size.
type baselineText struct {
	title, summary, direction, provider string
}

var baselineLongText = map[string]baselineText{
	"zh": {
		title:     "修复(托盘)：在刷新之间保留草稿选中状态，并让很长的标题在窄窗口里换行而不是把操作挤出窗口",
		summary:   "核验了草稿选中态刷新链路与失败回退缓存，确认跨仓库切换时保留本地筛选状态，长摘要也不会遮住发布操作。",
		direction: "把异步拉取序号收口到模型状态锁统一校验，避免在视图渲染层分散比对草稿编号，分层边界清晰且维护成本低。",
		provider:  "公司内部推理网关-生产环境-备用区域",
	},
	"en": {
		title:     "fix(tray): keep the draft selection across refreshes and wrap a very long title in a narrow window instead of pushing the actions out of it",
		summary:   "Checked the draft selection refresh path and the failure fallback cache, and confirmed that switching repositories keeps the local filter and that a long summary never hides the publish action.",
		direction: "Move the async fetch sequence check into the model state lock instead of comparing draft ids across the view layer, which keeps the boundary clear and cheap to maintain.",
		provider:  "company-internal-inference-gateway-production-secondary-region",
	},
	"ja": {
		title:     "修正(トレイ)：更新をまたいで下書きの選択を保持し、狭いウィンドウでは長いタイトルを折り返して操作を押し出さないようにします",
		summary:   "下書き選択の更新経路と失敗時のフォールバックキャッシュを確認し、リポジトリ切り替えでもローカルフィルタが保たれ、長い要約が公開操作を隠さないことを確かめました。",
		direction: "非同期取得の番号をモデル状態ロックでの一元検証にまとめ、ビュー層で下書き ID を分散比較しないようにして境界を明確にします。",
		provider:  "社内推論ゲートウェイ-本番環境-予備リージョン",
	},
}

const baselineRepo = "klarkxy/margo"

func baselineStatus(lang string) api.Status {
	return api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
}

// baselineHead is the start of a long string, which stays visible when the
// UI truncates the rest with an ellipsis.
func baselineHead(s string) string {
	r := []rune(s)
	if len(r) > 16 {
		r = r[:16]
	}
	return string(r)
}

// baselineLoadsSettled reports whether every asynchronous load the model has
// started has landed: the discovery read, the full draft, the provider
// statuses, the requested provider model lists and any model probe.
func baselineLoadsSettled(m *Model) bool {
	if m.discoverySnapshot().updating {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.providerStatusLoading {
		return false
	}
	for _, loading := range m.providerModelLoading {
		if loading {
			return false
		}
	}
	for name := range m.providerModelRequested {
		if _, ok := m.providerModelCache[name]; !ok && m.providerModelErrs[name] == nil {
			return false
		}
	}
	for _, loading := range m.fullDraftLoad {
		if loading {
			return false
		}
	}
	for _, running := range m.modelProbeRunning {
		if running {
			return false
		}
	}
	return true
}

// baselineSettle frames the view until nothing asynchronous is in flight and
// want holds on the rendered frame. A frame is only accepted when the model
// was already quiet before it was drawn and is still quiet after, so a load
// that lands mid-frame can reach neither an assertion nor an archived
// screenshot. The wait is bounded, so a regression fails instead of hanging.
func baselineSettle(t *testing.T, m *Model, v *ui.Tester, want func(*ui.Tester) bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		quiet := baselineLoadsSettled(m)
		v.Frame()
		if quiet && baselineLoadsSettled(m) && (want == nil || want(v)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a settled frame: %q", v.Texts())
		}
		time.Sleep(time.Millisecond)
	}
}

// baselineNoOverflow fails when a rendered label leaves the window. Labels
// clipped below the fold report no area and are skipped: they are out of
// view, not overflowing.
func baselineNoOverflow(t *testing.T, v *ui.Tester, size baselineSize) {
	t.Helper()
	for _, text := range v.Texts() {
		r, ok := v.Find(text)
		if !ok || r.W <= 0 || r.H <= 0 {
			continue
		}
		if r.X < -0.5 || r.Y < -0.5 || r.X+r.W > float32(size.w)+0.5 || r.Y+r.H > float32(size.h)+0.5 {
			t.Fatalf("label %q leaves the %dx%d window: %+v", text, size.w, size.h, r)
		}
	}
}

// baselineReveal scrolls the page until label is inside the window.
func baselineReveal(t *testing.T, v *ui.Tester, label string, size baselineSize) {
	t.Helper()
	for i := 0; i < 40; i++ {
		if r, ok := v.Find(label); ok && r.W > 0 && r.H > 0 && r.Y >= 0 && r.Y+r.H <= float32(size.h) {
			return
		}
		v.Scroll(float32(size.w)/2, float32(size.h)/2, 0, 120)
		v.Frame()
	}
	t.Fatalf("scrolling never revealed %q in %dx%d: %q", label, size.w, size.h, v.Texts())
}

// baselineShot archives the frame only when MARGO_WORKBENCH_SHOTS names a
// directory.
func baselineShot(t *testing.T, name string, v *ui.Tester) {
	t.Helper()
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := png.Encode(file, v.Image()); err != nil {
		t.Fatal(err)
	}
}

// baselineFrame renders one size of a scenario, waits for a settled frame
// that shows the state the scenario needs, then checks overflow and archives
// the frame.
func baselineFrame(t *testing.T, m *Model, lang, scenario string, size baselineSize, want func(*ui.Tester) bool) *ui.Tester {
	t.Helper()
	v := ui.NewTester(m.View, size.w, size.h)
	baselineSettle(t, m, v, want)
	baselineNoOverflow(t, v, size)
	baselineShot(t, fmt.Sprintf("baseline-%s-%s-%dx%d", scenario, lang, size.w, size.h), v)
	return v
}

// baselineReview is the review sample: one open draft with the three findings
// of draft(), its finished run, and a second pull request for the list.
func baselineReview(t *testing.T, lang string) (*Model, *fakeClient) {
	t.Helper()
	long := baselineLongText[lang]
	cfg := store.DefaultConfig()
	cfg.Model = long.provider + "/klarkxy/deepseek-v4.1-flash"
	cfg.Providers = []store.ProviderConfig{{Name: long.provider, Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Repos = []store.RepoConfig{{Name: baselineRepo, WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{
		status:           baselineStatus(lang),
		cfg:              cfg,
		hasCfg:           true,
		providerStatuses: []api.ProviderStatus{{Name: long.provider, Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "magpie"}},
		providerModels:   map[string][]llm.ProviderModel{long.provider: {{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072}}},
	}
	d := draft("baseline-review")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 154, "32cca84"
	d.Title = long.title
	d.Assessment = &finding.Assessment{Verdict: "approved", Summary: long.summary, Direction: long.direction}
	other := draft("baseline-other")
	other.Owner, other.Repo, other.Number = "klarkxy", "margo", 151
	f.drafts = []store.Draft{d, other}
	run := testAttempt("run-154", baselineRepo, 154, state.OutcomeSucceeded)
	run.Head, run.DraftID = d.HeadSHA, d.ID
	f.attempts = []engine.AttemptView{run}
	selected := testPRView(baselineRepo, 154)
	selected.Head, selected.Title, selected.Author = d.HeadSHA, long.title, "klarkxy"
	f.prs = []engine.PRView{selected, testPRView(baselineRepo, 151)}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select(baselineRepo, 154)
	return m, f
}

// baselineReceipt is an unconfirmed publish: a draft whose publish intent the
// service still has to reconcile.
func baselineReceipt(t *testing.T, lang string) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: baselineRepo, WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{status: baselineStatus(lang), cfg: cfg, hasCfg: true}
	receipt := draft("baseline-receipt")
	receipt.Owner, receipt.Repo, receipt.Number, receipt.HeadSHA = "klarkxy", "margo", 155, "9f1c2ab"
	receipt.PublishIntent = &store.PublishIntent{ID: "verify-only"}
	f.drafts = []store.Draft{receipt}
	f.prs = []engine.PRView{testPRView(baselineRepo, 155)}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select(baselineRepo, 155)
	return m, f
}

// baselineDiscovery is the 58 repository inventory with the configuration
// notices of the current baseline and one repository that carries its own
// token budget and auto-post switch.
func baselineDiscovery(t *testing.T, lang string) (*Model, *fakeClient) {
	t.Helper()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Repos = []store.RepoConfig{{Name: baselineRepo, WatchMode: store.RepoWatchInclude, TokensPerDay: 500_000, AutoPost: boolPtr(true)}}
	f := &fakeClient{
		status:    baselineStatus(lang),
		cfg:       cfg,
		hasCfg:    true,
		inventory: discoveryF58(false),
		effective: api.EffectiveConfig{Notices: []store.ConfigNotice{
			{Field: "repos[2]", Code: store.NoticeLegacyPathOnlyRepo, Value: "D:/legacy/app"},
			{Field: "routes[0].repos[1]", Code: store.NoticeRoutePathPattern, Value: "D:/workspace/app"},
		}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	m.SetActivePage(PageRepos)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.repoQuery = "margo"
	return m, f
}

// baselineSettings is the settings page, either with a usable model selection
// or with one that points at an unconfigured provider. The fixture starts the
// provider status load; the page starts the model list load.
func baselineSettings(t *testing.T, lang string, broken bool) (*Model, *fakeClient) {
	t.Helper()
	long := baselineLongText[lang]
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: long.provider, Protocol: llm.ProtocolOpenAIResponses, BaseURL: "http://127.0.0.1:3425/v1"}}
	cfg.Model = long.provider + "/klarkxy/deepseek-v4.1-flash"
	if broken {
		cfg.Model = "klarkxy/deepseek-v4.1-flash"
	}
	m, f := phaseBFixture(t, cfg)
	f.status.Language = lang
	m.status.Language = lang
	f.providerStatuses = []api.ProviderStatus{{Name: long.provider, Protocol: llm.ProtocolOpenAIResponses, BaseURL: cfg.Providers[0].BaseURL, KeySource: "magpie"}}
	f.providerModels = map[string][]llm.ProviderModel{long.provider: {{ID: "klarkxy/deepseek-v4.1-flash", ContextWindow: 131072}}}
	m.refreshProviderStatuses()
	m.SetConfigSubPage(ConfigSubModel)
	return m, f
}

// baselineSettingsReady waits for the provider statuses the settings page
// renders from, on top of the loads baselineSettle already covers.
func baselineSettingsReady(m *Model) func(*ui.Tester) bool {
	return func(*ui.Tester) bool { return m.providerStatusReady() }
}

func TestUIBaselineFixtures(t *testing.T) {
	t.Run("inventory", func(t *testing.T) {
		inv := discoveryF58(false)
		all := selectInventory(inv.Repos, inventoryAll, "")
		if all.filtered != 58 || all.forks != 16 || all.archived != 20 || all.excluded != 36 || all.issues != 0 {
			t.Fatalf("sample totals = %+v, want 58 known, 16 forks, 20 archived, 36 excluded, 0 issues", all)
		}
		if watched := selectInventory(inv.Repos, inventoryWatched, ""); watched.filtered != 22 || len(watched.rows) != 22 {
			t.Fatalf("watched totals = %+v, want 22", watched)
		}
		for _, lang := range baselineLanguages {
			m, f := baselineDiscovery(t, lang)
			overrides := m.repoOverrideSummary(m.cfgForm.Repos[0])
			if !f.cfg.Repos[0].HasReviewOverrides() || overrides == "" {
				t.Fatalf("sample repository lost its budget and auto-post overrides: %+v", f.cfg.Repos[0])
			}
			for _, size := range baselineSizes {
				v := baselineFrame(t, m, lang, "discovery", size, nil)
				for _, want := range []string{
					fmt.Sprintf(m.Text("discoverySummary"), 58, 22, 22, 0),
					fmt.Sprintf(m.Text("discoverySkipSummary"), 36, 16, 20),
					fmt.Sprintf(m.Text("noticeLegacyPathOnlyRepo"), "repos[2]", "D:/legacy/app"),
					fmt.Sprintf(m.Text("noticeRoutePathPattern"), "routes[0].repos[1]", "D:/workspace/app"),
					overrides,
				} {
					if !v.HasText(want) {
						t.Fatalf("%s %dx%d missing %q: %q", lang, size.w, size.h, want, v.Texts())
					}
				}
				visibleLabel(t, v, m.Text("discoveryRefresh"), float32(size.w), float32(size.h))
			}
		}
	})

	t.Run("review", func(t *testing.T) {
		m, f := baselineReview(t, "zh")
		d := f.drafts[0]
		if len(d.Findings) != 3 {
			t.Fatalf("review sample has %d findings, want 3", len(d.Findings))
		}
		if kept, total := m.postableCounts(d); kept != 2 || total != 2 {
			t.Fatalf("publishable findings = %d of %d, want 2 of 2", kept, total)
		}
		published := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
		wide := baselineSizes[0]
		v := baselineFrame(t, m, "zh", "review", wide, func(v *ui.Tester) bool { return v.HasText(published) })
		// The split layout keeps the list beside the detail.
		visibleLabel(t, v, prRef(baselineRepo, 151), float32(wide.w), float32(wide.h))
		visibleLabel(t, v, m.Text("draftPreviewPublish"), float32(wide.w), float32(wide.h))
		if !v.HasText(m.Text("localOnly")) || !v.HasText(fmt.Sprintf("%s 3", m.Text("resultsTab"))) {
			t.Fatalf("detail lost the three findings or the local-only marker: %q", v.Texts())
		}

		// Switching to history hides the draft actions; returning restores them.
		if err := v.Click(fmt.Sprintf("%s 1", m.Text("historyTab"))); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return m.historyDraft == d.ID && !v.HasText(m.Text("draftPreviewPublish")) })
		if m.historyDraft != d.ID || v.HasText(m.Text("draftPreviewPublish")) || v.HasText(m.Text("discardDraft")) {
			t.Fatalf("history exposed draft actions: %q", v.Texts())
		}
		if err := v.Click(fmt.Sprintf("%s 3", m.Text("resultsTab"))); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(published) })
		if !v.HasText(published) || !v.HasText(m.Text("discardDraft")) {
			t.Fatalf("returning from history lost the draft actions: %q", v.Texts())
		}

		// The publish preview opens on demand and never writes.
		if err := v.Click(m.Text("draftPreviewPublish")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText(m.Text("confirmPublish")) && v.HasText("preview")
		})
		visibleLabel(t, v, m.Text("confirmPublish"), float32(wide.w), float32(wide.h))
		visibleLabel(t, v, m.Text("cancel"), float32(wide.w), float32(wide.h))
		baselineShot(t, fmt.Sprintf("baseline-review-publish-zh-%dx%d", wide.w, wide.h), v)
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return !v.HasText(m.Text("confirmPublish")) })
		if m.publishState() != nil {
			t.Fatal("cancel left the publish dialog open")
		}

		// A compact window shows list and detail one at a time.
		detail := baselineSizes[1]
		compact := baselineFrame(t, m, "zh", "review", detail, nil)
		if compact.HasText(m.Text("backToList")) {
			t.Fatalf("compact window opened on the detail: %q", compact.Texts())
		}
		if err := compact.Click(d.Title); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, compact, func(v *ui.Tester) bool {
			return v.HasText(m.Text("backToList")) && v.HasText(published)
		})
		visibleLabel(t, compact, m.Text("backToList"), float32(detail.w), float32(detail.h))
		visibleLabel(t, compact, m.Text("draftPreviewPublish"), float32(detail.w), float32(detail.h))
		baselineNoOverflow(t, compact, detail)
		baselineShot(t, fmt.Sprintf("baseline-review-detail-zh-%dx%d", detail.w, detail.h), compact)
		if err := compact.Click(m.Text("backToList")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, compact, func(v *ui.Tester) bool { return !v.HasText(m.Text("backToList")) })
		if m.compactDetail || compact.HasText(m.Text("backToList")) {
			t.Fatalf("back to list did not return to the list: %q", compact.Texts())
		}

		list := baselineSizes[2]
		narrow := baselineFrame(t, m, "zh", "review", list, nil)
		visibleLabel(t, narrow, prRef(baselineRepo, 154), float32(list.w), float32(list.h))
		if narrow.HasText(m.Text("backToList")) || narrow.HasText(m.Text("draftPreviewPublish")) {
			t.Fatalf("narrow window showed detail controls in the list: %q", narrow.Texts())
		}

		f.mu.Lock()
		defer f.mu.Unlock()
		if f.postCalls != 0 || len(f.reconciled) != 0 || len(f.reviewRequests) != 0 || f.saveCalls != 0 {
			t.Fatalf("baseline wrote through the client: posts=%d reconciled=%v reviews=%v saves=%d", f.postCalls, f.reconciled, f.reviewRequests, f.saveCalls)
		}
	})

	t.Run("unconfirmed-publish", func(t *testing.T) {
		m, f := baselineReceipt(t, "zh")
		wide := baselineSizes[0]
		v := baselineFrame(t, m, "zh", "receipt", wide, func(v *ui.Tester) bool { return v.HasText(m.Text("reconciliationPending")) })
		if _, ok := v.AccessByRole(ui.RoleButton, m.Text("reconcileDraft")); !ok {
			t.Fatalf("unconfirmed publish has no reconciliation action: %q", v.Texts())
		}
		if err := v.Click(m.Text("reconcileDraft")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool {
			return v.HasText("preview") && v.HasText(m.Text("cancel"))
		})
		if !v.HasText(m.Text("reconcileDraft")) || !v.HasText(m.Text("cancel")) {
			t.Fatalf("reconciliation dialog lost its actions: %q", v.Texts())
		}
		if err := v.Click(m.Text("cancel")); err != nil {
			t.Fatal(err)
		}
		baselineSettle(t, m, v, func(v *ui.Tester) bool { return !v.HasText(m.Text("cancel")) })
		if m.publishState() != nil {
			t.Fatal("cancel left the reconciliation dialog open")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.postCalls != 0 || len(f.reconciled) != 0 {
			t.Fatalf("unconfirmed publish wrote through the client: posts=%d reconciled=%v", f.postCalls, f.reconciled)
		}
	})

	t.Run("config", func(t *testing.T) {
		for _, lang := range baselineLanguages {
			clean, _ := baselineSettings(t, lang, false)
			broken, _ := baselineSettings(t, lang, true)
			notice := broken.invalidModelSelectionNotice()
			if notice == "" {
				t.Fatalf("%s broken configuration reported no invalid model selection", lang)
			}
			for _, size := range baselineSizes {
				v := baselineFrame(t, clean, lang, "settings-clean", size, baselineSettingsReady(clean))
				if clean.invalidModelSelectionNotice() != "" || v.HasText(notice) {
					t.Fatalf("%s %dx%d clean configuration showed %q", lang, size.w, size.h, notice)
				}
				brokenView := baselineFrame(t, broken, lang, "settings-broken", size, func(v *ui.Tester) bool {
					return broken.providerStatusReady() && v.HasText(notice)
				})
				if size.w >= 1080 {
					visibleLabel(t, brokenView, notice, float32(size.w), float32(size.h))
				}
			}

			// The PR preview is open by default only in a wide window.
			preview, pf := baselineSettings(t, lang, false)
			preview.SetConfigSubPage(ConfigSubReview)
			for _, size := range baselineSizes {
				v := baselineFrame(t, preview, lang, "settings-preview", size, baselineSettingsReady(preview))
				if size.w >= 1080 {
					if !v.HasText(preview.Text("prApplied")) || !v.HasText(preview.Text("prDraft")) {
						t.Fatalf("%s wide window hid the preview comparison: %q", lang, v.Texts())
					}
					continue
				}
				if v.HasText(preview.Text("prApplied")) {
					t.Fatalf("%s %dx%d opened the preview without being asked: %q", lang, size.w, size.h, v.Texts())
				}
				baselineReveal(t, v, preview.Text("prCompare"), size)
				if err := v.Click(preview.Text("prCompare")); err != nil {
					t.Fatal(err)
				}
				baselineSettle(t, preview, v, func(v *ui.Tester) bool {
					return v.HasText(preview.Text("prApplied")) && v.HasText(preview.Text("prDraft"))
				})
				baselineShot(t, fmt.Sprintf("baseline-settings-preview-open-%s-%dx%d", lang, size.w, size.h), v)
				if err := v.Click(preview.Text("prCompare")); err != nil {
					t.Fatal(err)
				}
				baselineSettle(t, preview, v, func(v *ui.Tester) bool { return !v.HasText(preview.Text("prApplied")) })
			}
			pf.mu.Lock()
			saves, posts := pf.saveCalls, pf.postCalls
			pf.mu.Unlock()
			if saves != 0 || posts != 0 {
				t.Fatalf("%s preview wrote through the client: saves=%d posts=%d", lang, saves, posts)
			}
		}
	})

	t.Run("long-text", func(t *testing.T) {
		for _, lang := range baselineLanguages {
			long := baselineLongText[lang]
			m, _ := baselineReview(t, lang)
			published := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
			for _, size := range baselineSizes {
				m.compactDetail = size.name == "detail"
				want := func(v *ui.Tester) bool { return v.HasText(prRef(baselineRepo, 151)) }
				if size.name != "list" {
					want = func(v *ui.Tester) bool { return v.HasText(published) }
				}
				v := baselineFrame(t, m, lang, "long-text", size, want)
				if !v.HasText(baselineHead(long.title)) {
					t.Fatalf("%s %dx%d lost the long title: %q", lang, size.w, size.h, v.Texts())
				}
				switch size.name {
				case "wide", "detail":
					visibleLabel(t, v, m.Text("draftPreviewPublish"), float32(size.w), float32(size.h))
					if !v.HasText(baselineHead(long.summary)) || !v.HasText(baselineHead(long.direction)) {
						t.Fatalf("%s %dx%d lost the long assessment: %q", lang, size.w, size.h, v.Texts())
					}
				default:
					visibleLabel(t, v, prRef(baselineRepo, 154), float32(size.w), float32(size.h))
				}
			}
		}
	})

	t.Run("theme", func(t *testing.T) {
		m, _ := baselineReview(t, "zh")
		wide := baselineSizes[0]
		published := fmt.Sprintf(m.Text("draftWillPublish"), 2, 2)
		var palettes []palette
		var texts [][]string
		for _, dark := range []bool{false, true} {
			var got palette
			v := ui.NewTesterWith(func(c *ui.Context) { m.View(c); got = pal(c) }, wide.w, wide.h, ui.TesterOptions{Dark: dark})
			baselineSettle(t, m, v, func(v *ui.Tester) bool { return v.HasText(published) })
			palettes = append(palettes, got)
			texts = append(texts, v.Texts())
			name := "light"
			if dark {
				name = "dark"
			}
			baselineShot(t, fmt.Sprintf("baseline-theme-%s-%dx%d", name, wide.w, wide.h), v)
		}
		if palettes[0] == palettes[1] {
			t.Fatalf("light and dark render the same palette: %+v", palettes[0])
		}
		if !slices.Equal(texts[0], texts[1]) {
			t.Fatalf("light and dark render different content: light %q, dark %q", texts[0], texts[1])
		}
	})
}
