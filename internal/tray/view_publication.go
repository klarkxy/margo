package tray

import (
	"fmt"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/state"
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
	case "failed":
		ui.Text(c, m.Text("autoPostNoRetry")).FontSize(12).TextColor(pal.TextMuted)
	}
	if key := publicationNextStepKey(pub); key != "" {
		ui.Text(c, m.Text(key)).FontSize(12).TextColor(pal.TextMuted)
	}
}

// publicationNextStepKey names the next step for a publication record. While a
// manual publish holds the draft, waiting for its result is the only step; a
// deferred read hold still lets the user publish now.
func publicationNextStepKey(pub *state.Publication) string {
	if pub == nil {
		return ""
	}
	switch pub.Status {
	case engine.PublicationDeferred:
		if pub.Reason == engine.ReasonDraftBusy {
			return "autoPostNextWaitManual"
		}
		return "autoPostNextOptional"
	case "failed":
		// A failed write whose result is unknown must be reconciled before
		// anything is published again; the draft still carries the intent.
		if pub.Reconcile {
			return "autoPostNextReconcile"
		}
		return "autoPostNextManual"
	case "skipped":
		// A permission hold ends the publication; the draft needs access, not
		// another attempt.
		if pub.Reason == "github_read_permission" {
			return "autoPostNextPermission"
		}
	}
	return ""
}
