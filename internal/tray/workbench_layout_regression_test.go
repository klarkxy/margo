package tray

import (
	"fmt"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestCompactEmptyInboxAllPRsReturnsToList(t *testing.T) {
	pr := testPRView("o/r", 7)
	m := NewModel(&fakeClient{prs: []engine.PRView{pr}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The last attention item has cleared while its compact detail is open.
	m.openReview("o/r", 7)
	v := ui.NewTester(m.View, 650, 640)
	if !v.HasText(m.Text("inboxEmpty")) || !v.HasText(m.Text("backToList")) {
		t.Fatal("did not render the empty inbox detail")
	}
	if err := v.Click(m.Text("wbModePRs")); err != nil {
		t.Fatal(err)
	}
	if m.WBMode() != wbModePRs || m.compactDetail || !v.HasText(pr.Title) || v.HasText(m.Text("backToList")) {
		t.Fatalf("All PRs should reveal the list rather than a different detail")
	}
}

func TestJumpToPRDismissesManualReviewWithoutDroppingInput(t *testing.T) {
	first, target := testPRView("o/r", 5), testPRView("elsewhere/target", 7)
	m := NewModel(&fakeClient{prs: []engine.PRView{first, target}})
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	const input = "another/repo#89"
	m.enqueueAdvOpen, m.enqueuePR = true, input
	v := ui.NewTester(m.View, 650, 640)
	if !v.HasText(m.Text("qEnqueueBtn")) {
		t.Fatal("manual review panel not open")
	}
	m.JumpToPR("elsewhere/target", 7)
	v.Frame()
	visibleLabel(t, v, target.Title, 650, 640)
	if !v.HasText(m.Text("backToList")) || v.HasText(m.Text("qEnqueueBtn")) || m.enqueuePR != input {
		t.Fatal("PR jump did not dismiss the manual review panel and preserve its draft")
	}
}

func TestNarrowFindingKeepsLongPathAndActionWithinCard(t *testing.T) {
	const width, height = 390, 240
	m := NewModel(&fakeClient{})
	f := finding.Finding{ID: "long-path", Kind: finding.KindBug, Severity: "medium", Title: "Example finding",
		Path: strings.Repeat("long-directory-name/", 18) + "example.go", StartLine: 45, EndLine: 50}
	v := ui.NewTester(func(c *ui.Context) { m.findingCard(c, "", f, true, true) }, width, height)
	path := visibleLabel(t, v, fmt.Sprintf("%s:%d-%d", f.Path, f.StartLine, f.EndLine), width, height)
	action := visibleLabel(t, v, m.Text("keepBtn"), width, height)
	if path.X < 16 || action.X+action.W > width-16+0.5 || path.X+path.W > action.X+0.5 || action.Y >= path.Y+path.H {
		t.Fatalf("long path must truncate inside the header without moving the action: path=%+v action=%+v", path, action)
	}
}

func TestModelPoolControlsOnlyRenderOnPoolsTab(t *testing.T) {
	m, _ := phaseBFixture(t, store.DefaultConfig())
	m.navigate(navModels)
	v := ui.NewTester(m.View, 900, 650)
	label := "+ " + m.Text("poolAddToggle")
	if v.HasText(label) {
		t.Fatal("provider tab should not render the pool controls")
	}
	m.modelTab = modelsPools
	v.Frame()
	var count int
	for _, text := range v.Texts() {
		if text == label {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("pool add control appeared %d times, want one", count)
	}
}
