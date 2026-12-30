package tray

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/assistant"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

// Exercise the real HTTP and SSE clients from the rendered window, with
// an isolated service, scripted model and in-memory config file. Neither
// the desktop user's credentials nor a live model are needed.
func TestGuidedDesktopRoundTrip(t *testing.T) {
	f := sampleGuidedClient()
	f.config.Config.Watch.AutoPost = false
	h := enginetest.New(t, enginetest.Options{})
	var lock sync.Mutex
	cfg, rev := cloneConfig(f.config.Config), f.config.Revision
	var writes, round atomic.Int32
	load := func() (store.Config, string, error) {
		lock.Lock()
		defer lock.Unlock()
		return cloneConfig(cfg), rev, nil
	}
	file := &api.ConfigFile{Load: load, Save: func(c store.Config, r string) (string, error) {
		lock.Lock()
		defer lock.Unlock()
		if rev != r {
			return "", store.ErrConfigConflict
		}
		writes.Add(1)
		cfg, rev = cloneConfig(c), "saved"
		return rev, nil
	}}
	model := func(_ context.Context, c store.Config, selection string, req llm.Request) (string, iter.Seq2[llm.Event, error], error) {
		if c.Language != "zh" || selection != c.Model {
			return "", nil, errors.New("unsaved settings used as runtime configuration")
		}
		if len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Parts[0].Text, "overview") {
			return "", nil, errors.New("missing settings context")
		}
		step := round.Add(1)
		return selection, func(yield func(llm.Event, error) bool) {
			switch step {
			case 1:
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{ID: "proposal", Name: "update_settings", Args: `{"concurrency":3,"timeout":"25m"}`}}, nil)
			case 2:
				yield(llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{ID: "example", Name: "test_rules", Args: `{"ref":"acme/web-app#4616","author":"alice"}`}}, nil)
			default:
				yield(llm.Event{Kind: llm.EventTextDelta, Text: "Prepared settings."}, nil)
			}
		}, nil
	}
	server := api.NewServer(api.Backend{Engine: h.Engine, ConfigFile: file, StateDir: h.Dir, Config: func() (store.Config, error) { c, _, err := load(); return c, err }, AssistantStream: model})
	_, stop, err := api.ListenIn(t.Context(), server, "127.0.0.1:0", h.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	client, err := api.DiscoverIn(h.Dir)
	if err != nil {
		t.Fatal(err)
	}
	a := newTestApp(f)
	a.drain()
	a.client = client
	a.cfg.work.Language = "ja"
	a.jumpSettings("overview")
	tt := openTester(t, a.View, 1180, 760, ui.TesterOptions{})
	defer a.stopAssistantStream()
	settleFrames(tt)
	click(t, tt, a.T("overview.input"))
	tt.Type("Limit reviews to three at a time and use a 25m timeout.")
	tt.Frame()
	click(t, tt, a.T("overview.ask"))
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	if round.Load() != 0 || a.assistant.input == "" || a.assistant.focus.Section != "overview" {
		t.Fatal("opening the drawer discarded or sent the question")
	}
	click(t, tt, a.T("asst.send"))
	framesUntil(t, tt, func() bool { return a.assistant.snap.Proposal != nil || a.assistant.streamErr != "" })
	if a.assistant.streamErr != "" || writes.Load() != 0 || round.Load() != 3 {
		t.Fatalf("stream %q rounds=%d writes=%d", a.assistant.streamErr, round.Load(), writes.Load())
	}
	if !tt.HasText(a.Tf("guide.ruleResult", "acme/web-app#4616")) {
		t.Fatalf("missing trial result %+v", tt.Texts())
	}
	click(t, tt, a.T("guide.take"))
	framesUntil(t, tt, func() bool { return !a.isBusy("assistant.proposal") })
	if a.cfg.work.Language != "ja" || a.cfg.work.Concurrency != 3 || a.cfg.work.Timeout != "25m" || writes.Load() != 0 || a.assistant.drawer {
		t.Fatalf("proposal not staged: %s %d %s %q", a.cfg.work.Language, a.cfg.work.Concurrency, a.cfg.work.Timeout, a.assistant.streamErr)
	}
	a.settings.example = "acme/web-app#4616"
	syncFrame(a, tt)
	click(t, tt, a.T("trial.calculate"))
	trial := waitTrial(t, a, tt)
	if trial.rule != 0 || a.settingValue(settingOf(trial.effects[0].After, "timeout")) != "10m" {
		t.Fatal("trial did not show the overriding route")
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.trial != nil && a.trial.open {
		t.Fatal("trial did not close")
	}
	a.jumpSettings("schedule")
	syncFrame(a, tt)
	a.cfg.work.Concurrency = 4
	syncFrame(a, tt)
	click(t, tt, a.T("common.save"))
	framesUntil(t, tt, func() bool { return !a.isBusy("config.save") && !a.isBusy("config.preview") })
	saved, _, _ := load()
	if saved.Language != "ja" || saved.Concurrency != 4 || saved.Timeout != "25m" || writes.Load() != 1 || a.cfg.dirty() {
		t.Fatalf("wrong write: %s %d %s count %d error %s", saved.Language, saved.Concurrency, saved.Timeout, writes.Load(), a.cfg.saveErr)
	}
}

func TestGuidedDrawerDoesNotRetargetPendingAction(t *testing.T) {
	f := sampleClient()
	populateGuidedProposal(f)
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("guide.diagnose"))
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	if !a.assistant.otherDecision() || tt.HasText(a.T("guide.take")) || !tt.HasText(a.T("guide.otherContext")) {
		t.Fatalf("leaked a different settings proposal: %q", tt.Texts())
	}
	click(t, tt, a.T("guide.full"))
	if !tt.HasText(a.T("guide.take")) {
		t.Fatal("lost pending proposal")
	}
}

