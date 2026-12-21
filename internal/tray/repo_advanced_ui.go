package tray

import (
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
)

func (m *Model) repoDurationError(c *ui.Context, key, raw string) {
	if raw = strings.TrimSpace(raw); raw != "" {
		if d, err := time.ParseDuration(raw); err != nil || d < 0 {
			ui.Text(c, m.Text("repoAdvancedDuration")).FillWidth().FontSize(12).TextColor(pal(c).Danger)
			return
		}
	}
	m.configFieldError(c, key)
}
