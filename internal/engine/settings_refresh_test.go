package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// A push review runs its directions before asking for the current reply
// evidence. An unrelated settings edit in that interval must not discard
// the work, and an actual authorization change must stay terminal.
func TestPushRefreshDuringSettingsEdit(t *testing.T) {
	for _, tc := range []string{"tuning", "scope", "protocol", "followup", "identity", "new policy", "account"} {
		t.Run(tc, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				// setupRecheckInbox installs its config directly. Mark that
				// initial load complete, as it is before real dispatch.
				e.haveConfig = true
				e.executor = targetExecutor{h.exec}
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			a := h.awaitStarted()
			if a.RefreshPending == nil || a.Head != "next" {
				t.Fatal("missing pending callback")
			}
			scan(10)
			actor(func() {
				original := e.cfg
				current := original
				e.loadActive = nil
				e.loadConfig = func() (store.Config, error) { return current, nil }
				ra := e.prs[k].running
				version := ra.version
				// Non-tuning changes must invalidate the attempt even if
				// followed by a harmless edit or a revert.
				switch tc {
				case "scope":
					current.Watch.IncludeForks = !current.Watch.IncludeForks
				case "account":
					current.GitHub.User = "other"
				case "protocol":
					current.Models = map[string]store.ModelSettings{"demo/model": {Protocol: "openai-chat"}}
				case "followup":
					off := false
					current.Watch.FollowUp = &off
				case "identity":
					e.scopeRevision++
				case "new policy":
					current.Routes = []store.RouteConfig{{Name: "skip", Action: store.RouteActionSkip}}
				}
				e.reloadConfig()
				current = original
				current.Concurrency++
				e.reloadConfig()
				current.Models = map[string]store.ModelSettings{"demo/model": {MaxConcurrency: 3, Effort: "low"}}
				e.reloadConfig()
				current.Models = map[string]store.ModelSettings{"demo/model": {MaxConcurrency: 6, Effort: "medium"}}
				current.WorkerConcurrency = 9
				e.reloadConfig()
				if ra.version != version || ra.version.scope == e.scopeRevision {
					t.Error("changed the original PR observation fence")
				}
				if tc == "tuning" && !e.pendingRefreshCurrent(e.prs[k], ra) {
					t.Errorf("refresh gate: initial=%d pending=%d current=%d monitoring=%t", version.scope, ra.pendingScope, e.scopeRevision, e.monitorsReplies(k.FullName()))
				}
			})
			pending, err := a.RefreshPending(t.Context())
			if tc != "tuning" {
				h.finishAndWait(a.ID, ExecResult{Err: context.Canceled})
				if !errors.Is(err, context.Canceled) || len(pending) != 0 {
					t.Fatal("obsolete attempt read fresh evidence")
				}
				return
			}
			if err != nil || len(pending) != 1 || pending[0].Head != "next" {
				h.finishAndWait(a.ID, ExecResult{Err: context.Canceled})
				t.Fatalf("model tuning interrupted active review: pending=%d err=%v", len(pending), err)
			}
			d := draftFor("o", "r", 7, "next")
			d.Rechecks = []finding.Recheck{{ID: "f2", Status: finding.RecheckOpen}}
			finished := h.finishAndWait(a.ID, ExecResult{Draft: d, RecheckInput: pending})
			if finished.Outcome != state.OutcomeSucceeded || finished.DraftID == "" {
				t.Fatalf("did not finish original review: %s %s", finished.Outcome, finished.Error)
			}
			assertSingleFinishedEvent(t, h.store, a.ID)
		})
	}
}

func TestSamePendingReviewPolicyEdgeCases(t *testing.T) {
	// Adding a tuning-only full-name entry that shadows a bare model protocol override
	// changes effective protocol and must NOT be treated as pure tuning.
	base := store.DefaultConfig()
	base.Models = map[string]store.ModelSettings{
		"model": {Protocol: "openai-chat"},
	}
	shadowed := base
	shadowed.Models = map[string]store.ModelSettings{
		"model":      {Protocol: "openai-chat"},
		"demo/model": {MaxConcurrency: 3},
	}
	if samePendingReviewPolicy(base, shadowed) {
		t.Fatal("adding full-name model entry shadowing bare protocol should invalidate pending policy")
	}
	if samePendingReviewPolicy(shadowed, base) {
		t.Fatal("removing full-name model entry shadowing bare protocol should invalidate pending policy")
	}

	// Empty omitempty slices (e.g. generated_globs: []) vs nil have identical semantics.
	withEmpty := store.DefaultConfig()
	withEmpty.GeneratedGlobs = []string{}
	withEmpty.Watch.Owners = []string{}
	withNil := store.DefaultConfig()
	withNil.Concurrency = withEmpty.Concurrency + 1
	if !samePendingReviewPolicy(withEmpty, withNil) {
		t.Fatal("empty omitempty slice vs nil should be treated as equivalent policy")
	}

	// Watch.Authors distinguishes []string{} from nil and must NOT be equated.
	authorsEmpty := store.DefaultConfig()
	authorsEmpty.Watch.Authors = []string{}
	authorsNil := store.DefaultConfig()
	authorsNil.Watch.Authors = nil
	if samePendingReviewPolicy(authorsEmpty, authorsNil) {
		t.Fatal("empty Watch.Authors must stay distinct from nil")
	}
}

func TestPendingRefreshRevokedOnWatchExitOrGitHubChange(t *testing.T) {
	for _, mode := range []string{"watch_exit_reenter", "github_changed"} {
		t.Run(mode, func(t *testing.T) {
			h, _, actor, scan := setupRecheckInbox(t)
			e := h.engine
			k := state.NewPRKey("o", "r", 7)
			scan(0)
			actor(func() {
				e.haveConfig = true
				e.executor = targetExecutor{h.exec}
				pr := e.prs[k]
				pr.obs.HeadSHA = "next"
				pr.obs.HeadSeenAt = h.clock.Now().Add(-time.Hour)
				e.decideAndDispatch([]state.PRKey{k})
			})
			a := h.awaitStarted()
			if a.RefreshPending == nil {
				t.Fatal("missing pending callback")
			}
			scan(10)
			switch mode {
			case "watch_exit_reenter":
				actor(func() {
					// Repo temporarily leaves watch scope, inventory rebuilds, then re-enters.
					h.watcher.scopes[k.FullName()] = watchScopeUnwatched()
					e.rebuildInventory(false, false)
					delete(h.watcher.scopes, k.FullName())
					e.rebuildInventory(false, false)
				})
			case "github_changed":
				e.GitHubChanged()
				// Sync with actor after async e.send in GitHubChanged.
				actor(func() {})
			}
			pending, err := a.RefreshPending(t.Context())
			h.finishAndWait(a.ID, ExecResult{Err: context.Canceled})
			if !errors.Is(err, context.Canceled) || len(pending) != 0 {
				t.Fatalf("%s: expected canceled refresh, got pending=%d err=%v", mode, len(pending), err)
			}
		})
	}
}

func watchScopeUnwatched() policy.RepoScope {
	return policy.RepoScope{Watched: false}
}
