package tray

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

// publicationTiming renders whether an automatic publication will retry, when
// that happens and what the user can do next. The reason line above it already
// carries the redacted cause.
func (m *Model) publicationTiming(c *ui.Context, attempt engine.AttemptView) {
	pub := attempt.Publish
	if pub == nil {
		return
	}
	pal := pal(c)
	switch pub.Status {
	case engine.PublicationDeferred:
		if pub.RetryAt.IsZero() {
			ui.Text(c, m.Text("autoPostRetryPending")).FontSize(12).TextColor(pal.TextMuted)
		} else {
			ui.Text(c, fmt.Sprintf(m.Text("autoPostRetryAt"), pub.RetryAt.Local().Format("01-02 15:04"))).
				FontSize(12).TextColor(pal.TextMuted)
		}
		ui.Text(c, m.Text("autoPostNextOptional")).FontSize(12).TextColor(pal.TextMuted)
	case "failed":
		ui.Text(c, m.Text("autoPostNoRetry")).FontSize(12).TextColor(pal.TextMuted)
		ui.Text(c, m.Text("autoPostNextManual")).FontSize(12).TextColor(pal.TextMuted)
	}
}
