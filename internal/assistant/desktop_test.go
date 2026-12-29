package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func desktopCall(name, args string) []llm.Event {
	return []llm.Event{{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{ID: "tc-" + name, Name: name, Args: args}}}
}

func TestDesktopComposeProtectsDraftAndService(t *testing.T) {
	b := newFakeBackend()
	b.cfg.Routes = []store.RouteConfig{{Name: "team", Repos: []string{"acme/app"}, Timeout: "10m", Action: store.RouteActionReview}}
	local := cloneConfig(b.cfg)
	local.Language = "ja"
	local.Providers[0].BaseURL = "https://example.org/editor"
	local.Providers[0].APIKeyEnv = "EDITING_PRIVATE_KEY"
	stream := scriptedStream(
		desktopCall("update_settings", `{"concurrency":6}`),
		desktopCall("manage_rules", `{"replace_routes":[{"name":"team","repos":["acme/app"],"action":"review","timeout":"15m"}]}`),
		desktopCall("manage_repos", `{"upsert_repos":[{"name":"acme/app","auto_post":true}]}`),
		desktopCall("get_config", "{}"),
		desktopCall("manage_queue", `{"action":"pause_watch"}`),
	)
	focus := &Focus{Area: "review", PR: "acme/app#12", Head: "abc123"}
	dir := t.TempDir()
	s := NewService(Options{Backend: b, StateDir: dir, Stream: func(ctx context.Context, cfg store.Config, selection string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		if cfg.Providers[0].BaseURL == local.Providers[0].BaseURL || !strings.Contains(req.Messages[0].Parts[0].Text, "acme/app#12") || strings.Contains(req.System, "apply immediately") {
			t.Error("editor routing leaked or focus lost")
		}
		return stream(ctx, cfg, selection, req)
	}})
	r := ComposeRequest{Text: "adjust the review", Draft: &local, Revision: b.rev, Focus: focus}
	if _, err := s.Compose(r); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, s)
	if b.savedCount != 0 || b.paused || b.cfg.Concurrency == 6 || b.cfg.Routes[0].Timeout != "10m" || len(local.Repos) > 0 {
		t.Fatal("premature write")
	}
	p := snap.Proposal
	if p == nil || len(p.Changes) != 3 || !slices.Contains(p.Changes, FieldChange{Field: "routes[1].timeout", Before: "10m", After: "15m"}) {
		t.Fatalf("proposal %+v; %v", p, snap.Error)
	}
	if snap.Messages[0].Context == focus || !reflect.DeepEqual(snap.Messages[0].Context, focus) {
		t.Fatal("context not copied")
	}
	blocks := snap.Messages[1].Blocks
	if !blocks[0].Tool.Proposed || blocks[2].Tool.Confirm != nil || blocks[4].Tool.Suggestion == nil {
		t.Fatalf("tool outcomes: %+v", blocks)
	}
	if out := blocks[3].Tool.Output; !strings.Contains(out, `"concurrency":6`) || strings.Contains(out, "EDITING_PRIVATE_KEY") || strings.Contains(out, "example.org/editor") {
		t.Fatal("tool used saved settings or exposed provider editor data")
	}
	p.Changes[0].Field = "tampered"
	snap.Messages[0].Context.PR = "other"
	if s.Snapshot().Proposal.Changes[0].Field == "tampered" || s.Snapshot().Messages[0].Context.PR != focus.PR {
		t.Fatal("aliased snapshot")
	}
	if _, err := s.Compose(r); !errors.Is(err, ErrDecisionPending) {
		t.Fatalf("lost pending proposal: %v", err)
	}
	if _, err := s.SendMessage("legacy", ""); !errors.Is(err, ErrDecisionPending) {
		t.Fatal("legacy request replaced proposal")
	}
	restarted := NewService(Options{Backend: b, StateDir: dir})
	if restarted.Snapshot().Proposal != nil {
		t.Fatal("provisional config persisted")
	}
	d := ProposalDecision{ID: p.ID, Accept: true, Revision: b.rev, Draft: &local}
	local.Language = "zh"
	if _, err := s.ResolveProposal(d); !errors.Is(err, ErrProposalChanged) {
		t.Fatalf("overwrote edited draft: %v", err)
	}
	local.Language = "ja"
	b.rev = "rev-2"
	if _, err := s.ResolveProposal(d); !errors.Is(err, ErrProposalChanged) {
		t.Fatalf("stale revision: %v", err)
	}
	b.rev = "rev-1"
	got, err := s.ResolveProposal(d)
	if err != nil || got.Config == nil || got.Config.Language != "ja" || got.Config.Concurrency != 6 || got.Config.Routes[0].Timeout != "15m" || !got.Config.AnyAutoPostEnabled() || b.savedCount != 0 {
		t.Fatalf("wrong result %v %v", got, err)
	}
	if _, err := s.ResolveProposal(d); !errors.Is(err, ErrConfirmNotFound) {
		t.Fatal("proposal reused")
	}
}

