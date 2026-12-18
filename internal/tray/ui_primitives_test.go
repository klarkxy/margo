package tray

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
)

// Long identifiers with slashes, the shapes that break a fixed two-column
// layout first.
const (
	primitivesRepo    = "organization-name/very-long-repository-name#12345"
	primitivesModel   = "provider/team/model-v1"
	primitivesPath    = "internal/tray/ui_layout.go:1234"
	primitivesHeading = "organization-name/very-long-repository-name"
)

// primitivesText is one language's copy for the harness. Every slot has its
// own bracketed marker, so no two nodes share a label: Find matches a label
// exactly and returns the first hit, so a shared string would hide every
// later node from the geometry checks.
type primitivesText struct {
	headerTitle, headerCount, headerAction string
	groupTitle                             string
	formLabel, formValue                   string
	formBareValue                          string
	dataLabel, dataValue                   string
	rowHead, rowRest, rowAction            string
	inertHead, inertRest, inertAction      string
}

var primitivesTexts = map[string]primitivesText{
	"zh": {
		headerTitle:   primitivesHeading + " [页头]",
		headerCount:   "12 [页头计数]",
		headerAction:  "用当前配置重新运行一次 [页头动作]",
		groupTitle:    "仓库范围与自动发现 [分组标题]",
		formLabel:     "仓库范围与自动发现 [表单标签]",
		formValue:     "公司内部推理网关/生产环境/备用区域 [表单值]",
		formBareValue: "公司内部推理网关/生产环境/备用区域 [无标签表单值]",
		dataLabel:     "仓库范围与自动发现 [数据标签]",
		dataValue:     primitivesRepo + " [数据值]",
		rowHead:       primitivesRepo + " [行首]",
		rowRest:       "公司内部推理网关/生产环境/备用区域 [行正文]",
		rowAction:     "用当前配置重新运行一次 [行动作]",
		inertHead:     primitivesRepo + " [惰性行首]",
		inertRest:     "公司内部推理网关/生产环境/备用区域 [惰性行正文]",
		inertAction:   "用当前配置重新运行一次 [惰性行动作]",
	},
	"en": {
		headerTitle:   primitivesHeading + " [header]",
		headerCount:   "12 [header-count]",
		headerAction:  "Rerun with the current configuration [header-action]",
		groupTitle:    "Repository scope and discovery [group-title]",
		formLabel:     "Repository scope and discovery [form-label]",
		formValue:     "company-internal-inference-gateway/production/secondary-region [form-value]",
		formBareValue: "company-internal-inference-gateway/production/secondary-region [bare-form-value]",
		dataLabel:     "Repository scope and discovery [data-label]",
		dataValue:     primitivesRepo + " [data-value]",
		rowHead:       primitivesRepo + " [row-head]",
		rowRest:       "company-internal-inference-gateway/production/secondary-region [row-rest]",
		rowAction:     "Rerun with the current configuration [row-action]",
		inertHead:     primitivesRepo + " [inert-head]",
		inertRest:     "company-internal-inference-gateway/production/secondary-region [inert-rest]",
		inertAction:   "Rerun with the current configuration [inert-action]",
	},
	"ja": {
		headerTitle:   primitivesHeading + " [ヘッダー]",
		headerCount:   "12 [ヘッダー件数]",
		headerAction:  "現在の設定でもう一度実行 [ヘッダー操作]",
		groupTitle:    "リポジトリ範囲と自動検出 [グループ見出し]",
		formLabel:     "リポジトリ範囲と自動検出 [フォームラベル]",
		formValue:     "社内推論ゲートウェイ/本番環境/予備リージョン [フォーム値]",
		formBareValue: "社内推論ゲートウェイ/本番環境/予備リージョン [ラベルなしフォーム値]",
		dataLabel:     "リポジトリ範囲と自動検出 [データラベル]",
		dataValue:     primitivesRepo + " [データ値]",
		rowHead:       primitivesRepo + " [行頭]",
		rowRest:       "社内推論ゲートウェイ/本番環境/予備リージョン [行本文]",
		rowAction:     "現在の設定でもう一度実行 [行操作]",
		inertHead:     primitivesRepo + " [不活性行頭]",
		inertRest:     "社内推論ゲートウェイ/本番環境/予備リージョン [不活性行本文]",
		inertAction:   "現在の設定でもう一度実行 [不活性行操作]",
	},
}

