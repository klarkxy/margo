package tray

import (
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func TestButtonsInOneRowShareHeight(t *testing.T) {
	nothing := func() {}
	tt := openTester(t, func() {
		ui.Row().Style(s.Align(s.Start), s.Gap(sp2)).Children(func() {
			actionButton("secondary", nothing)
			primaryButton("primary", nothing)
			ghostButton("ghost", nothing)
			dangerButton("danger", nothing)
			dangerConfirmButton("confirm", nothing)
		})
	}, 600, 80, ui.TesterOptions{})
	want, ok := tt.Find("secondary")
	if !ok {
		t.Fatal("missing secondary action")
	}
	for _, label := range []string{"primary", "ghost", "danger", "confirm"} {
		if got, ok := tt.Find(label); !ok || got.H != want.H || got.Y != want.Y {
			t.Errorf("%s button is misaligned: %+v, want %+v", label, got, want)
		}
	}
}

func TestButtonsHaveFillBeforeHover(t *testing.T) {
	for _, dark := range []bool{false, true} {
		tt, done := newScopedTester(t, func() {
			ui.Row().Style(s.Padding(sp3), s.Gap(sp2), s.Background(s.Palette.Background)).Children(func() {
				actionButton("action", func() {})
				ghostButton("neutral", func() {})
				dangerButton("danger", func() {})
				plainIcon("close", "x", func() {})
			})
		}, 500, 64, ui.TesterOptions{Dark: dark})
		tt.MoveTo(ui.Point{X: 1, Y: 1})
		settleFrames(tt)
		img := tt.Image()
		for _, label := range []string{"action", "neutral", "danger", "close"} {
			button, ok := tt.AccessByRole(ui.RoleButton, label)
			if !ok {
				t.Fatalf("missing button %q", label)
			}
			// Sample inside the padding, clear of the border and label.
			r := button.Bounds
			y := int(r.Y + r.H/2)
			if img.At(int(r.X)+4, y) == img.At(2, y) {
				t.Errorf("dark=%t: %q blends into its background", dark, label)
			}
		}
		done()
	}
}
