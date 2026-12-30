package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"os"
	"path/filepath"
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
	// A downgraded service reads only the original conversation fields.
	data, err := os.ReadFile(filepath.Join(dir, conversationFileName))
	if err != nil {
		t.Fatal(err)
	}
	var legacy persistedConversation
	if err := json.Unmarshal(data, &legacy); err != nil || legacy.Pending != nil {
		t.Fatalf("legacy service could resume desktop action: %v", err)
	}
	for _, m := range legacy.Messages {
		for _, block := range m.Blocks {
			if tb := block.Tool; tb != nil && (tb.Status == ToolStatusPendingConfirm || tb.Confirm != nil) {
				t.Fatal("downgrade left an actionable card")
			}
		}
	}
	s = NewService(Options{Backend: b, StateDir: dir, Stream: scriptedStream(desktopCall("update_settings", `{"concurrency":5}`))})
	if !s.NeedsDecision() || s.Snapshot().Messages[1].Blocks[0].Tool.Confirm.ID != id {
		t.Fatal("desktop confirmation was not restored")
	}
	if _, err := s.Confirm(t.Context(), id, true); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	if len(b.postedIDs) != 1 || b.savedCount != 0 || s.Active() {
		t.Fatal("wrong approval scope")
	}
}

type slowDiscardBackend struct {
	*fakeBackend
	started chan struct{}
}

func (b *slowDiscardBackend) PrepareDiscardDraft(ctx context.Context, id string) (*PreparedDiscard, error) {
	close(b.started)
	<-ctx.Done()
	return b.fakeBackend.PrepareDiscardDraft(ctx, id)
}

