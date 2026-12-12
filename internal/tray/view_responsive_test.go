package tray

import (
	"context"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestModelSettingsProviderPaneRespondsToWindowWidth(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "Test Gateway A", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://a.example"},
		{Name: "Test Gateway B", Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://b.example"},
	}
	m := NewModel(&fakeClient{cfg: cfg, hasCfg: true})
	m.SetActivePage(PageConfig)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	view := ui.NewTester(m.View, 1180, 760)
	providers, found := view.Find(m.Text("providerAddMainstream"))
	if !found {
		t.Fatal("wide window did not render the provider rail")
	}
	gateway, found := view.Find(m.Text("providerStepGateway"))
	if !found || gateway.X < providers.X+providers.W {
		t.Fatalf("wide editor should sit right of provider rail: provider=%+v gateway=%+v found=%t", providers, gateway, found)
	}
	if _, found := view.Find(m.Text("cfgProvShow")); found {
		t.Fatal("wide provider rail should not have a disclosure button")
	}

	view.SetSize(900, 650)
	show, hide := m.Text("cfgProvShow"), m.Text("cfgProvHide")
	if _, found := view.Find(m.Text("providerAddMainstream")); found {
		t.Fatal("narrow window should start with the provider list collapsed")
	}
	disclosure := visibleLabel(t, view, show, 900, 650)
	if button, ok := view.AccessByRole(ui.RoleDisclosure, show); !ok || button.Expanded {
		t.Fatalf("disclosure must announce its collapsed state: %+v", button)
	}
	editor := visibleLabel(t, view, m.Text("providerStepGateway"), 900, 650)
	if editor.Y <= disclosure.Y || editor.X >= gateway.X {
		t.Fatalf("narrow editor should move under the disclosure: disclosure=%+v editor=%+v", disclosure, editor)
	}

	// Reach the disclosure from the real settings page and open it with Enter.
	for taps := 0; taps < 30 && !view.Focused(show); taps++ {
		view.Key(0, ui.KeyTab)
	}
	if !view.Focused(show) {
		t.Fatal("tab order never reached the provider disclosure")
	}
	view.Key(0, ui.KeyEnter)
	if button, ok := view.AccessByRole(ui.RoleDisclosure, hide); !ok || !button.Expanded {
		t.Fatalf("disclosure must announce its expanded state: %+v", button)
	}
	if !view.Focused(hide) {
		t.Fatal("expanding the provider list lost focus")
	}
	view.Key(0, ui.KeyTab)
	if !view.Focused("Test Gateway A") {
		t.Fatal("the first tab after the disclosure should reach the first provider")
	}
	view.Key(0, ui.KeyTab)
	if !view.Focused("Test Gateway B") {
		t.Fatal("the second provider is not focusable")
	}
	view.Key(0, ui.KeyEnter)
	if m.selectedProvider != "Test Gateway B" {
		t.Fatalf("Enter did not select the focused provider: %q", m.selectedProvider)
	}
	if err := view.Click(hide); err != nil {
		t.Fatal(err)
	}
	if _, found := view.Find(m.Text("providerAddMainstream")); found {
		t.Fatal("closing the disclosure did not remove the provider pane")
	}
	if m.selectedProvider != "Test Gateway B" {
		t.Fatal("closing the disclosure lost the selection")
	}
}

func TestWideProviderCardKeepsLongNameAndDefaultBadgeInside(t *testing.T) {
	const width = 1180
	const height = 760
	name := strings.Repeat("company-gateway-", 15) + "primary"
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: name, Protocol: llm.ProtocolOpenAIResponses, BaseURL: "https://gateway.example"},
	}
	cfg.Model = llm.FormatModelSelection(name, "test-model")
	m := NewModel(&fakeClient{cfg: cfg, hasCfg: true})
	m.SetActivePage(PageConfig)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}

	view := ui.NewTester(m.View, width, height)
	card, found := view.AccessByRole(ui.RoleButton, name)
	if !found || card.Bounds.W <= 0 || card.Bounds.W > 220-24 {
		t.Fatalf("configured provider card exceeded the 220 DIP rail: %+v (found %t)", card.Bounds, found)
	}
	badge := visibleLabel(t, view, m.Text("providerDefaultTag"), width, height)
	dot := visibleLabel(t, view, "●", width, height)
	if badge.X <= dot.X+dot.W || badge.X+badge.W > card.Bounds.X+card.Bounds.W-10+0.5 ||
		badge.Y < card.Bounds.Y || badge.Y+badge.H > card.Bounds.Y+card.Bounds.H {
		t.Fatalf("default badge must fit in the provider card after the status dot: dot=%+v badge=%+v card=%+v", dot, badge, card.Bounds)
	}
}

func TestPublishPreviewActionsFitAtWideAndScaledCompactSizes(t *testing.T) {
	m := NewModel(&fakeClient{})
	preview := strings.Repeat("Preview line that must scroll.\n", 150)
	m.confirmation = &publishConfirmation{
		draftID: "draft", repo: "owner/repository", number: 17, headSHA: "123456789",
		kept: 2, total: 3, preview: preview,
	}
	view := ui.NewTester(m.publishDialog, 1180, 760)
	cancelLabel := m.Text("cancel")
	confirmLabel := m.Text("confirmPublish") + " ->"
	wide := visibleLabel(t, view, confirmLabel, 1180, 760)
	visibleLabel(t, view, cancelLabel, 1180, 760)

	view.SetSize(650, 420)
	view.SetScale(1.5)
	compact := visibleLabel(t, view, confirmLabel, 650, 420)
	cancel := visibleLabel(t, view, cancelLabel, 650, 420)
	if compact.Y >= wide.Y {
		t.Fatalf("actions did not move into the shorter viewport: wide=%+v compact=%+v", wide, compact)
	}
	before, found := view.Find(preview)
	if !found || before.Y+30 >= cancel.Y {
		t.Fatalf("compact dialog did not reserve space for the preview: %+v (found %t)", before, found)
	}
	view.Scroll(before.X+20, before.Y+20, 0, 150)
	after, found := view.Find(preview)
	if !found || after.Y >= before.Y {
		t.Fatalf("long preview did not scroll: before=%+v after=%+v (found %t)", before, after, found)
	}
	if got := visibleLabel(t, view, confirmLabel, 650, 420); got != compact {
		t.Fatalf("scrolling the preview moved the publish button: before=%+v after=%+v", compact, got)
	}
	if got := visibleLabel(t, view, cancelLabel, 650, 420); got != cancel {
		t.Fatalf("scrolling the preview moved the cancel button: before=%+v after=%+v", cancel, got)
	}

	for taps := 0; taps < 5 && !view.Focused(cancelLabel); taps++ {
		view.Key(0, ui.KeyTab)
	}
	if !view.Focused(cancelLabel) {
		t.Fatal("compact dialog's cancel button is not keyboard reachable")
	}
	view.Key(0, ui.KeyEnter)
	if m.publishState() != nil {
		t.Fatal("cancel action did not dismiss the compact publish dialog")
	}
}

func visibleLabel(t *testing.T, view *ui.Tester, label string, width, height float32) ui.Rect {
	t.Helper()
	r, ok := view.Find(label)
	if !ok || r.W <= 0 || r.H <= 0 || r.X < 0 || r.Y < 0 || r.X+r.W > width || r.Y+r.H > height {
		t.Fatalf("%q not within %gx%g window: %+v (found %t)", label, width, height, r, ok)
	}
	return r
}
