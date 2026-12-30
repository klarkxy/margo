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
