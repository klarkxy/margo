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
	attempt := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: "deferred", Warnings: []string{"auto-post deferred: scan_unverified"}},
	}
	if got := draftOriginFor(attempt, store.DraftSummary{}); got != draftOriginDeferred {
		t.Fatalf("draftOriginFor = %v, want draftOriginDeferred", got)
	}
	if got := draftOriginTone(draftOriginDeferred); got != toneWarning {
		t.Fatalf("draftOriginTone = %v, want toneWarning", got)
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		m := &Model{status: api.Status{Language: lang}}
		if m.draftOriginLabel(draftOriginDeferred) == "" || m.Text("autoPostDeferred") == "" || m.Text("autoPostAbandoned") == "" {
			t.Fatalf("%s: missing deferred labels", lang)
		}
	}
	abandoned := engine.AttemptView{
		Trigger: policy.TriggerWatch,
		Publish: &state.Publication{Status: "abandoned", Warnings: []string{"auto-post abandoned: head changed"}},
	}
	if got := draftOriginFor(abandoned, store.DraftSummary{}); got != draftOriginNotPosted {
		t.Fatalf("abandoned draftOriginFor = %v, want draftOriginNotPosted", got)
	}
}
