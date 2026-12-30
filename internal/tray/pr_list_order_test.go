package tray

import (
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/policy"
)

func TestActivePRsGroupRunningAndReadyFirst(t *testing.T) {
	a := &App{snap: &Snapshot{Items: []PRItem{
		{Key: "ci", Kind: kindCI},
		{Key: "manual", Kind: kindQueued, Reason: string(policy.ReasonManualRequest)},
		{Key: "verify", Kind: kindQueued, Reason: string(policy.ReasonReady), Attention: attnVerify},
		{Key: "running", Kind: kindRunning},
		{Key: "ready", Kind: kindQueued, Reason: string(policy.ReasonReady)},
		{Key: "waiting", Kind: kindQueued},
		{Key: "running2", Kind: kindRunning},
		{Key: "done", Kind: kindDone},
	}}}
	check := func(want ...string) {
		t.Helper()
		var got []string
		for _, it := range a.visiblePRs() {
			got = append(got, it.Key)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("visible PRs = %v, want %v", got, want)
		}
	}
	a.prs.filter = prFilterActive
	check("running", "running2", "manual", "ready", "ci", "verify", "waiting")
	a.prs.scope = queueWaiting
	check("manual", "ready", "ci", "verify", "waiting")
	a.prs.scope, a.prs.filter = "", prFilterAll
	check("ci", "manual", "verify", "running", "ready", "waiting", "running2", "done")
}
