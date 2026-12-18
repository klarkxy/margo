package tray

import (
	"context"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
)

func TestUIInboxShots(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	save := func(m *Model, name string, w, h int) {
		t.Helper()
		if _, err := m.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = ui.Render(m.View, w, h, 1)
		time.Sleep(90 * time.Millisecond)
		img := ui.Render(m.View, w, h, 1)
		file, err := os.Create(filepath.Join(dir, name+".png"))
		if err != nil {
			t.Fatal(err)
		}
		if err := png.Encode(file, img); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}

	mixed, mixedClient, _ := uiInboxMixedModel(t)
	mixedClient.status.Language = "zh"
	mixed.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	mixed.Select("klarkxy/margo", 7)
	save(mixed, "inbox-mixed-1180", 1180, 760)
	save(mixed, "inbox-mixed-480", 480, 750)
	save(mixed, "inbox-mixed-360", 360, 550)

	list, listClient, _, _ := uiInboxListModel(t)
	listClient.status.Language = "zh"
	list.WindowControls = &WindowControls{Close: func() {}, Minimize: func() {}, ToggleMaximize: func() {}}
	list.SetWBMode(wbModePRs)
	save(list, "pulls-list-1180", 1180, 760)
	save(list, "pulls-list-360", 360, 550)
	list.searchQuery, list.filterTab = "team", pendingPRFilter
	save(list, "pulls-filtered-1180", 1180, 760)
	save(list, "pulls-filtered-360", 360, 550)
}
