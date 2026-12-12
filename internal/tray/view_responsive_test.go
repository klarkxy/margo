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
	providers, found := view.Find(m.Text("cfgProvSec"))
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
	if _, found := view.Find(m.Text("cfgProvSec")); found {
		t.Fatal("narrow window should start with the provider list collapsed")
	}
	disclosure := visibleLabel(t, view, show, 900, 650)
	if button, ok := view.AccessByRole(ui.RoleButton, show); !ok || !button.Expandable || button.Expanded {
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
	if button, ok := view.AccessByRole(ui.RoleButton, hide); !ok || !button.Expandable || !button.Expanded {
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
	if _, found := view.Find(m.Text("cfgProvSec")); found {
		t.Fatal("closing the disclosure did not remove the provider pane")
	}
	if m.selectedProvider != "Test Gateway B" {
		t.Fatal("closing the disclosure lost the selection")
	}
}

func TestPublishPreviewActionsFitAtWideAndScaledCompactSizes(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.confirmation = &publishConfirmation{
		draftID: "draft", repo: "owner/repository", number: 17, headSHA: "123456789",
		kept: 2, total: 3, preview: strings.Repeat("Preview line that must scroll.\n", 150),
	}
	view := ui.NewTester(m.publishDialog, 1180, 760)
	cancelLabel := m.Text("cancel")
	confirmLabel := m.Text("confirmPublish") + " ->"
	wide := visibleLabel(t, view, confirmLabel, 1180, 760)
	visibleLabel(t, view, cancelLabel, 1180, 760)

	view.SetSize(650, 420)
	view.SetScale(1.5)
	compact := visibleLabel(t, view, confirmLabel, 650, 420)
	visibleLabel(t, view, cancelLabel, 650, 420)
	if compact.Y >= wide.Y {
		t.Fatalf("actions did not move into the shorter viewport: wide=%+v compact=%+v", wide, compact)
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