func TestGuidedInventoryAndAccountRefresh(t *testing.T) {
	f := sampleGuidedClient()
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("trial.tune"))
	v := waitTrial(t, a, tt)
	next := *a.snap
	next.Status.InventoryVersion = "updated"
	a.snap = &next
	syncFrame(a, tt)
	if !tt.HasText(a.T("trial.stale")) || a.trialActionReady(v) {
		t.Fatal("stale preview could apply")
	}
	a.navigate(PageAssistant)
	syncFrame(a, tt)
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	a.resetAccountUI("other")
	syncFrame(a, tt)
	if a.assistant.drawer || a.assistant.focus.Area != "" || a.trial != nil {
		t.Fatal("old focus retained after switch")
	}
}

func TestGuidedQuietInboxStillShowsLiveWork(t *testing.T) {
	f := sampleClient()
	f.drafts = nil
	f.prs = slices.Delete(f.prs, 1, 3)
	a, tt := newWindow(t, f)
	if a.prs.filter != prFilterAttention || !tt.HasText(a.T("brief.cleared")) || !tt.HasText(a.T("brief.latest")) || !tt.HasText(a.Tf("inbox.follow", 3)) {
		t.Fatalf("unexpected inbox %q", tt.Texts())
	}
	click(t, tt, a.T("inbox.view"))
	if a.prs.filter != prFilterActive || a.prs.scope != "" || a.prs.wait != "" {
		t.Fatal("view did not switch to active")
	}
}

