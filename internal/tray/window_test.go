package tray

import (
	"context"
	"fmt"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/store"
)

func TestWindowControlsRemainReachableAndSeparateFromQuit(t *testing.T) {
	for _, language := range []string{"zh", "en", "ja"} {
		for _, size := range [][2]int{{360, 450}, {480, 450}, {640, 450}, {800, 450}, {1000, 600}, {1180, 760}} {
			t.Run(fmt.Sprintf("%s/%dx%d", language, size[0], size[1]), func(t *testing.T) {
				m := NewModel(&fakeClient{status: api.Status{
					Language: language, Version: "0.1.0",
					Jobs: map[string]int{store.JobStatusError: 1},
				}})
				client := m.client.(*fakeClient)
				client.status.Watch.Hour, client.status.Watch.HourLimit = 12, 1000
				client.status.Watch.Day, client.status.Watch.DayLimit = 124, 10000
				if _, err := m.Refresh(context.Background()); err != nil {
					t.Fatal(err)
				}
				minimized, closed, quit, maximized := 0, 0, 0, false
				m.Quit = func() { quit++ }
				m.WindowControls = &WindowControls{
					Minimize:       func() { minimized++ },
					ToggleMaximize: func() { maximized = !maximized },
					Close:          func() { closed++ },
					IsMaximized:    func() bool { return maximized },
				}
				view := ui.NewTester(m.View, size[0], size[1])
				for _, label := range []string{"minimizeWindow", "maximizeWindow", "restoreWindow", "hideWindow"} {
					if err := view.Click(m.Text(label)); err != nil {
						t.Fatalf("%s: %v", label, err)
					}
				}
				if minimized != 1 || closed != 1 || quit != 0 || maximized {
					t.Fatalf("minimize=%d close=%d quit=%d maximized=%v", minimized, closed, quit, maximized)
				}
				if err := view.Click(m.Text("quitTray")); err != nil {
					t.Fatal(err)
				}
				if quit != 1 {
					t.Fatal("explicit quit no longer exits the tray")
				}
			})
		}
	}
}