// primitivesHarness renders one of every primitive with long text. The row
// body, the row's inline action and the header action count separately, so a
// test can tell an inline action from a row click.
type primitivesHarness struct {
	rowClicks    int
	actionClicks int
	inertClicks  int
	headerClicks int
}

func (h *primitivesHarness) view(text primitivesText, state rowState, headerDisabled bool) func(*ui.Context) {
	return func(c *ui.Context) {
		ui.Column(c).FillWidth().Padding(12).Gap(12).Children(func() {
			uiPageHeader(c, text.headerTitle, text.headerCount, func() {
				if uiButtonSmall(c, text.headerAction, btnSecondary).Disabled(headerDisabled).Clicked() {
					h.headerClicks++
				}
			})
			uiGroup(c, text.groupTitle, true, func() {
				// A labelled field carries its label as its accessible name,
				// the way cfgField wires it.
				uiFormRow(c, text.formLabel, func() {
					value := text.formValue
					uiField(c, "", &value, primitivesModel).Label(text.formLabel)
				})
				// An unlabelled row mounts no label column at all.
				uiFormRow(c, "", func() {
					value := text.formBareValue
					uiField(c, "", &value, primitivesModel)
				})
				uiDataRow(c, text.dataLabel, text.dataValue, primitivesPath)
			})
			uiListRow(c, "primitives:row", state, func() { h.rowClicks++ }, func() {
				ui.Text(c, text.rowHead).FontSize(layoutMetaSize).Bold().TextColor(pal(c).Accent).MaxLines(1).Ellipsis("...")
			}, func() {
				ui.Text(c, text.rowRest).FontSize(layoutBodySize).MaxLines(layoutTitleLines).Ellipsis("...")
			}, func() {
				if uiButtonSmall(c, text.rowAction, btnQuiet).Clicked() {
					h.actionClicks++
				}
			})
			// A row with no onClick still keeps its action slot, so the
			// content must stretch instead of filling the whole line.
			uiListRow(c, "primitives:inert", rowState{}, nil, func() {
				ui.Text(c, text.inertHead).FontSize(layoutMetaSize).Bold().TextColor(pal(c).Accent).MaxLines(1).Ellipsis("...")
			}, func() {
				ui.Text(c, text.inertRest).FontSize(layoutBodySize).MaxLines(layoutTitleLines).Ellipsis("...")
			}, func() {
				if uiButtonSmall(c, text.inertAction, btnQuiet).Clicked() {
					h.inertClicks++
				}
			})
		})
	}
}

// primitivesRectOf returns the box of the node showing label.
func primitivesRectOf(t *testing.T, v *ui.Tester, label string) ui.Rect {
	t.Helper()
	r, ok := v.Find(label)
	if !ok || r.W <= 0 || r.H <= 0 {
		t.Fatalf("label %q is not rendered: %q", label, v.Texts())
	}
	return r
}