func TestGuidedAutomaticFooterUsesWaitingBuckets(t *testing.T) {
	f := sampleClient()
	f.prs = append(f.prs[:2], mixedWaitingPRs(time.Now())...)
	f.drafts = nil
	a, tt := newWindow(t, f)
	summary := a.snap.autoFollow()
	if summary.running != 1 || summary.buckets[slices.Index(waitBuckets[:], waitCIFailed)] != 1 || summary.buckets[slices.Index(waitBuckets[:], waitCIPending)] != 2 {
		t.Fatalf("waiting breakdown %+v", summary)
	}
	click(t, tt, a.T("inbox.view"))
	if a.prs.filter != prFilterActive || a.prs.scope != "" || a.prs.wait != "" || !tt.HasText(a.Tf("queue.wait.headingCount", 10)) {
		t.Fatalf("active view %v", tt.Texts())
	}
	click(t, tt, waitBucketButton(a, waitCIFailed))
	if len(a.visiblePRs()) != 1 || a.prs.selected != "acme/web-app#15" {
		t.Fatal("bucket no longer selects the right PR")
	}
}

func TestGuidedRuleShadowAndChangeDisplay(t *testing.T) {
	rules := []store.RouteConfig{{Repos: []string{"acme/app"}, Action: store.RouteActionReview}, {Repos: []string{"acme/api"}, Action: store.RouteActionSkip}, {Repos: []string{"acme/app"}, Authors: []string{"author"}, Action: store.RouteActionSkip}, {Timeout: "15m"}}
	if shadowedAction(rules, 1) != -1 || shadowedAction(rules, 2) != 0 || shadowedAction(rules, 3) != -1 {
		t.Fatal("false or missing shadow warning")
	}
	a := NewApp(sampleClient())
	before := store.Config{Repos: []store.RepoConfig{{Name: "acme/app", Timeout: "10m", Model: "gateway/model"}}}
	after := cloneConfig(before)
	after.Repos[0].Timeout = "20m"
	diff := assistant.ConfigChanges(before, after)
	if len(diff) != 1 {
		t.Fatal(diff)
	}
	got := a.changeDisplay(diff[0])
	if len(got) != 1 || got[0].Before != "10m" || got[0].After != "20m" || !strings.Contains(got[0].Field, "acme/app") {
		t.Fatalf("unrelated fields in proposal %+v", got)
	}
}

func TestGuidedNativeResultAndStaleAcknowledgement(t *testing.T) {
	f := sampleClient()
	f.assistant = assistant.Snapshot{Messages: []assistant.Message{{ID: "one", Role: "assistant", Blocks: []assistant.Block{{Kind: assistant.BlockTool, Tool: &assistant.ToolBlock{ID: "result", Name: "list_pulls", Status: assistant.ToolStatusDone, Output: `{"pulls":[{"pr":"acme/web-app#4616","state":"failed"}]}`}}}}}}
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("nav.assistant"))
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	ack := assistant.Snapshot{Running: true, Messages: []assistant.Message{{ID: "one", Role: "assistant"}}}
	if !a.assistant.replyAheadOf(ack) {
		t.Fatal("late acknowledgement could replace the final response")
	}
	click(t, tt, "acme/web-app#4616")
	if a.prs.selected != "acme/web-app#4616" || a.page != string(PagePRs) || a.prs.manual.open {
		t.Fatal("open result changed or executed review")
	}
}

func TestGuidedUsageResultAndDrilldown(t *testing.T) {
	f := sampleClient()
	m := api.Metrics{Range: api.MetricsRange7d, UsageJobs: 1, DoneJobs: 1, Usage: llm.Usage{Output: 525}}
	out, _ := json.Marshal(m)
	f.assistant = assistant.Snapshot{Messages: []assistant.Message{{ID: "a", Role: "assistant", Blocks: []assistant.Block{{Kind: assistant.BlockTool, Tool: &assistant.ToolBlock{ID: "get", Name: "get_usage", Status: assistant.ToolStatusDone, Output: string(out)}}}}}}
	a, tt := newWindow(t, f)
	defer a.stopAssistantStream()
	click(t, tt, a.T("nav.assistant"))
	framesUntil(t, tt, func() bool { return a.assistant.loaded })
	click(t, tt, a.T("insight.details"))
	if Page(a.page) != PageUsage || a.hints.metricsRange != api.MetricsRange7d || !a.usage.insights {
		t.Fatal("lost selected usage window")
	}
}
