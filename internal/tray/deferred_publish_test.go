package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDeferredPublicationOrigin(t *testing.T) {
	deferred := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: engine.PublicationDeferred, Reason: string(policy.ReasonScanUnverified)},
	}
	if got := draftOriginFor(deferred, store.DraftSummary{}); got != draftOriginDeferred {
		t.Fatalf("draftOriginFor = %v, want draftOriginDeferred", got)
	}
	if got := draftOriginTone(draftOriginDeferred); got != toneWarning {
		t.Fatalf("draftOriginTone = %v, want toneWarning", got)
	}
	// A terminal abandonment is a skipped publication and keeps the
	// not-posted origin.
	abandoned := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: "skipped", Reason: engine.ReasonHeadChanged},
	}
	if got := draftOriginFor(abandoned, store.DraftSummary{}); got != draftOriginNotPosted {
		t.Fatalf("abandoned draftOriginFor = %v, want draftOriginNotPosted", got)
	}
}

func TestPublicationReasonTextIsLocalized(t *testing.T) {
	codes := map[string]string{
		string(policy.ReasonScanUnverified): "reason_scan_unverified",
		string(policy.ReasonPaused):         "reason_paused",
		string(policy.ReasonDraftPR):        "reason_draft_pr",
		string(policy.ReasonClosed):         "reason_closed",
		engine.ReasonShutdown:               "pubReason_shutdown",
		engine.ReasonHeadChanged:            "pubReason_head_changed",
		engine.ReasonDraftHandled:           "pubReason_draft_handled",
		engine.ReasonDraftUnavailable:       "pubReason_draft_unavailable",
		engine.ReasonDraftIncomplete:        "pubReason_draft_incomplete",
		engine.ReasonAutoPostDisabled:       "pubReason_auto_post_disabled",
		engine.ReasonScopeChanged:           "pubReason_scope_changed",
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		if m.Text("autoPostDeferred") == "" {
			t.Fatalf("%s: missing deferred label", lang)
		}
		for code, key := range codes {
			want := m.Text(key)
			if want == "" || m.publicationReasonText(code) != want {
				t.Fatalf("%s %s: publicationReasonText = %q, want %q", lang, code, m.publicationReasonText(code), want)
			}
		}
		if m.publicationReasonText("") != "" {
			t.Fatalf("%s: empty reason rendered %q", lang, m.publicationReasonText(""))
		}
		// A code unknown to both layers stays localized, never raw.
		if got := m.publicationReasonText("future_reason"); got != m.Text("serviceUnknownVersion") {
			t.Fatalf("%s: unknown reason = %q", lang, got)
		}
	}
}