// primitivesIntersect reports whether two boxes share any area.
func primitivesIntersect(a, b ui.Rect) bool {
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

// primitivesContains reports whether outer fully covers inner.
func primitivesContains(outer, inner ui.Rect) bool {
	return inner.X >= outer.X-0.5 && inner.Y >= outer.Y-0.5 &&
		inner.X+inner.W <= outer.X+outer.W+0.5 && inner.Y+inner.H <= outer.Y+outer.H+0.5
}

// TestUIPrimitivesLongText mounts every primitive at the narrowest and the
// widest baseline width in zh, en and ja with long slash-bearing
// identifiers, and checks real geometry: nothing leaves the window, no two
// texts collide, the row's inline action is not covered by the row body, an
// inline action fires on its own, the keyboard reaches the input, and a
// disabled row or action fires nothing.
func TestUIPrimitivesLongText(t *testing.T) {
	for _, lang := range baselineLanguages {
		for _, width := range []int{360, 1180} {
			t.Run(fmt.Sprintf("%s-%d", lang, width), func(t *testing.T) {
				text := primitivesTexts[lang]
				size := baselineSize{name: "probe", w: width, h: 550}
				h := &primitivesHarness{}
				v := ui.NewTester(h.view(text, rowState{Selected: true, Failed: true}, false), width, 550)

				// Zero clipping, and zero collision between texts. A control
				// that merely contains its own text is containment, not a
				// collision, so those pairs are skipped.
				type placed struct {
					label string
					rect  ui.Rect
				}
				var seen []placed
				for _, label := range v.Texts() {
					r, ok := v.Find(label)
					if !ok || r.W <= 0 || r.H <= 0 {
						continue
					}
					dupe := false
					for _, p := range seen {
						if p.label == label && p.rect == r {
							dupe = true
							break
						}
					}
					if !dupe {
						seen = append(seen, placed{label: label, rect: r})
					}
				}
				for i := range seen {
					for j := i + 1; j < len(seen); j++ {
						a, b := seen[i], seen[j]
						if !primitivesIntersect(a.rect, b.rect) {
							continue
						}
						if primitivesContains(a.rect, b.rect) || primitivesContains(b.rect, a.rect) {
							continue
						}
						t.Fatalf("%s %d: %q at %+v collides with %q at %+v", lang, width, a.label, a.rect, b.label, b.rect)
					}
				}
				baselineNoOverflow(t, v, size)

				// The row's inline action is a control of its own, never
				// covered by the row body.
				action, ok := v.AccessByRole(ui.RoleButton, text.rowAction)
				if !ok {
					t.Fatalf("%s %d: row action is not a button: %+v", lang, width, v.AccessAll())
				}
				head := primitivesRectOf(t, v, text.rowHead)
				rest := primitivesRectOf(t, v, text.rowRest)
				if primitivesIntersect(action.Bounds, head) || primitivesIntersect(action.Bounds, rest) {
					t.Fatalf("%s %d: row action %+v is covered by the row body (head %+v, rest %+v)", lang, width, action.Bounds, head, rest)
				}

				// A row without onClick keeps its actions: the content
				// stretches and never covers or pushes out the action.
				inertAction, ok := v.AccessByRole(ui.RoleButton, text.inertAction)
				if !ok {
					t.Fatalf("%s %d: inert row lost its action button: %+v", lang, width, v.AccessAll())
				}
				inertHead := primitivesRectOf(t, v, text.inertHead)
				inertRest := primitivesRectOf(t, v, text.inertRest)
				if primitivesIntersect(inertAction.Bounds, inertHead) || primitivesIntersect(inertAction.Bounds, inertRest) {
					t.Fatalf("%s %d: inert row action %+v is covered by the row content (head %+v, rest %+v)", lang, width, inertAction.Bounds, inertHead, inertRest)
				}
				if inertAction.Bounds.X+inertAction.Bounds.W > float32(width)+0.5 {
					t.Fatalf("%s %d: inert row action %+v left the %d window", lang, width, inertAction.Bounds, width)
				}

				// A labelled field answers to its label, so several fields
				// on one page stay distinguishable to a screen reader.
				field, ok := v.AccessByRole(ui.RoleTextField, text.formLabel)
				if !ok {
					t.Fatalf("%s %d: labelled input lost its accessible name: %+v", lang, width, v.AccessAll())
				}
				// The form control keeps a usable hit area at the narrow
				// width instead of a narrow fixed column.
				if field.Bounds.W < layoutControlMin {
					t.Fatalf("%s %d: input hit area %v is narrower than %v", lang, width, field.Bounds, layoutControlMin)
				}
				formLabel := primitivesRectOf(t, v, text.formLabel)
				if primitivesIntersect(formLabel, field.Bounds) {
					t.Fatalf("%s %d: form label %+v overlaps its control %+v", lang, width, formLabel, field.Bounds)
				}

				// An unlabelled row mounts no blank label column: it leaves
				// no empty text node, and its control takes the whole row.
				for _, label := range v.Texts() {
					if label == "" {
						t.Fatalf("%s %d: an empty text node is rendered: %q", lang, width, v.Texts())
					}
				}
				bare, ok := v.AccessByRole(ui.RoleTextField, "")
				if !ok {
					t.Fatalf("%s %d: unlabelled row lost its input: %+v", lang, width, v.AccessAll())
				}
				if bare.Bounds.W < field.Bounds.W {
					t.Fatalf("%s %d: unlabelled control %+v is narrower than the labelled one %+v", lang, width, bare.Bounds, field.Bounds)
				}

				// The data row keeps its label and value on one line.
				dataLabel := primitivesRectOf(t, v, text.dataLabel)
				dataValue := primitivesRectOf(t, v, text.dataValue)
				if primitivesIntersect(dataLabel, dataValue) {
					t.Fatalf("%s %d: data label %+v overlaps its value %+v", lang, width, dataLabel, dataValue)
				}

				// Keyboard reaches the input.
				reached := false
				for taps := 0; taps < 20 && !reached; taps++ {
					v.Key(0, ui.KeyTab)
					for _, a := range v.AccessAll() {
						if a.Role == ui.RoleTextField && a.Focused {
							reached = true
						}
					}
				}
				if !reached {
					t.Fatalf("%s %d: Tab never reached the input: %+v", lang, width, v.AccessAll())
				}

				// The row body fires the row and nothing else.
				var body ui.AccessInfo
				found := false
				for _, a := range v.AccessAll() {
					if a.Role == ui.RoleButton && strings.HasPrefix(a.Name, text.rowHead) {
						body, found = a, true
					}
				}
				if !found {
					t.Fatalf("%s %d: row body is not a button: %+v", lang, width, v.AccessAll())
				}
				v.ClickAt(body.Bounds.X+body.Bounds.W/2, body.Bounds.Y+body.Bounds.H/2)
				v.Frame()
				if h.rowClicks != 1 || h.actionClicks != 0 {
					t.Fatalf("%s %d: row body click gave row=%d action=%d, want 1/0", lang, width, h.rowClicks, h.actionClicks)
				}

				// The inline action fires itself and never the row.
				v.ClickAt(action.Bounds.X+action.Bounds.W/2, action.Bounds.Y+action.Bounds.H/2)
				v.Frame()
				if h.actionClicks != 1 || h.rowClicks != 1 {
					t.Fatalf("%s %d: inline action click gave row=%d action=%d, want 1/1", lang, width, h.rowClicks, h.actionClicks)
				}

				// A disabled row takes no input at all: neither the body nor
				// the inline action fires, by pointer or by keyboard.
				off := &primitivesHarness{}
				dv := ui.NewTester(off.view(text, rowState{Disabled: true}, false), width, 550)
				// The row body mounts no click target at all, so a disabled
				// row never shows a pointer cursor or a focus ring over its
				// content.
				for _, a := range dv.AccessAll() {
					if a.Role != ui.RoleButton {
						continue
					}
					if strings.HasPrefix(a.Name, text.rowHead) || strings.HasPrefix(a.Name, text.rowRest) {
						t.Fatalf("%s %d: disabled row mounted a click target %q: %+v", lang, width, a.Name, a)
					}
				}
				offAction, ok := dv.AccessByRole(ui.RoleButton, text.rowAction)
				if !ok {
					t.Fatalf("%s %d: disabled row lost its action button: %+v", lang, width, dv.AccessAll())
				}
				if !offAction.Disabled || offAction.Focusable {
					t.Fatalf("%s %d: disabled row action is still live: %+v", lang, width, offAction)
				}
				dv.ClickAt(offAction.Bounds.X+offAction.Bounds.W/2, offAction.Bounds.Y+offAction.Bounds.H/2)
				dv.Frame()
				for taps := 0; taps < 20; taps++ {
					dv.Key(0, ui.KeyTab)
					dv.Key(0, ui.KeyEnter)
				}
				if off.rowClicks != 0 || off.actionClicks != 0 {
					t.Fatalf("%s %d: disabled row fired row=%d action=%d", lang, width, off.rowClicks, off.actionClicks)
				}

				// A disabled header action fires zero callbacks, by pointer
				// and by keyboard.
				hv := &primitivesHarness{}
				header := ui.NewTester(hv.view(text, rowState{}, true), width, 550)
				if err := header.Click(text.headerAction); err != nil {
					t.Fatalf("%s %d: click disabled header action: %v", lang, width, err)
				}
				for taps := 0; taps < 20; taps++ {
					header.Key(0, ui.KeyTab)
					header.Key(0, ui.KeyEnter)
				}
				if hv.headerClicks != 0 {
					t.Fatalf("%s %d: disabled header action fired %d times", lang, width, hv.headerClicks)
				}
			})
		}
	}
}

// TestCfgFieldKeepsAccessibleLabel checks the settings field that every
// configuration page renders through: the visible label sits in the form
// row, and the input itself still answers to that label so several fields
// on one page stay distinguishable. An unlabelled field mounts no label
// column, so it leaves no empty text node behind.
func TestCfgFieldKeepsAccessibleLabel(t *testing.T) {
	m := NewModel(&fakeClient{})
	value := "alice"
	v := ui.NewTester(func(c *ui.Context) {
		ui.Column(c).Padding(20).Gap(10).Children(func() {
			m.cfgField(c, "test.field", "Repository scope", &value, "owner/repo", nil)
			m.cfgField(c, "test.bare", "", &value, "owner/repo", nil)
		})
	}, 900, 300)

	if _, ok := v.AccessByRole(ui.RoleTextField, "Repository scope"); !ok {
		t.Fatalf("labelled cfgField lost its accessible name: %+v", v.AccessAll())
	}
	if _, ok := v.AccessByRole(ui.RoleTextField, ""); !ok {
		t.Fatalf("unlabelled cfgField lost its input: %+v", v.AccessAll())
	}
	for _, label := range v.Texts() {
		if label == "" {
			t.Fatalf("unlabelled cfgField rendered an empty text node: %q", v.Texts())
		}
	}
}

// TestAttemptPublicationVisibleMatchesRenderedLines checks the predicate a
// list row uses to decide whether the publication block has any content. A
// deferred publication carries only a structured reason and no warnings, so
// the predicate has to see it, or a queue row with no title and no meta
// silently drops the "held back" line and its reason.
func TestAttemptPublicationVisibleMatchesRenderedLines(t *testing.T) {
	deferred := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: engine.PublicationDeferred, Reason: string(policy.ReasonScanUnverified)},
	}
	reasonOnly := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: "unknown-status", Reason: engine.ReasonShutdown},
	}
	empty := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: "unknown-status"},
	}
	for name, tc := range map[string]struct {
		attempt engine.AttemptView
		want    bool
	}{
		"deferred with a reason":        {attempt: deferred, want: true},
		"reason without a known status": {attempt: reasonOnly, want: true},
		"nothing to render":             {attempt: empty, want: false},
	} {
		if got := attemptPublicationVisible(tc.attempt); got != tc.want {
			t.Fatalf("%s: attemptPublicationVisible = %t, want %t", name, got, tc.want)
		}
	}

	// The predicate must agree with what the block actually renders.
	m := &Model{status: api.Status{Language: "en"}}
	for name, attempt := range map[string]engine.AttemptView{
		"deferred": deferred,
		"reason":   reasonOnly,
		"empty":    empty,
	} {
		v := ui.NewTester(func(c *ui.Context) { m.attemptPublication(c, attempt) }, 600, 200)
		rendered := len(v.Texts()) > 0
		if rendered != attemptPublicationVisible(attempt) {
			t.Fatalf("%s: block rendered %d lines but the predicate says %t: %q", name, len(v.Texts()), attemptPublicationVisible(attempt), v.Texts())
		}
	}
}