func TestDesktopStopDuringPreparation(t *testing.T) {
	b := &slowDiscardBackend{newFakeBackend(), make(chan struct{})}
	dir := t.TempDir()
	s := NewService(Options{Backend: b, StateDir: dir, Stream: scriptedStream(
		desktopCall("update_settings", `{"concurrency":7}`),
		desktopCall("manage_draft", `{"action":"discard","draft_id":"d1"}`),
	)})
	if _, err := s.Compose(ComposeRequest{Text: "prepare"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-b.started:
	case <-time.After(5 * time.Second):
		s.Stop()
		t.Fatal("preparation never started")
	}
	s.Stop()
	waitIdle(t, s)
	for _, svc := range []*Service{s, NewService(Options{StateDir: dir, Backend: b})} {
		tb := svc.Snapshot().Messages[1].Blocks[1].Tool
		if svc.NeedsDecision() || tb.Confirm != nil || tb.Status != ToolStatusRejected || !strings.Contains(tb.Output, "canceled") {
			t.Fatalf("stopped preparation left a decision: %+v", tb)
		}
	}
	if _, err := s.Compose(ComposeRequest{Text: "next"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	if len(b.discarded) != 0 || b.savedCount != 0 {
		t.Fatal("stopped turn changed state")
	}
}

func TestDesktopToolRoundLimit(t *testing.T) {
	b := newFakeBackend()
	rounds := make([][]llm.Event, maxToolRounds)
	for i := range rounds {
		rounds[i] = desktopCall("get_config", "{}")
	}
	rounds[0] = desktopCall("update_settings", `{"concurrency":7}`)
	rounds[maxToolRounds-1] = desktopCall("update_settings", `{"concurrency":6}`)
	s := NewService(Options{Backend: b, Stream: scriptedStream(rounds...)})
	if _, err := s.Compose(ComposeRequest{Text: "adjust"}); err != nil {
		t.Fatal(err)
	}
	snap := waitIdle(t, s)
	p := snap.Proposal
	if !strings.Contains(snap.Error, "incomplete") || snap.Messages[1].Error != snap.Error || p == nil || len(p.Changes) != 1 || p.Changes[0].After != "6" {
		t.Fatalf("expected incomplete turn with final net proposal, got %q, %+v", snap.Error, p)
	}
	out, err := s.ResolveProposal(ProposalDecision{ID: p.ID, Accept: true, Draft: &b.cfg, Revision: b.rev})
	if err != nil || out.Config == nil || out.Config.Concurrency != 6 || b.savedCount != 0 || s.NeedsDecision() {
		t.Fatalf("incorrect draft handoff: %+v, %v", out, err)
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

func TestDesktopPartialModelEdits(t *testing.T) {
	b := newFakeBackend()
	draft := cloneConfig(b.cfg)
	draft.Providers[0].Name = "gateway"
	draft.Model = "gateway/model"
	model := store.ModelSettings{Effort: "low", IdleTimeout: "5m", Protocol: "openai-chat", MaxConcurrency: 2, ContextWindow: 64000, MaxOutput: 4096}
	pool := store.PoolConfig{Models: []string{draft.Model}, Strategy: "round_robin", Overflow: true, Effort: "low", IdleTimeout: "2m"}
	draft.Models = map[string]store.ModelSettings{"gateway/model": model}
	draft.Pools["fast"] = pool
	s := toolSession{backend: b, plan: &draftPlan{input: draft, work: cloneConfig(draft)}}
	edit := func(args string) toolOutcome {
		t.Helper()
		out := s.toolManageModels(t.Context(), "m", "t", json.RawMessage(args))
		if out.IsError || b.savedCount != 0 {
			t.Fatalf("unexpected edit result: %s, saves %d", out.Output, b.savedCount)
		}
		return out
	}
	check := func() {
		t.Helper()
		if got := s.plan.work.Models["gateway/model"]; got != model {
			t.Fatalf("model = %+v, want %+v", got, model)
		}
		if got := s.plan.work.Pools; len(got) != 1 || !reflect.DeepEqual(got["fast"], pool) {
			t.Fatalf("pools = %+v, want fast = %+v", got, pool)
		}
	}
	edit(`{"upsert_model_settings":{"model":"gateway/model","effort":" high "},"upsert_pool":{"name":"@FAST","models":["gateway/model"],"effort":"high"}}`)
	model.Effort, pool.Effort = "high", "high"
	check()
	edit(`{"upsert_model_settings":{"model":"gateway/model","max_concurrency":0,"protocol":""},"upsert_pool":{"name":"fast","overflow":false,"idle_timeout":""}}`)
	model.MaxConcurrency, model.Protocol = 0, ""
	pool.Overflow, pool.IdleTimeout = false, ""
	check()
	out := edit(`{"upsert_model_settings":{"model":"gateway/model","context_window":1,"max_output":1},"upsert_pool":{"name":"fast","unknown":true}}`)
	if len(out.Changes) != 0 || !s.plan.changed() || len(s.plan.changes) != 6 {
		t.Fatalf("unexpected changes: %+v, proposal %+v", out.Changes, s.plan.changes)
	}
	for _, args := range []string{`{"upsert_pool":{"name":"new"}}`, `{"upsert_pool":{"name":"fast","models":[]}}`} {
		if out := s.toolManageModels(t.Context(), "m", "t", json.RawMessage(args)); !out.IsError {
			t.Fatalf("accepted %s", args)
		}
	}
	check()
}

func TestDesktopEmptyModelOverride(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "gateway", BaseURL: "https://gateway.example.com"}}
	cfg.Models = map[string]store.ModelSettings{"model": {Effort: "high"}, "gateway/model": {}}
	s := toolSession{plan: &draftPlan{input: cfg, work: cloneConfig(cfg)}}
	out := s.toolManageModels(t.Context(), "m", "t", json.RawMessage(`{"remove_model_settings":"gateway/model"}`))
	want := FieldChange{Field: "models.gateway/model", Before: "{}", After: "—"}
	if !s.plan.changed() || !slices.Equal(s.plan.changes, []FieldChange{want}) {
		t.Fatalf("missing removal: %s", out.Output)
	}
	out = s.toolManageModels(t.Context(), "m", "t", json.RawMessage(`{"upsert_model_settings":{"model":"gateway/model","max_concurrency":0}}`))
	if out.IsError || len(out.Changes) != 0 || !s.plan.changed() {
		t.Fatalf("redundant clear created an override: %s", out.Output)
	}
	out = s.toolManageModels(t.Context(), "m", "t", json.RawMessage(`{"upsert_model_settings":{"model":"gateway/model"}}`))
	want.Before, want.After = want.After, want.Before
	if !slices.Equal(out.Changes, []FieldChange{want}) || s.plan.changed() {
		t.Fatalf("missing restoration: %s", out.Output)
	}
}

func TestManageModelsInheritedSettings(t *testing.T) {
	b := newFakeBackend()
	b.cfg.Providers[0].Name = "gateway"
	b.cfg.Model, b.cfg.Pools = "gateway/model", nil
	bare := store.ModelSettings{Protocol: "anthropic", Effort: "high", IdleTimeout: "5m", MaxConcurrency: 2, ContextWindow: 64000, MaxOutput: 4096}
	b.cfg.Models = map[string]store.ModelSettings{"model": bare}
	s := toolSession{backend: b}
	edit := func(args string) toolOutcome {
		return s.toolManageModels(t.Context(), "m", "t", json.RawMessage(args))
	}

	// A qualified key cannot cancel a shared cap by setting it to zero.
	clear := `{"upsert_model_settings":{"model":"gateway/model","max_concurrency":0}}`
	out := edit(clear)
	if !out.IsError || !strings.Contains(out.Summary, "max_concurrency") || b.savedCount != 0 || len(b.cfg.Models) != 1 || b.cfg.Models["model"] != bare {
		t.Fatalf("ineffective clear: %s, models %+v", out.Output, b.cfg.Models)
	}

	out = edit(`{"upsert_model_settings":{"model":"gateway/model","max_concurrency":4}}`)
	want := store.ModelSettings{MaxConcurrency: 4}
	resolved := store.ResolveModelSettings(b.cfg, b.cfg.Model)
	if out.IsError || b.cfg.Models["model"] != bare || b.cfg.Models["gateway/model"] != want ||
		resolved.Protocol != bare.Protocol || resolved.Effort != bare.Effort || resolved.IdleTimeout != bare.IdleTimeout ||
		resolved.MaxConcurrency != 4 || resolved.ContextWindow != bare.ContextWindow || resolved.MaxOutput != bare.MaxOutput {
		t.Fatalf("qualified edit: %s, models %+v, resolved %+v", out.Output, b.cfg.Models, resolved)
	}
	if out := edit(clear); !out.IsError || b.savedCount != 1 || b.cfg.Models["gateway/model"] != want || b.cfg.Models["model"] != bare {
		t.Fatalf("cleared while fallback still active: %s, models %+v", out.Output, b.cfg.Models)
	}
	out = edit(`{"upsert_model_settings":{"model":"model","max_concurrency":0}}`)
	bare.MaxConcurrency = 0
	if out.IsError || b.cfg.Models["model"] != bare || b.cfg.Models["gateway/model"] != want {
		t.Fatalf("explicit bare edit: %s, models %+v", out.Output, b.cfg.Models)
	}
	want.MaxConcurrency = 0
	if out := edit(clear); out.IsError || b.cfg.Models["gateway/model"] != want || store.ModelConcurrency(b.cfg, b.cfg.Model) != 0 {
		t.Fatalf("qualified clear: %s, models %+v", out.Output, b.cfg.Models)
	}
}

func TestDesktopModelOverrideScope(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{
		{Name: "gateway", BaseURL: "https://gateway.example.com"},
		{Name: "vendor", BaseURL: "https://vendor.example.com"},
	}
	bare := store.ModelSettings{Protocol: "anthropic", Effort: "high", IdleTimeout: "5m", MaxConcurrency: 2}
	cfg.Models = map[string]store.ModelSettings{"model": bare, "vendor/x": bare}
	s := toolSession{plan: &draftPlan{input: cfg, work: cloneConfig(cfg)}}
	edit := func(args string) toolOutcome {
		return s.toolManageModels(t.Context(), "m", "t", json.RawMessage(args))
	}
	out := edit(`{"upsert_model_settings":{"model":"gateway/model","effort":"low","max_concurrency":0}}`)
	if !out.IsError || s.plan.changed() {
		t.Fatalf("partial edit escaped rejected clear: %s", out.Output)
	}
	out = edit(`{"upsert_model_settings":{"model":"gateway/model","effort":"low"}}`)
	want := store.ModelSettings{Effort: "low"}
	resolvedGW := store.ResolveModelSettings(s.plan.work, "gateway/model")
	if out.IsError || s.plan.work.Models["gateway/model"] != want || s.plan.work.Models["model"] != bare ||
		resolvedGW.Protocol != bare.Protocol || resolvedGW.Effort != "low" || resolvedGW.IdleTimeout != bare.IdleTimeout || resolvedGW.MaxConcurrency != 2 {
		t.Fatalf("explicit effort override: %s, models %+v, resolved %+v", out.Output, s.plan.work.Models, resolvedGW)
	}
	// A plain model ID belongs to the first provider; ResolveModelSettings keeps
	// vendor/model isolated from models["model"] both on edit and on clear.
	out = edit(`{"upsert_model_settings":{"model":"vendor/model","max_concurrency":4}}`)
	wantVendor := store.ModelSettings{MaxConcurrency: 4}
	afterVendor := store.ResolveModelSettings(s.plan.work, "vendor/model")
	if out.IsError || s.plan.work.Models["vendor/model"] != wantVendor || s.plan.work.Models["model"] != bare ||
		afterVendor.ModelSettings != wantVendor {
		t.Fatalf("second provider concurrency edit: %s, models %+v, resolved %+v", out.Output, s.plan.work.Models, afterVendor)
	}
	out = edit(`{"upsert_model_settings":{"model":"vendor/model","max_concurrency":0}}`)
	if out.IsError || store.ModelConcurrency(s.plan.work, "vendor/model") != 0 {
		t.Fatalf("second provider clear failed: %s, models %+v", out.Output, s.plan.work.Models)
	}
	out = edit(`{"upsert_model_settings":{"model":"gateway/vendor/x","max_concurrency":3}}`)
	wantGatewayVendor := store.ModelSettings{MaxConcurrency: 3}
	if out.IsError || s.plan.work.Models["vendor/x"] != bare || s.plan.work.Models["gateway/vendor/x"] != wantGatewayVendor ||
		store.ResolveModelSettings(s.plan.work, "gateway/vendor/x").ModelSettings != wantGatewayVendor {
		t.Fatalf("cross-provider edit: %s, models %+v", out.Output, s.plan.work.Models)
	}
	out = edit(`{"upsert_model_settings":{"model":"//vendor/x","max_concurrency":0}}`)
	if !out.IsError || !strings.Contains(out.Summary, "gateway/vendor/x") || s.plan.work.Models["vendor/x"] != bare {
		t.Errorf("wrong fallback for escaped model: %s", out.Output)
	}
	out = edit(`{"upsert_model_settings":{"model":"gateway/model","max_concurrency":0},"remove_model_settings":"model"}`)
	if out.IsError || s.plan.work.Models["gateway/model"] != want || store.ModelConcurrency(s.plan.work, "gateway/model") != 0 {
		t.Fatalf("explicit removal of fallback: %s, models %+v", out.Output, s.plan.work.Models)
	}
}

func TestDesktopUpsertPreservesExplicitFieldWhenRemovingSharedKey(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Providers = []store.ProviderConfig{{Name: "gateway", BaseURL: "https://gateway.example.com"}}
	cfg.Models = map[string]store.ModelSettings{"model": {Protocol: "anthropic", Effort: "high", MaxConcurrency: 2}}
	s := toolSession{plan: &draftPlan{input: cfg, work: cloneConfig(cfg)}}
	out := s.toolManageModels(t.Context(), "m", "t", json.RawMessage(`{"upsert_model_settings":{"model":"gateway/model","effort":"high"},"remove_model_settings":"model"}`))
	if out.IsError {
		t.Fatalf("unexpected error: %s", out.Output)
	}
	if _, exists := s.plan.work.Models["model"]; exists {
		t.Fatalf("shared key was not removed: %+v", s.plan.work.Models)
	}
	got := store.ResolveModelSettings(s.plan.work, "gateway/model")
	if got.ModelSettings != (store.ModelSettings{Effort: "high"}) {
		t.Fatalf("effective settings after move = %+v, want effort=high", got)
	}
}

func TestDesktopDuplicateRepoChanges(t *testing.T) {
	a := store.RepoConfig{Name: "acme/app", Timeout: "10m"}
	b := store.RepoConfig{Name: a.Name, Timeout: "30m"}
	c := store.RepoConfig{Name: a.Name, Timeout: "40m"}
	other := store.RepoConfig{Name: "acme/other"}
	for _, tc := range []struct {
		name          string
		before, after []store.RepoConfig
		field         string
		from, to      store.RepoConfig
	}{
		{"remove first", []store.RepoConfig{a, b}, []store.RepoConfig{b}, "repo:acme/app #1", a, store.RepoConfig{}},
		{"remove last", []store.RepoConfig{a, b}, []store.RepoConfig{a}, "repo:acme/app #2", b, store.RepoConfig{}},
		{"remove unrelated", []store.RepoConfig{other, a, b}, []store.RepoConfig{a, b}, "repo:acme/other", other, store.RepoConfig{}},
		{"add last", []store.RepoConfig{a}, []store.RepoConfig{a, b}, "repo:acme/app #2", store.RepoConfig{}, b},
		{"edit and move", []store.RepoConfig{a, b}, []store.RepoConfig{c, a}, "repo:acme/app #2", b, c},
		{"identical copies", []store.RepoConfig{a, a, b}, []store.RepoConfig{a, b}, "repo:acme/app #2", a, store.RepoConfig{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value := func(r store.RepoConfig) string {
				if r.Name == "" {
					return "—"
				}
				raw, _ := json.Marshal(r)
				return string(raw)
			}
			got := ConfigChanges(store.Config{Repos: tc.before}, store.Config{Repos: tc.after})
			want := FieldChange{Field: tc.field, Before: value(tc.from), After: value(tc.to)}
			if !slices.Equal(got, []FieldChange{want}) {
				t.Fatalf("changes = %+v, want %+v", got, want)
			}
		})
	}
}