func TestDesktopConfirmNeverRunsUnguidedFollowup(t *testing.T) {
	b := newFakeBackend()
	dir := t.TempDir()
	s := NewService(Options{Backend: b, StateDir: dir, Stream: scriptedStream(desktopCall("manage_draft", `{"action":"post","draft_id":"d1"}`))})
	if _, err := s.Compose(ComposeRequest{Text: "publish"}); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, s)
	id := snap.Messages[1].Blocks[0].Tool.Confirm.ID
	if len(b.postedIDs) != 0 {
		t.Fatal("published before approval")
	}
	s = NewService(Options{Backend: b, StateDir: dir, Stream: scriptedStream(desktopCall("update_settings", `{"concurrency":5}`))})
	if _, err := s.Confirm(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	if len(b.postedIDs) != 1 || b.savedCount != 0 || s.Active() {
		t.Fatal("wrong approval scope")
	}
}

func TestDesktopCanceledTurnCannotHandOffPartialEdits(t *testing.T) {
	b := newFakeBackend()
	started := make(chan struct{})
	first := true
	s := NewService(Options{Backend: b, StateDir: t.TempDir(), Stream: func(ctx context.Context, _ store.Config, selection string, _ llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		if first {
			first = false
			return scriptedStream(desktopCall("update_settings", `{"concurrency":7}`))(ctx, b.cfg, selection, llm.Request{})
		}
		return selection, func(yield func(llm.Event, error) bool) {
			close(started)
			<-ctx.Done()
		}, nil
	}})
	if _, err := s.Compose(ComposeRequest{Text: "prepare"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("second round never started")
	}
	s.Stop()
	if snap := waitIdle(t, s); snap.Proposal != nil || s.NeedsDecision() || b.savedCount != 0 {
		t.Fatal("partial changes escaped a canceled turn")
	}
}

func TestDesktopAllSettingsStayProvisional(t *testing.T) {
	for _, tc := range []struct{ name, payload string }{
		{"disable_all_auto_post", "{}"},
		{"manage_models", `{"delete_pool":"fast"}`},
		{"manage_rules", `{"replace_people":[{"login":"author","effort":"high"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFakeBackend()
			b.cfg.Watch.AutoPost = true
			s := NewService(Options{StateDir: t.TempDir(), Backend: b, Stream: scriptedStream(desktopCall(tc.name, tc.payload))})
			if _, err := s.Compose(ComposeRequest{Text: "prepare", Revision: "stale"}); !errors.Is(err, ErrProposalChanged) {
				t.Fatal(err)
			}
			if _, err := s.Compose(ComposeRequest{Text: "prepare"}); err != nil {
				t.Fatal(err)
			}
			snap := waitIdle(t, s)
			if snap.Proposal == nil || b.savedCount != 0 {
				out, _ := json.Marshal(snap)
				t.Fatal(string(out))
			}
			out, err := s.ResolveProposal(ProposalDecision{ID: snap.Proposal.ID})
			if err != nil || out.Config != nil || s.Snapshot().Proposal != nil || b.savedCount != 0 {
				t.Fatal("discard saved a change")
			}
		})
	}
}