// TestQueueRowShowsDeferredPublicationWithoutExtraLines checks the visible
// outcome of that predicate: a deferred run record with no title and no meta
// still shows the deferred line and its reason.
//
// The row builds its meta line from the attempt timestamps, so the fixture
// zeroes them. With a timestamp left in place the row has extra lines
// anyway and mounts the publication block whatever the predicate answers,
// which hides the defect this test exists for.
func TestQueueRowShowsDeferredPublicationWithoutExtraLines(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	m.SetWindowVisible(true)
	attempt := testAttempt("run-deferred", "o/r", 7, state.OutcomeSucceeded)
	attempt.Trigger = policy.TriggerWatch
	attempt.StartedAt, attempt.FinishedAt = time.Time{}, time.Time{}
	attempt.Publish = &state.Publication{Status: engine.PublicationDeferred, Reason: string(policy.ReasonScanUnverified)}

	// Guard the scenario itself: with no title, no meta and no error, the
	// publication block is the only thing that can make the row mount extra
	// lines, so the row below fails whenever the predicate misses it.
	if meta := attemptDurationText(attempt, time.Now()); meta != "" {
		t.Fatalf("fixture still yields a meta line %q", meta)
	}
	if attemptError(attempt) {
		t.Fatalf("fixture is an error record, which mounts extra lines anyway")
	}

	v := ui.NewTester(func(c *ui.Context) {
		m.queueAttempt(c, attempt, "", false, false)
	}, 640, 300)
	if !v.HasText(m.Text("autoPostDeferred")) {
		t.Fatalf("queue row dropped the deferred publication: %q", v.Texts())
	}
	if want := m.publicationReasonText(attempt.Publish.Reason); want == "" || !v.HasText(want) {
		t.Fatalf("queue row dropped the deferred reason %q: %q", want, v.Texts())
	}
}
