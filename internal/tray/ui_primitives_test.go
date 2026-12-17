package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
)

// Long identifiers with slashes, the shapes that break a fixed two-column
// layout first.
const (
	primitivesRepo    = "organization-name/very-long-repository-name#12345"
	primitivesModel   = "provider/team/model-v1"
	primitivesPath    = "internal/tray/ui_layout.go:1234"
	primitivesHeading = "organization-name/very-long-repository-name"
)

// primitivesLabels are the label, control and action strings of the
// primitive harness in the three UI languages.
var primitivesLabels = map[string]struct{ label, action, value string }{
	"zh": {label: "仓库范围与自动发现", action: "用当前配置重新运行一次", value: "公司内部推理网关/生产环境/备用区域"},
	"en": {label: "Repository scope and discovery", action: "Rerun with the current configuration", value: "company-internal-inference-gateway/production/secondary-region"},
	"ja": {label: "リポジトリ範囲と自動検出", action: "現在の設定でもう一度実行", value: "社内推論ゲートウェイ/本番環境/予備リージョン"},
}

// primitivesHarness renders one of every primitive with long text, and
// reports how many times the row and the disabled action fired.
type primitivesHarness struct {
	clicks   int
	disabled int
}

func (h *primitivesHarness) view(lang string, disabled bool) func(*ui.Context) {
	text := primitivesLabels[lang]
	return func(c *ui.Context) {
		ui.Column(c).FillWidth().Padding(12).Gap(12).Children(func() {
			uiPageHeader(c, primitivesHeading, "12", func() {
				if uiButtonSmall(c, text.action, btnSecondary).Disabled(disabled).Clicked() {
					h.disabled++
				}
			})
			uiGroup(c, text.label, true, func() {
				uiFormRow(c, text.label, func() {
					value := text.value
					uiField(c, "", &value, primitivesModel)
				})
				uiDataRow(c, text.label, primitivesRepo, primitivesPath)
			})
			uiListRow(c, "primitives:row", rowState{Selected: true, Failed: true}, func() { h.clicks++ }, func() {
				ui.Text(c, primitivesRepo).FontSize(layoutMetaSize).Bold().TextColor(pal(c).Accent).MaxLines(1).Ellipsis("...")
			}, func() {
				ui.Text(c, text.value).FontSize(layoutBodySize).MaxLines(layoutTitleLines).Ellipsis("...")
			}, func() {
				if uiButtonSmall(c, text.action, btnQuiet).Clicked() {
					h.clicks++
				}
			})
		})
	}
}

// TestUIPrimitivesLongText mounts every primitive at the narrowest and the
// widest baseline width in zh, en and ja with long slash-bearing
// identifiers, and checks that nothing overlaps, nothing leaves the window,
// the keyboard reaches the controls and a disabled action never fires.
func TestUIPrimitivesLongText(t *testing.T) {
	for _, lang := range baselineLanguages {
		for _, width := range []int{360, 1180} {
			t.Run(fmt.Sprintf("%s-%d", lang, width), func(t *testing.T) {
				text := primitivesLabels[lang]
				h := &primitivesHarness{}
				v := ui.NewTester(h.view(lang, false), width, 550)

				// Zero overlap between rendered labels. Texts() can report
				// the same node twice, so compare distinct label and rect
				// pairs only.
				type placed struct {
					label string
					rect  ui.Rect
				}
				var placedLabels []placed
				for _, label := range v.Texts() {
					r, ok := v.Find(label)
					if !ok || r.W <= 0 || r.H <= 0 {
						continue
					}
					dupe := false
					for _, p := range placedLabels {
						if p.label == label && p.rect == r {
							dupe = true
							break
						}
					}
					if !dupe {
						placedLabels = append(placedLabels, placed{label: label, rect: r})
					}
				}
				for i := range placedLabels {
					for j := i + 1; j < len(placedLabels); j++ {
						a, b := placedLabels[i], placedLabels[j]
						if a.rect.X < b.rect.X+b.rect.W && b.rect.X < a.rect.X+a.rect.W &&
							a.rect.Y < b.rect.Y+b.rect.H && b.rect.Y < a.rect.Y+a.rect.H {
							t.Fatalf("%s %d: %q at %+v overlaps %q at %+v", lang, width, a.label, a.rect, b.label, b.rect)
						}
					}
				}

				// Zero clipping: no label leaves the window.
				baselineNoOverflow(t, v, baselineSize{name: "probe", w: width, h: 550})

				// The form control keeps a usable hit area at the narrow
				// width instead of a narrow fixed column.
				field, ok := v.AccessByRole(ui.RoleTextField, "")
				if !ok {
					t.Fatalf("%s %d: form row lost its input: %q", lang, width, v.Texts())
				}
				if field.Bounds.W < layoutControlMin {
					t.Fatalf("%s %d: input hit area %v is narrower than %v", lang, width, field.Bounds, layoutControlMin)
				}

				// Keyboard reaches the input, and the row stays clickable.
				// The access tree reports the focused state, which is what
				// a keyboard user relies on.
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
				// The row body is the click target; its inline action is a
				// separate control that must not be swallowed by the row.
				// The body button is named after the text it contains, so
				// find it by prefix and never by the action label.
				var body ui.AccessInfo
				found := false
				for _, a := range v.AccessAll() {
					if a.Role == ui.RoleButton && strings.HasPrefix(a.Name, primitivesRepo) {
						body, found = a, true
					}
				}
				if !found {
					t.Fatalf("%s %d: row body is not a button: %q", lang, width, v.Texts())
				}
				v.ClickAt(body.Bounds.X+body.Bounds.W/2, body.Bounds.Y+body.Bounds.H/2)
				v.Frame()
				if h.clicks != 1 {
					t.Fatalf("%s %d: row body clicks = %d, want 1", lang, width, h.clicks)
				}

				// A disabled action fires zero callbacks, by pointer and by
				// keyboard.
				off := &primitivesHarness{}
				dv := ui.NewTester(off.view(lang, true), width, 550)
				if err := dv.Click(text.action); err != nil {
					t.Fatalf("%s %d: click disabled action: %v", lang, width, err)
				}
				for taps := 0; taps < 20; taps++ {
					dv.Key(0, ui.KeyTab)
					dv.Key(0, ui.KeyEnter)
				}
				if off.disabled != 0 {
					t.Fatalf("%s %d: disabled action fired %d times", lang, width, off.disabled)
				}
			})
		}
	}
}
