package tray

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

type reviewRequest struct {
	pr     string
	params state.ReviewParams
	via    string
}

type fakeClient struct {
	inventory           *api.WatchInventory
	preview             api.WatchPreview
	previewErr          error
	previewCalls        int
	watchErr            error
	mu                  sync.Mutex
	status              api.Status
	prs                 []engine.PRView
	attempts            []engine.AttemptView
	drafts              []store.Draft
	metrics             api.Metrics
	metricsByRange      map[string]api.Metrics
	metricsRanges       []string
	metricsLegacyIgnore bool
	cfg                 store.Config
	hasCfg              bool
	cfgErr              error
	effective           api.EffectiveConfig
	effectiveErr        error
	saveErr             error
	saveCalls           int
	statusErr           error
	prsErr              error
	attemptsErr         error
	draftsErr           error
	metricsErr          error
	perfSnap            perf.Snapshot
	perfErr             error
	perfCalls           int
	liveSnap            api.LiveSnapshot
	liveErr             error
	liveCalls           int
	liveStreamPackets   map[string][]review.LiveStreamPacket
	liveStreamErr       error
	liveStreamBlock     bool
	liveStreamCalls     int
	previewDrops        []string
	previewIDs          []string
	postDrops           []string
	postCalls           int
	reconciled          []string
	reviewRequests      []reviewRequest
	batchCommits        []engine.BatchCommit
	batchCommitErr      error
	reviewErr           error
	cancelRequests      []string
	cancelErr           error
	lastAttemptLimit    int
	lastAttemptBefore   string
	postErr             error
	postResult          *runner.PostResult
	githubLogin         string
	identityErr         error
	providerStatuses    []api.ProviderStatus
	providerModels      map[string][]llm.ProviderModel
	providerModelsErr   map[string]error
	providerKeys        map[string]string
	setKeyOrder         []string
	acceptInviteCalls   []string
	acceptInviteErr     error
	acceptInviteRefresh *api.WatchRefresh
	probeCalls          []string
	probeResults        []store.DoctorResult
	probeSelected       string
	probeErr            error
	actionOrder         []string
}

func TestRepoAccessPanelFromDaemonStatus(t *testing.T) {
	access := gh.RepoAccess{Repo: "o/r", Reviewer: "reviewer", ReadPulls: gh.AccessAvailable, WriteReview: gh.AccessPending,
		CheckedAt: time.Now(), SettingsURL: "https://github.com/o/r/settings/access", InviteURL: "https://github.com/o/r/invitations", Blocked: true}
	client := &fakeClient{status: api.Status{Language: "en", RepoAccess: []gh.RepoAccess{access}}}
	m := NewModel(client)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	status, _, _, _, _, _ := m.Snapshot()
	if len(status.RepoAccess) != 1 || status.RepoAccess[0] != access {
		t.Fatalf("daemon diagnostics not available to tray: %+v", status.RepoAccess)
	}
	if got := m.repoAccessText(status.RepoAccess[0]); got != "Read PRs: Available · Submit reviews: Pending invitation · Polling, scheduling and publishing paused" {
		t.Fatal(got)
	}
	tester := ui.NewTester(func(c *ui.Context) { m.repoAccessPanel(c, status.RepoAccess) }, 900, 300)
	if !tester.HasText(repoAccessHeading(access)) {
		t.Fatalf("actionable repo access row missing: %+v", access)
	}
	quiet := access
	quiet.Blocked = false
	quiet.ReadPulls = gh.AccessAvailable
	quiet.WriteReview = gh.AccessAvailable
	tester = ui.NewTester(func(c *ui.Context) { m.repoAccessPanel(c, []gh.RepoAccess{quiet}) }, 900, 300)
	if tester.HasText(m.Text("repoAccessTitle")) || tester.HasText(quiet.Repo) {
		t.Fatalf("non-actionable repo access row should not render: %+v", quiet)
	}
	access.Reviewer = ""
	if got, want := repoAccessHeading(access), "o/r"; got != want {
		t.Fatalf("empty reviewer heading = %q, want %q", got, want)
	}
}

func (f *fakeClient) ConfigEffective(context.Context) (api.EffectiveConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.effective, f.effectiveErr
}
func (f *fakeClient) Status(context.Context) (api.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, f.statusErr
}
func (f *fakeClient) PRs(context.Context) ([]engine.PRView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]engine.PRView(nil), f.prs...)
	return out, f.prsErr
}
func (f *fakeClient) Attempts(_ context.Context, limit int, before string) ([]engine.AttemptView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastAttemptLimit = limit
	f.lastAttemptBefore = before
	out := append([]engine.AttemptView(nil), f.attempts...)
	return out, f.attemptsErr
}
func (f *fakeClient) PRAttempts(context.Context, state.PRKey, int) ([]engine.AttemptView, error) {
	// Tests that need a pull request's own history use detailHistoryClient; the
	// plain fake keeps the newest page as the only history.
	return nil, nil
}
func (f *fakeClient) Attempt(_ context.Context, id string) (engine.AttemptView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attemptsErr != nil {
		return engine.AttemptView{}, f.attemptsErr
	}
	for _, a := range f.attempts {
		if a.ID == id {
			return a, nil
		}
	}
	return engine.AttemptView{}, &api.Error{Status: http.StatusNotFound, Message: "attempt not found"}
}
func (f *fakeClient) RequestReview(_ context.Context, pr string, params state.ReviewParams, via string) (state.PRKey, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reviewRequests = append(f.reviewRequests, reviewRequest{pr: pr, params: params, via: via})
	key, err := state.ParsePRKey(pr)
	if err != nil {
		return state.PRKey{}, "", err
	}
	if f.reviewErr != nil {
		return key, "", f.reviewErr
	}
	return key, "requested-" + key.String(), nil
}
func (f *fakeClient) CancelReview(_ context.Context, pr string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelRequests = append(f.cancelRequests, pr)
	return f.cancelErr
}
func (f *fakeClient) Drafts(context.Context) ([]store.DraftSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.DraftSummary, 0, len(f.drafts))
	for _, d := range f.drafts {
		out = append(out, store.SummarizeDraft(d, d.Posting))
	}
	return out, f.draftsErr
}
func testSummaries(drafts []store.Draft) []store.DraftSummary {
	out := make([]store.DraftSummary, 0, len(drafts))
	for _, d := range drafts {
		out = append(out, store.SummarizeDraft(d, d.Posting))
	}
	return out
}

func testPRView(repo string, number int) engine.PRView {
	owner, name, _ := strings.Cut(repo, "/")
	key := state.NewPRKey(owner, name, number)
	return engine.PRView{
		Key:      key,
		Title:    "pull " + key.String(),
		HTMLURL:  "https://github.com/" + key.FullName() + "/pull/" + fmt.Sprint(number),
		Author:   "author",
		Head:     "head",
		State:    "open",
		Tracked:  true,
		Eligible: true,
	}
}

func errorPRView(repo string, number int, attemptID string) engine.PRView {
	view := testPRView(repo, number)
	attempt := testAttempt(attemptID, repo, number, state.OutcomeFailed)
	attempt.Error = "failure"
	view.Action, view.Reason = policy.ActionIdle, policy.ReasonFailed
	view.Last = &attempt
	return view
}

func testAttempt(id, repo string, number int, outcome string) engine.AttemptView {
	owner, name, _ := strings.Cut(repo, "/")
	key := state.NewPRKey(owner, name, number)
	finish := time.Now()
	attempt := engine.AttemptView{
		ID:        id,
		PR:        key.String(),
		Head:      "head",
		Trigger:   policy.TriggerWatch,
		StartedAt: finish.Add(-time.Minute),
		Outcome:   outcome,
	}
	if outcome != "" {
		attempt.FinishedAt = finish
	}
	return attempt
}

func testRunningAttempt(id, repo string, number int) engine.AttemptView {
	return testAttempt(id, repo, number, "")
}

func (f *fakeClient) DraftPreview(_ context.Context, id string, drop []string) (store.Draft, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewIDs = append(f.previewIDs, id)
	f.previewDrops = append([]string(nil), drop...)
	for _, d := range f.drafts {
		if d.ID == id {
			return d, "preview", nil
		}
	}
	return store.Draft{ID: id}, "preview", nil
}
func (f *fakeClient) PostDraft(_ context.Context, id string, drop []string) (runner.PostResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.postCalls++
	f.postDrops = append([]string(nil), drop...)
	if f.postResult != nil {
		return *f.postResult, f.postErr
	}
	return runner.PostResult{Warnings: []string{"warn"}}, f.postErr
}
func (f *fakeClient) ReconcileDraft(_ context.Context, id, intentID string) (runner.PostResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reconciled = append(f.reconciled, id, intentID)
	if f.postResult != nil {
		return *f.postResult, f.postErr
	}
	return runner.PostResult{}, f.postErr
}
func (f *fakeClient) DiscardDraft(context.Context, string) error { return nil }
func (f *fakeClient) Pause(context.Context) error                { return nil }
func (f *fakeClient) Resume(context.Context) error               { return nil }
func (f *fakeClient) GitHubIdentity(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.githubLogin, f.identityErr
}
func (f *fakeClient) Config(context.Context) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cfgErr != nil {
		return api.ConfigSnapshot{Path: "/tmp/margo/config.json"}, f.cfgErr
	}
	if f.hasCfg {
		return api.ConfigSnapshot{Config: f.cfg, Path: "/tmp/margo/config.json", Revision: "current"}, nil
	}
	return api.ConfigSnapshot{Config: store.DefaultConfig(), Path: "/tmp/margo/config.json", Revision: "current"}, nil
}
func (f *fakeClient) SaveConfig(_ context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return api.ConfigSnapshot{}, f.saveErr
	}
	if revision != "current" {
		return api.ConfigSnapshot{}, store.ErrConfigConflict
	}
	f.cfg = cfg
	f.hasCfg = true
	f.saveCalls++
	f.actionOrder = append(f.actionOrder, "save")
	return api.ConfigSnapshot{Config: cfg, Path: "/tmp/margo/config.json", Revision: "current"}, nil
}
func (f *fakeClient) Metrics(context.Context) (api.Metrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.metrics, f.metricsErr
}
func (f *fakeClient) MetricsRange(_ context.Context, window string) (api.Metrics, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metricsRanges = append(f.metricsRanges, window)
	if f.metricsErr != nil {
		return api.Metrics{}, f.metricsErr
	}
	if f.metricsLegacyIgnore {
		return f.metrics, nil
	}
	if f.metricsByRange != nil {
		if m, ok := f.metricsByRange[window]; ok {
			if m.Range == "" && window != "" {
				m.Range = window
			}
			return m, nil
		}
	}
	m := f.metrics
	if m.Range == "" && window != "" {
		m.Range = window
	}
	return m, nil
}
func (f *fakeClient) Perf(context.Context) (perf.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.perfCalls++
	return f.perfSnap, f.perfErr
}
func (f *fakeClient) Live(context.Context) (api.LiveSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.liveCalls++
	return f.liveSnap, f.liveErr
}
func (f *fakeClient) StreamWorker(ctx context.Context, workerID string, onPacket func(review.LiveStreamPacket)) error {
	f.mu.Lock()
	f.liveStreamCalls++
	err := f.liveStreamErr
	block := f.liveStreamBlock
	pkts := append([]review.LiveStreamPacket(nil), f.liveStreamPackets[workerID]...)
	f.mu.Unlock()
	if err != nil {
		return err
	}
	for _, pkt := range pkts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if onPacket != nil {
			onPacket(pkt)
		}
		if pkt.Op == "eof" {
			return nil
		}
	}
	if block {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}
func (f *fakeClient) Providers(context.Context) ([]api.ProviderStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.providerStatuses != nil {
		return append([]api.ProviderStatus(nil), f.providerStatuses...), nil
	}
	out := make([]api.ProviderStatus, 0, len(f.cfg.Providers))
	for _, provider := range f.cfg.Providers {
		out = append(out, api.ProviderStatus{Name: provider.Name, Protocol: provider.Protocol, BaseURL: provider.BaseURL, APIKeyEnv: provider.APIKeyEnv, KeySource: "none"})
	}
	return out, nil
}
func (f *fakeClient) SetProviderKey(_ context.Context, name, key string) (api.ProviderStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.providerKeys == nil {
		f.providerKeys = map[string]string{}
	}
	f.providerKeys[name] = key
	f.setKeyOrder = append(f.setKeyOrder, name)
	f.actionOrder = append(f.actionOrder, "setkey:"+name)
	return api.ProviderStatus{Name: name, KeySource: "keyring"}, nil
}
func (f *fakeClient) DeleteProviderKey(_ context.Context, name string) (api.ProviderStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.providerKeys, name)
	return api.ProviderStatus{Name: name, KeySource: "none"}, nil
}
func (f *fakeClient) ProviderModels(_ context.Context, name string, refresh bool) ([]llm.ProviderModel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.providerModelsErr[name]; err != nil {
		return nil, err
	}
	return append([]llm.ProviderModel(nil), f.providerModels[name]...), nil
}
func (f *fakeClient) ProbeProvider(_ context.Context, name, model string) ([]store.DoctorResult, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.probeCalls = append(f.probeCalls, name+"/"+model)
	return append([]store.DoctorResult(nil), f.probeResults...), f.probeSelected, f.probeErr
}

type stalledAttemptsClient struct {
	*countingClient
	stallAttempts bool
	prsCalls      int
}

func (c *stalledAttemptsClient) Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error) {
	if c.stallAttempts {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.fakeClient.Attempts(ctx, limit, before)
}

func (c *stalledAttemptsClient) PRs(ctx context.Context) ([]engine.PRView, error) {
	c.prsCalls++
	return c.fakeClient.PRs(ctx)
}

func TestRefreshDeadlineDoesNotStarveHealthyPanels(t *testing.T) {
	f := &stalledAttemptsClient{countingClient: &countingClient{fakeClient: &fakeClient{
		attempts: []engine.AttemptView{testRunningAttempt("a1", "o/r", 7)},
		prs:      []engine.PRView{testPRView("o/r", 2)},
		drafts:   []store.Draft{{ID: "last-good"}},
	}}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.stallAttempts = true
	f.prs = []engine.PRView{testPRView("o/r", 3)}
	f.drafts = []store.Draft{{ID: "updated"}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*refreshTimeout)
	defer cancel()
	if _, err := m.Refresh(ctx); err != nil || ctx.Err() != nil {
		t.Fatalf("refresh used more than its own budget: err=%v caller=%v", err, ctx.Err())
	}
	_, attempts, prs, drafts, _, online, refresh := m.refreshSnapshot()
	if !online || f.prsCalls != 2 || f.configCalls.Load() != 2 || f.metricsCalls.Load() != 2 ||
		len(attempts) != 1 || attempts[0].ID != "a1" || len(prs) != 1 || prs[0].Key.Number != 3 || len(drafts) != 1 || drafts[0].ID != "updated" {
		t.Fatalf("healthy panels did not refresh independently: online=%v attempts=%v prs=%v drafts=%v calls=%d/%d/%d",
			online, attempts, prs, drafts, f.prsCalls, f.configCalls.Load(), f.metricsCalls.Load())
	}
	if !errors.Is(refresh.attempts.err, context.DeadlineExceeded) || refresh.attempts.lastSuccess.IsZero() {
		t.Fatalf("timed-out attempts were not marked stale: %+v", refresh.attempts)
	}
	for _, freshness := range []panelFreshness{refresh.prs, refresh.drafts, refresh.metrics} {
		if freshness.err != nil || freshness.lastSuccess.IsZero() {
			t.Fatalf("healthy panel was marked stale: %+v", freshness)
		}
	}
	f.stallAttempts = false
	if _, err := m.Refresh(context.Background()); err != nil || strings.Contains(m.Tooltip(), m.Text("refreshDegraded")) {
		t.Fatalf("next refresh did not recover: %v, %q", err, m.Tooltip())
	}
}

type timedStatusClient struct {
	*fakeClient
	statusDeadline   time.Time
	attemptsDeadline time.Time
}

func (c *timedStatusClient) Status(ctx context.Context) (api.Status, error) {
	c.statusDeadline, _ = ctx.Deadline()
	time.Sleep(20 * time.Millisecond)
	return c.fakeClient.Status(ctx)
}

func (c *timedStatusClient) Attempts(ctx context.Context, limit int, before string) ([]engine.AttemptView, error) {
	c.attemptsDeadline, _ = ctx.Deadline()
	return c.fakeClient.Attempts(ctx, limit, before)
}

func TestRefreshGivesPanelsTheirOwnBudgetAfterStatus(t *testing.T) {
	f := &timedStatusClient{fakeClient: &fakeClient{}}
	if _, err := NewModel(f).Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.statusDeadline.IsZero() || f.attemptsDeadline.Sub(f.statusDeadline) < 20*time.Millisecond {
		t.Fatalf("attempts inherited the probe deadline: status=%v attempts=%v", f.statusDeadline, f.attemptsDeadline)
	}
}

func TestHiddenMetricsDoesNotKeepTooltipDegraded(t *testing.T) {
	for _, metricsErr := range []error{nil, errors.New("metrics read failed")} {
		ctx := context.Background()
		f := &countingClient{fakeClient: &fakeClient{metricsErr: metricsErr}}
		m := NewModel(f)
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, _, _, initial := m.refreshSnapshot()
		f.statusErr = api.ErrNotRunning
		if _, err := m.Refresh(ctx); !errors.Is(err, api.ErrNotRunning) {
			t.Fatalf("status failure: %v", err)
		}
		f.statusErr = nil
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		_, _, _, _, _, _, recovered := m.refreshSnapshot()
		if f.metricsCalls.Load() != 1 || recovered.metrics.err != metricsErr ||
			recovered.metrics.lastSuccess != initial.metrics.lastSuccess ||
			strings.Contains(m.Tooltip(), m.Text("refreshDegraded")) {
			t.Fatalf("hidden recovery: calls=%d metrics=%+v tooltip=%q", f.metricsCalls.Load(), recovered.metrics, m.Tooltip())
		}
		m.SetWindowVisible(true)
		if got := strings.Contains(m.Tooltip(), m.Text("refreshDegraded")); got != (metricsErr != nil) {
			t.Fatalf("visible metrics warning: %q", m.Tooltip())
		}
	}
}

type configReadClient struct {
	fakeClient
	snapshot api.ConfigSnapshot
	err      error
}

func (f *configReadClient) Config(context.Context) (api.ConfigSnapshot, error) {
	return f.snapshot, f.err
}

func TestRefreshAdoptsConfigRepairSnapshot(t *testing.T) {
	ctx := context.Background()
	f := &configReadClient{err: errors.New("cannot read config")}
	m := NewModel(f)
	m.SetWindowVisible(true)
	refresh := func() bool {
		t.Helper()
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		ready, _ := m.syncConfigFormUI()
		return ready
	}
	if refresh() || m.configLoadError() != f.err {
		t.Fatal("initial read failure should leave the form not ready and expose the error")
	}
	f.err = &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}
	f.snapshot = api.ConfigSnapshot{
		Config: store.Config{Model: "retained"}, Revision: "corrupt",
		ActiveGitHubUser: "alice", RestartRequired: true,
	}
	if !refresh() || m.cfgForm.Model != "retained" || m.cfgRevision != "corrupt" || m.configLoadError() != f.err {
		t.Fatal("repair snapshot should populate the form and retain the read error")
	}
	snap, _ := m.ConfigAndMetrics()
	if snap.ActiveGitHubUser != "alice" || !snap.RestartRequired {
		t.Fatalf("missing identity metadata: %#v", snap)
	}
	f.err = nil
	f.snapshot.Revision = "repaired"
	if !refresh() || m.cfgRevision != "repaired" || m.configLoadError() != nil {
		t.Fatal("successful refresh should clear the read error")
	}
}

func TestBackgroundConfigRepairPreservesDirtyFormUntilReload(t *testing.T) {
	ctx := context.Background()
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/widget"}}
	f := &configReadClient{snapshot: api.ConfigSnapshot{Config: cfg, Revision: "original"}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	formGen := m.cfgFormGen
	m.cfgForm.Repos[0].Watch = true
	m.cfgForm.Repos[0].Model = "unsaved-repo-model"
	m.cfgDirty = true

	f.snapshot.Revision = "corrupt"
	f.err = &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	if !m.cfgDirty || m.cfgForm.Repos[0].Model != "unsaved-repo-model" || m.cfgRevision != "original" || m.cfgFormGen != formGen {
		t.Fatalf("background repair replaced dirty form: dirty=%v model=%q revision=%q generation=%d", m.cfgDirty, m.cfgForm.Repos[0].Model, m.cfgRevision, m.cfgFormGen)
	}
	if m.configLoadError() != f.err || m.canRepairConfigForm() {
		t.Fatal("config error should be visible and the old form must not be treated as a repair form")
	}

	if err := m.prepareConfigReload()(ctx); !errors.Is(err, f.err) {
		t.Fatalf("reload: got %v, want %v", err, f.err)
	}
	m.syncConfigFormUI()
	if m.cfgDirty || m.cfgForm.Repos[0].Model != "" || m.cfgRevision != "corrupt" || !m.canRepairConfigForm() {
		t.Fatal("explicit reload did not install the repair form")
	}
}

func TestConfigPagesKeepDirtyFieldsVisibleDuringReadFailures(t *testing.T) {
	ctx := t.Context()
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"klarkxy"}
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo"}}
	f := &configReadClient{
		fakeClient: fakeClient{status: api.Status{Language: "en"}},
		snapshot:   api.ConfigSnapshot{Config: cfg, Revision: "original"},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Model = "unsaved-model"
	m.cfgForm.WatchOwners = "unsaved-owner"
	m.repoTab = reposList
	m.autoDiscoveryOpen = true
	m.cfgForm.Repos[0].Watch = true
	m.cfgForm.Repos[0].Model = "unsaved-repo-model"
	m.cfgDirty = true

	for _, tc := range []struct {
		name      string
		statusErr error
		configErr error
		revision  string
	}{
		{name: "offline", statusErr: api.ErrNotRunning},
		{name: "config timeout", configErr: context.DeadlineExceeded},
		{name: "repair snapshot", configErr: &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}, revision: "corrupt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.statusErr, f.err, f.snapshot.Revision = tc.statusErr, tc.configErr, tc.revision
			if _, err := m.Refresh(ctx); !errors.Is(err, tc.statusErr) {
				t.Fatalf("refresh: got %v, want %v", err, tc.statusErr)
			}
			for _, page := range []struct {
				id    int
				value string
			}{{PageRepos, "unsaved-owner"}} {
				m.SetActivePage(page.id)
				view := ui.NewTester(m.View, 1360, 1300)
				found := false
				for _, field := range view.AccessAll() {
					if field.Role == ui.RoleTextField && field.Value == page.value && field.Disabled {
						found = true
						break
					}
				}
				_, discard := view.Find(m.Text("cfgDiscardReload"))
				_, reload := view.Find(m.Text("cfgReload"))
				if !found || !discard || reload {
					t.Errorf("page %d: read-only edited field=%v discard=%v plain reload=%v", page.id, found, discard, reload)
				}
			}
		})
	}
}

func TestFirstConfigRepairShowsReadErrorNotUnavailable(t *testing.T) {
	f := &configReadClient{
		fakeClient: fakeClient{status: api.Status{Language: "en"}},
		snapshot:   api.ConfigSnapshot{Config: store.DefaultConfig(), Revision: "corrupt"},
		err:        &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	view := ui.NewTester(m.View, 1180, 760)
	_, warning := view.Find("Config read failed: invalid idle_timeout")
	if !warning || view.HasText("Config unavailable") {
		t.Fatalf("first repair: read error=%v unavailable=%v", warning, view.HasText("Config unavailable"))
	}
}

func TestConfigRepairSnapshotRequiresExplicitSave(t *testing.T) {
	ctx := context.Background()
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "acme/widget", Watch: true}}
	f := &configReadClient{
		snapshot: api.ConfigSnapshot{Config: cfg, Revision: "current"},
		err:      &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if ready, _ := m.syncConfigFormUI(); !ready {
		t.Fatal("recovery snapshot was not available for editing")
	}
	if !m.canRepairConfigForm() {
		t.Fatal("current repair form should be editable despite the read error")
	}
	m.cfgForm.Repos[0].Watch = false
	m.stageConfigEdit()
	if !m.cfgDirty || m.cfgSaveSeq != 0 {
		t.Fatal("editing a recovery form should mark it dirty without scheduling a save")
	}

	corrupt := f.snapshot
	f.snapshot.Revision, f.err = "repaired", nil
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.stageConfigEdit()
	if m.cfgRevision != corrupt.Revision || m.cfgSaveSeq != 0 {
		t.Fatal("the dirty recovery form must still require explicit save")
	}

	f.snapshot = corrupt
	edited, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareConfigSave(edited, m.cfgRevision)(ctx); err != nil {
		t.Fatal(err)
	}
	if !f.hasCfg || len(f.cfg.Repos) != 1 || f.cfg.Repos[0].Watch {
		t.Fatalf("explicit save did not write the edit: %#v", f.cfg.Repos)
	}
}

func TestPartialRefreshKeepsLastGoodPanels(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{
		status:      api.Status{Language: "en"},
		attemptsErr: errors.New("job DB failed"),
		prs:         []engine.PRView{testPRView("o/r", 1)},
		drafts:      []store.Draft{{ID: "first"}},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, err, online, state := m.refreshSnapshot()
	if !online || err != nil || m.panelWarning("attempts", state.attempts) != fmt.Sprintf(m.Text("refreshUnavailable"), m.Text("attempts"), "job DB failed") || m.panelWarning("prs", state.prs) != "" {
		t.Fatalf("initial partial refresh: online=%v err=%v freshness=%+v", online, err, state)
	}

	lastPullSuccess := state.prs.lastSuccess
	f.attempts, f.attemptsErr = []engine.AttemptView{testRunningAttempt("a2", "o/r", 7)}, nil
	f.attemptsErr = nil
	f.prs, f.prsErr = []engine.PRView{testPRView("o/r", 2)}, errors.New("pull DB failed")
	f.drafts, f.draftsErr = []store.Draft{{ID: "second"}}, errors.New("draft read failed")
	f.metricsErr = errors.New("metrics read failed")
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, jobs, pulls, drafts, err, online, state := m.refreshSnapshot()
	if !online || err != nil || len(jobs) != 1 || jobs[0].ID != "a2" || len(pulls) != 1 || pulls[0].Key.Number != 1 || len(drafts) != 1 || drafts[0].ID != "first" {
		t.Fatalf("partial refresh did not apply panels independently: online=%v err=%v jobs=%v pulls=%v drafts=%v", online, err, jobs, pulls, drafts)
	}
	if state.prs.lastSuccess != lastPullSuccess || state.drafts.err != f.draftsErr || state.metrics.err != f.metricsErr || state.attempts.err != nil {
		t.Fatalf("wrong panel freshness: %+v", state)
	}
	if got := m.panelWarning("prs", state.prs); got != fmt.Sprintf(m.Text("refreshStale"), m.Text("prs"), lastPullSuccess.Local().Format("2006-01-02 15:04:05"), "pull DB failed") {
		t.Fatalf("stale warning: %q", got)
	}

	f.prsErr, f.draftsErr, f.metricsErr = nil, nil, nil
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, pulls, drafts, _, online, state = m.refreshSnapshot()
	if !online || len(pulls) != 1 || pulls[0].Key.Number != 2 || len(drafts) != 1 || drafts[0].ID != "second" || state.prs.err != nil || state.drafts.err != nil || state.metrics.err != nil {
		t.Fatalf("recovery: online=%v freshness=%+v pulls=%v drafts=%v", online, state, pulls, drafts)
	}
}

func TestServiceStartupAndReachability(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}, statusErr: api.ErrNotRunning}
	m := NewModel(f)
	label := func() string {
		_, _, _, _, err, _, state := m.refreshSnapshot()
		return state.offlineLabel(err)
	}
	if label() != "serviceNotReady" || !m.BeginServiceStart() || m.BeginServiceStart() || label() != "serviceStarting" {
		t.Fatalf("startup did not enter starting state: %q", label())
	}
	_, _ = m.Refresh(context.Background())
	if label() != "serviceStarting" {
		t.Fatalf("probe obscured startup state: %q", label())
	}
	if !hideStartupProbeErrors(label()) || m.statusBarError(label(), f.statusErr) != "" {
		t.Fatal("startup view exposes the raw probe error")
	}
	m.FinishServiceStart(errors.New("secret startup error detail"), true)
	if label() != "serviceStartFailed" || !strings.Contains(m.Tooltip(), "serve.log") || strings.Contains(m.Tooltip(), "state/serve.log") ||
		strings.Contains(m.Tooltip(), "secret") || !hideStartupProbeErrors(label()) || m.statusBarError(label(), f.statusErr) != m.Text("serviceStartHelp") {
		t.Fatalf("startup failure: status=%q tooltip=%q", label(), m.Tooltip())
	}

	if !m.BeginServiceStart() {
		t.Fatal("cannot retry startup")
	}
	m.FinishServiceStart(nil, true)
	if label() != "serviceStarting" || m.BeginServiceStart() {
		t.Fatalf("startup exited early after discovery: status=%q", label())
	}
	f.statusErr = nil
	if _, err := m.Refresh(context.Background()); err != nil || m.TrayState() == StateOffline {
		t.Fatalf("did not recover: state=%v err=%v", m.TrayState(), err)
	}
	f.statusErr = context.DeadlineExceeded
	_, _ = m.Refresh(context.Background())
	_, _, _, _, _, online, state := m.refreshSnapshot()
	if label() != "serviceOffline" || online || state.attempts.lastSuccess.IsZero() || state.attempts.err != context.DeadlineExceeded {
		t.Fatalf("failed probe did not mark last good data stale: status=%q freshness=%+v", label(), state)
	}
}

func TestRefreshDefersDraftNotificationsUntilDraftsRecover(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
	m := NewModel(f)
	_, _ = m.Refresh(ctx)

	f.attempts[0].Outcome = state.OutcomeSucceeded
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].DraftID = "draft"
	f.draftsErr = errors.New("drafts unavailable")
	if events, err := m.Refresh(ctx); len(events) != 0 || err != nil {
		t.Fatalf("notified without a fresh draft list: %v, %v", events, err)
	}

	f.draftsErr = nil
	f.drafts = []store.Draft{{ID: "draft", Status: store.DraftOpen}}
	events, err := m.Refresh(ctx)
	if err != nil || len(events) != 1 {
		t.Fatalf("refresh lost draft notification: %v, %v", events, err)
	}
	if event, ok := events[0].(EventDraftReady); !ok || event.DraftID != "draft" {
		t.Fatalf("unexpected notification: %#v", events[0])
	}
}

func TestInitialDiscoveryErrorRemainsVisibleUntilRecovery(t *testing.T) {
	f := &fakeClient{statusErr: api.ErrNotRunning}
	m := NewModel(f)
	if !m.BeginServiceStart() {
		t.Fatal("could not begin first discovery")
	}
	discoveryErr := errors.New("invalid margo service discovery file")
	m.FinishServiceStart(discoveryErr, false)
	if _, err := m.Refresh(context.Background()); !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("expected unset client status failure: %v", err)
	}
	_, _, _, _, lastErr, online, state := m.refreshSnapshot()
	label := state.offlineLabel(lastErr)
	if online || label != "serviceOffline" || m.statusBarError(label, lastErr) != discoveryErr.Error() {
		t.Fatalf("discovery cause hidden: online=%v label=%q error=%v", online, label, lastErr)
	}
	if !m.BeginServiceStart() {
		t.Fatal("could not retry discovery after failure")
	}
	m.FinishServiceStart(nil, false)
	f.statusErr = nil
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, lastErr, online, _ = m.refreshSnapshot()
	if !online || lastErr != nil {
		t.Fatalf("successful rediscovery did not clear the diagnostic: online=%v error=%v", online, lastErr)
	}
}

func TestRefreshNotifiesRetriedJobErrorsEvenWhenDraftsFail(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{attempts: []engine.AttemptView{testRunningAttempt("a1", "o/r", 7)}}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	f.attempts[0].Outcome = state.OutcomeFailed
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].Error = "first failure"
	events, err := m.Refresh(ctx)
	if err != nil || len(events) != 1 {
		t.Fatalf("first failure: events=%v err=%v", events, err)
	}
	if event, ok := events[0].(EventReviewError); !ok || event.AttemptID != "a1" || event.Error != "first failure" {
		t.Fatalf("unexpected first notification: %#v", events[0])
	}

	f.draftsErr = errors.New("drafts unavailable")
	f.attempts = []engine.AttemptView{testRunningAttempt("a2", "o/r", 7)}
	if events, err := m.Refresh(ctx); err != nil || len(events) != 0 {
		t.Fatalf("retry running: events=%v err=%v", events, err)
	}
	f.attempts[0].Outcome = state.OutcomeFailed
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].Error = "retry failure"
	events, err = m.Refresh(ctx)
	if err != nil || len(events) != 1 {
		t.Fatalf("retry failure: events=%v err=%v", events, err)
	}
	if event, ok := events[0].(EventReviewError); !ok || event.AttemptID != "a2" || event.Error != "retry failure" {
		t.Fatalf("unexpected retry notification: %#v", events[0])
	}
	f.draftsErr = nil
	if events, err := m.Refresh(ctx); err != nil || len(events) != 0 {
		t.Fatalf("draft recovery repeated attempt error: events=%v err=%v", events, err)
	}
}

func TestRefreshWarningsAreOnlyShownOnline(t *testing.T) {
	f := &fakeClient{attemptsErr: errors.New("jobs unavailable")}
	m := NewModel(f)
	_, _ = m.Refresh(context.Background())
	_, _, _, _, _, online, refresh := m.refreshSnapshot()
	if messages := m.refreshWarningMessages(online, refresh); len(messages) != 1 || !strings.Contains(messages[0], "jobs unavailable") {
		t.Fatalf("online warnings: %v", messages)
	}
	f.statusErr = errors.New("service unreachable")
	_, _ = m.Refresh(context.Background())
	_, _, _, _, _, online, refresh = m.refreshSnapshot()
	if messages := m.refreshWarningMessages(online, refresh); len(messages) != 0 {
		t.Fatalf("offline duplicated the probe error in panel warnings: %v", messages)
	}
}

func draft(id string) store.Draft {
	return store.Draft{ID: id, Owner: "o", Repo: "r", Number: 7, Title: "t", Status: store.DraftOpen, CreatedAt: time.Now(), Findings: []finding.Finding{{ID: "b", Kind: finding.KindBug, Title: "bug"}, {ID: "s", Kind: finding.KindSecurity, Title: "sec"}, {ID: "i", Kind: finding.KindInvestigate, Title: "invest"}}}
}

func TestRefreshEventsAndOffline(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "zh"}, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
	m := NewModel(f)
	events, err := m.Refresh(context.Background())
	if err != nil || len(events) != 0 {
		t.Fatalf("first %#v %v", events, err)
	}
	f.attempts[0].Outcome = state.OutcomeSucceeded
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].DraftID = "d1"
	f.drafts = []store.Draft{draft("d1")}
	events, err = m.Refresh(context.Background())
	if err != nil || len(events) != 1 {
		t.Fatalf("second %#v %v", events, err)
	}
	ready, ok := events[0].(EventDraftReady)
	if !ok || ready.Findings != 2 || ready.DraftID != "d1" {
		t.Fatalf("ready %#v", events[0])
	}
	events, _ = m.Refresh(context.Background())
	if len(events) != 0 {
		t.Fatalf("repeated %#v", events)
	}

	f.attempts = []engine.AttemptView{testRunningAttempt("2", "o/r", 7)}
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	f.attempts[0].Outcome = state.OutcomeFailed
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].Error = "boom\nmore"
	events, _ = m.Refresh(context.Background())
	if len(events) != 1 {
		t.Fatalf("error events %#v", events)
	}
	jerr, ok := events[0].(EventReviewError)
	if !ok || jerr.AttemptID != "2" || jerr.Error != "boom\nmore" {
		t.Fatalf("error %#v", events[0])
	}

	f.statusErr = errors.New("down")
	_, err = m.Refresh(context.Background())
	if err == nil || m.TrayState() != StateOffline {
		t.Fatalf("offline %v state %v", err, m.TrayState())
	}
}

func TestRefreshAutoPostFailure(t *testing.T) {
	for _, draftStatus := range []string{store.DraftOpen, store.DraftStale} {
		t.Run(draftStatus, func(t *testing.T) {
			f := &fakeClient{status: api.Status{Language: "en"}, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
			m := NewModel(f)
			ctx := context.Background()
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			f.attempts[0].Outcome = state.OutcomeSucceeded
			f.attempts[0].FinishedAt = time.Now()
			f.attempts[0].DraftID = "d1"
			f.attempts[0].Publish = &state.Publication{Status: "failed", Error: "GitHub unavailable"}
			d := draft("d1")
			d.Status = draftStatus
			f.drafts = []store.Draft{d}
			finished := f.attempts[0]
			view := testPRView("o/r", 7)
			view.Last = &finished
			f.prs = []engine.PRView{view}
			events, err := m.Refresh(ctx)
			if err != nil || len(events) != 1 {
				t.Fatalf("events=%#v err=%v", events, err)
			}
			_, body, _ := NotificationText("en", events[0])
			if !strings.Contains(body, "could not auto-post") || !strings.Contains(body, "GitHub unavailable") {
				t.Fatalf("notification: %q", body)
			}
			if m.TrayState() != StateError || !strings.Contains(m.Tooltip(), "1 need attention") {
				t.Fatalf("state=%v tooltip=%q", m.TrayState(), m.Tooltip())
			}
			groups := m.Groups()
			if len(groups) != 1 || len(groups[0].Items) != 1 || groups[0].Items[0].Badge != BadgeError || !matchesTab(groups[0].Items[0], 3) {
				t.Fatalf("error groups: %+v", groups)
			}
			if events, err := m.Refresh(ctx); err != nil || len(events) != 0 {
				t.Fatalf("repeated events=%#v err=%v", events, err)
			}
		})
	}
}

func TestPostedDraftClearsActiveAutoPostFailure(t *testing.T) {
	d := draft("d1")
	attempt := testAttempt("1", "o/r", 7, state.OutcomeSucceeded)
	attempt.DraftID = d.ID
	attempt.Publish = &state.Publication{Status: "failed", Error: "GitHub unavailable"}
	view := testPRView("o/r", 7)
	view.Last = &attempt
	f := &fakeClient{
		status:   api.Status{Language: "en"},
		attempts: []engine.AttemptView{attempt},
		prs:      []engine.PRView{view},
		drafts:   []store.Draft{d},
	}
	m := NewModel(f)
	ctx := context.Background()
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if m.TrayState() != StateError || resolvedDrafts(testSummaries(f.drafts))[d.ID] {
		t.Fatal("expected an active publication failure before posting")
	}
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	f.drafts[0].Status = store.DraftPosted
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if m.TrayState() != StateIdle || !strings.Contains(m.Tooltip(), "0 need attention") || !resolvedDrafts(testSummaries(f.drafts))[d.ID] {
		t.Fatalf("publication failure still active: state=%v tooltip=%q", m.TrayState(), m.Tooltip())
	}
	groups := m.Groups()
	item := groups[0].Items[0]
	if item.Badge == BadgeError || matchesTab(item, 3) || len(item.Attempts) != 1 || item.Attempts[0].Publish.Error != attempt.Publish.Error {
		t.Fatalf("expected a historical publication failure only: %+v", item)
	}
}

type interruptedPreviewClient struct {
	*fakeClient
	cancel context.CancelFunc
}

func (f *interruptedPreviewClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	if id == "blocked" && f.cancel != nil {
		f.cancel()
		return store.Draft{}, "", ctx.Err()
	}
	return f.fakeClient.DraftPreview(ctx, id, drop)
}

func TestRefreshInterruptedPreviewDoesNotRepeatDraftNotification(t *testing.T) {
	ready := testAttempt("a1", "o/r", 7, state.OutcomeSucceeded)
	ready.DraftID = "ready"
	blocked := testAttempt("a2", "o/r", 7, state.OutcomeSucceeded)
	blocked.DraftID = "blocked"
	blocked.Publish = &state.Publication{Status: "posted"}
	f := &interruptedPreviewClient{fakeClient: &fakeClient{attempts: []engine.AttemptView{ready, blocked}}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ready.ID, blocked.ID = "a3", "a4"
	f.attempts = []engine.AttemptView{ready, blocked}
	f.drafts = []store.Draft{{ID: "ready", Owner: "o", Repo: "r", Number: 7, Status: store.DraftOpen}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cancel = cancel
	events, err := m.Refresh(ctx)
	if err != nil || len(events) != 1 || ctx.Err() == nil {
		t.Fatalf("first refresh: events=%v err=%v context=%v", events, err, ctx.Err())
	}
	if event, ok := events[0].(EventDraftReady); !ok || event.AttemptID != "a3" {
		t.Fatalf("first event: %#v", events[0])
	}

	f.cancel = nil
	events, err = m.Refresh(context.Background())
	if err != nil || len(events) != 1 {
		t.Fatalf("only the interrupted candidate should notify: events=%v err=%v", events, err)
	}
	if event, ok := events[0].(EventDraftPosted); !ok || event.AttemptID != "a4" {
		t.Fatalf("retried event: %#v", events[0])
	}
}

func TestPostedDraftWithPendingIntentKeepsAutoPostFailureVisible(t *testing.T) {
	d := draft("d1")
	d.Status = store.DraftPosted
	d.PublishIntent = &store.PublishIntent{ID: "original"}
	attempt := testAttempt("1", "o/r", 7, state.OutcomeSucceeded)
	attempt.DraftID = d.ID
	attempt.Publish = &state.Publication{Status: "failed", Error: "comment readback failed"}
	view := testPRView("o/r", 7)
	view.Last = &attempt
	f := &fakeClient{
		status: api.Status{Language: "en"},
		prs:    []engine.PRView{view},
	}
	m := NewModel(f)
	ctx := context.Background()
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	f.attempts = []engine.AttemptView{attempt}
	f.drafts = []store.Draft{d}
	events, err := m.Refresh(ctx)
	if err != nil || len(events) == 0 {
		t.Fatalf("events=%#v err=%v", events, err)
	}
	if event, ok := events[0].(EventReviewError); !ok || event.AttemptID != attempt.ID || event.Error != attempt.Publish.Error || !event.Publish {
		t.Fatalf("missing publish failure event: %#v", events)
	}
	if m.TrayState() != StateError || resolvedDrafts(testSummaries(f.drafts))[d.ID] || m.Groups()[0].Items[0].Badge != BadgeError {
		t.Fatal("pending reconciliation hid the auto-post failure")
	}
}

func TestRefreshPostedDraftEvent(t *testing.T) {
	posted := draft("d1")
	posted.Status = store.DraftPosted
	f := &fakeClient{status: api.Status{Language: "zh"}, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.attempts[0].Outcome = state.OutcomeSucceeded
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].DraftID = "d1"
	f.attempts[0].Publish = &state.Publication{Status: "posted"}
	f.drafts = []store.Draft{posted}
	events, err := m.Refresh(context.Background())
	if err != nil || len(events) != 1 {
		t.Fatalf("posted events %#v %v", events, err)
	}
	postedEvent, ok := events[0].(EventDraftPosted)
	if !ok || postedEvent.Findings != 2 || postedEvent.DraftID != "d1" || postedEvent.AttemptID != "1" {
		t.Fatalf("posted event %#v", events[0])
	}
	if len(f.previewIDs) != 0 {
		t.Fatalf("summary-backed posted notification unexpectedly fetched a preview: %#v", f.previewIDs)
	}
	events, err = m.Refresh(context.Background())
	if err != nil || len(events) != 0 {
		t.Fatalf("repeated posted events %#v %v", events, err)
	}
	if len(f.previewIDs) != 0 {
		t.Fatalf("repeated preview ids %#v", f.previewIDs)
	}
}

func TestRetryAllReadsCurrentPRsAfterPartialRefresh(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{prs: []engine.PRView{errorPRView("o/r", 7, "a1")}}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}

	f.prs = []engine.PRView{errorPRView("o/r", 7, "a2"), errorPRView("o/r", 8, "a3")}
	f.prsErr = errors.New("pr list unavailable")
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, prs, _, _, online := m.Snapshot()
	if !online || len(prs) != 1 || prs[0].Key.Number != 7 {
		t.Fatalf("expected stale PRs: online=%v prs=%+v", online, prs)
	}
	if err := m.RetryAll(ctx); !errors.Is(err, f.prsErr) || len(f.reviewRequests) != 0 {
		t.Fatalf("Retry All used stale PRs: error=%v requests=%v", err, f.reviewRequests)
	}

	f.prsErr = nil
	if err := m.RetryAll(ctx); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "a2", "a3")
}

func TestTrayStatePriorityGroupsAndRetryAll(t *testing.T) {
	running := testPRView("z/z", 2)
	runningAttempt := testRunningAttempt("a1", "z/z", 2)
	running.Running = &runningAttempt
	seven := errorPRView("o/r", 7, "a2")
	eight := errorPRView("o/r", 8, "a3")
	manual := testPRView("m/m", 1)
	manual.Title = "manual"
	manual.Eligible = false
	f := &fakeClient{
		status: api.Status{Language: "zh"},
		prs:    []engine.PRView{running, seven, eight, manual},
		drafts: []store.Draft{draft("d1")},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.TrayState(); got != StateError {
		t.Fatalf("state %v", got)
	}
	groups := m.Groups()
	if len(groups) != 3 || groups[0].Repo != "o/r" {
		t.Fatalf("groups %#v", groups)
	}
	var manualItem, direct PRItem
	for _, g := range groups {
		for _, it := range g.Items {
			if it.Repo == "m/m" {
				manualItem = it
			}
			if it.Repo == "z/z" {
				direct = it
			}
		}
	}
	if manualItem.Badge != BadgeManual || direct.Badge != BadgeRunning {
		t.Fatalf("badges %#v %#v", manualItem, direct)
	}
	var sevenItem PRItem
	for _, it := range groups[0].Items {
		if it.Number == 7 {
			sevenItem = it
		}
	}
	if sevenItem.Badge != BadgeError || !sevenItem.HasDraft {
		t.Fatalf("seven %#v", sevenItem)
	}
	if err := m.RetryAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertRetryAllPreview(t, m, f, "a2", "a3")

	f = &fakeClient{prs: []engine.PRView{running}, drafts: []store.Draft{draft("d1")}}
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	if m.TrayState() != StatePending {
		t.Fatalf("pending precedence %v", m.TrayState())
	}
	f.drafts = nil
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	if m.TrayState() != StateBusy {
		t.Fatalf("busy %v", m.TrayState())
	}
	f.prs = nil
	m = NewModel(f)
	_, _ = m.Refresh(context.Background())
	if m.TrayState() != StateIdle {
		t.Fatalf("idle %v", m.TrayState())
	}
}

func TestTrayOffersPendingReconciliationBeforeNewDraft(t *testing.T) {
	f := &fakeClient{status: api.Status{Language: "en"}}
	m := NewModel(f)
	ctx := context.Background()
	f.attempts = []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	pending := draft("pending")
	pending.Status = store.DraftPosted
	pending.PublishIntent = &store.PublishIntent{ID: "intent", Dropped: []string{"b"}}
	newer := draft("newer")
	newer.CreatedAt = pending.CreatedAt.Add(time.Minute)
	f.drafts = []store.Draft{newer, pending}
	f.attempts[0].Outcome = state.OutcomeSucceeded
	f.attempts[0].FinishedAt = time.Now()
	f.attempts[0].DraftID = pending.ID
	events, err := m.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if _, ok := event.(EventDraftPosted); ok {
			t.Errorf("issued posted notification while reconciliation is pending: %#v", event)
		}
	}
	groups := m.Groups()
	if len(groups) != 1 || len(groups[0].Items) != 1 {
		t.Fatalf("original pending draft not selected: %#v", groups)
	}
	item := groups[0].Items[0]
	if item.HasDraft || len(item.PendingDrafts) != 1 || item.PendingDrafts[0].ID != pending.ID {
		t.Fatalf("original pending draft not selected: %#v", groups)
	}
	if m.TrayState() != StatePending {
		t.Fatalf("tray state: %v", m.TrayState())
	}
}

func TestTrayShowsNewHeadDraftAlongsidePendingReconciliation(t *testing.T) {
	pending := draft("pending")
	pending.HeadSHA = "old-head"
	pending.PublishIntent = &store.PublishIntent{ID: "intent"}
	newest := draft("new-head-draft")
	newest.HeadSHA = "new-head"
	newest.CreatedAt = pending.CreatedAt.Add(time.Minute)
	m := NewModel(&fakeClient{drafts: []store.Draft{newest, pending}})
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	item := m.Groups()[0].Items[0]
	if !item.HasDraft || item.Summary.ID != newest.ID {
		t.Fatalf("pending intent hid the new head draft: %q", item.Summary.ID)
	}
	if len(item.PendingDrafts) != 1 || item.PendingDrafts[0].ID != pending.ID {
		t.Fatalf("new head draft hid reconciliation: %#v", item.PendingDrafts)
	}
}

func TestTrayOffersReconciliationOnlyAfterAutoPostStops(t *testing.T) {
	ctx := context.Background()
	d := draft("auto-posting")
	d.PublishIntent = &store.PublishIntent{ID: "intent"}
	view := testPRView("o/r", 7)
	publisher := testRunningAttempt("a1", "o/r", 7)
	publisher.DraftID = d.ID
	publisher.StartedAt = d.CreatedAt.Add(-time.Minute)
	view.Running = &publisher
	view.Publishing = true
	f := &fakeClient{drafts: []store.Draft{d}, prs: []engine.PRView{view}, attempts: []engine.AttemptView{publisher}}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	item := m.Groups()[0].Items[0]
	if m.TrayState() != StateBusy || item.Badge != BadgeRunning || item.hasDraftWork() {
		t.Fatalf("in-flight auto-post presented as actionable: state=%v item=%#v", m.TrayState(), item)
	}

	reviewer := testRunningAttempt("a2", "o/r", 7)
	reviewer.StartedAt = d.CreatedAt.Add(time.Minute)
	view.Publishing = false
	view.Running = &reviewer
	f.prs = []engine.PRView{view}
	f.attempts = []engine.AttemptView{reviewer}
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if item := m.Groups()[0].Items[0]; len(item.PendingDrafts) != 1 || item.PendingDrafts[0].ID != d.ID {
		t.Fatalf("a restarted review attempt hid the older intent: %#v", item)
	}

	view.Running = nil
	f.prs = []engine.PRView{view}
	f.attempts = nil
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	item = m.Groups()[0].Items[0]
	if m.TrayState() != StatePending || item.Badge != BadgePending || len(item.PendingDrafts) != 1 || item.PendingDrafts[0].ID != d.ID {
		t.Fatalf("unfinished intent lost its recovery entry: state=%v item=%#v", m.TrayState(), item)
	}
}
func TestTrayOldHeadIntentDoesNotBlockCurrentHeadReview(t *testing.T) {
	pending := draft("pending")
	pending.Status = store.DraftPosted
	pending.HeadSHA = "old-head"
	pending.PublishIntent = &store.PublishIntent{ID: "intent"}
	view := testPRView("o/r", pending.Number)
	view.Head = "new-head"
	f := &fakeClient{
		drafts: []store.Draft{pending},
		prs:    []engine.PRView{view},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	item := m.Groups()[0].Items[0]
	if !item.hasDraftWork() || item.hasCurrentHeadDraftWork() {
		t.Fatalf("old intent should stay visible without blocking a current-head review: %#v", item)
	}
	item.HeadSHA = "OLD-HEAD"
	if !item.hasCurrentHeadDraftWork() {
		t.Fatal("same-head intent should still block a new review")
	}
}

type concurrentPublishClient struct {
	*fakeClient
	previewStarted, resumePreview     chan struct{}
	reconcileStarted, resumeReconcile chan struct{}
	reconcileErr                      error
}

func (f concurrentPublishClient) PostDraft(context.Context, string, []string) (runner.PostResult, error) {
	close(f.reconcileStarted)
	<-f.resumeReconcile
	return runner.PostResult{}, nil
}

func (f concurrentPublishClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	if id == "pending" && f.previewStarted != nil {
		close(f.previewStarted)
		<-f.resumePreview
	}
	return f.fakeClient.DraftPreview(ctx, id, drop)
}

func (f concurrentPublishClient) ReconcileDraft(context.Context, string, string) (runner.PostResult, error) {
	close(f.reconcileStarted)
	<-f.resumeReconcile
	return runner.PostResult{}, f.reconcileErr
}

func TestTrayKeepsPendingSelectionAndReportsFailureAfterClosingDialog(t *testing.T) {
	ctx := context.Background()
	d, other := draft("pending"), draft("other")
	d.PublishIntent = &store.PublishIntent{ID: "intent"}
	other.Number++
	f := &fakeClient{drafts: []store.Draft{d, other}}
	wantErr := errors.New("could not save review receipt")
	client := concurrentPublishClient{fakeClient: f, reconcileStarted: make(chan struct{}), resumeReconcile: make(chan struct{}), reconcileErr: wantErr}
	m := NewModel(client)
	m.filterTab = 1
	m.Select("o/r", d.Number)
	if err := m.preparePublish(ctx, d.ID, d.PublishIntent.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.ConfirmPublish(ctx, m.publishState()) }()
	<-client.reconcileStarted
	_, refreshErr := m.Refresh(ctx)
	item, exact := selectedItem(m, m.filteredGroups(m.Groups()))
	generation := m.publishState()
	m.cancelPublish(generation)
	close(client.resumeReconcile)
	if err := <-done; !errors.Is(err, wantErr) || refreshErr != nil {
		t.Fatalf("confirm: %v, refresh: %v", err, refreshErr)
	}
	if !exact || item.Number != d.Number || item.hasDraftWork() {
		t.Fatalf("pending filter lost the busy selection or exposed a publish action: %#v", item)
	}
	if open, _, _, _ := m.ConfirmState(); open || !errors.Is(m.ActionError(), wantErr) {
		t.Fatalf("closed dialog: open=%v, action error=%v", open, m.ActionError())
	}
}

func TestTrayInFlightPublishAndReconcileDoNotShowPending(t *testing.T) {
	for _, name := range []string{"post", "reconcile"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			d := draft("active")
			if name == "reconcile" {
				d.PublishIntent = &store.PublishIntent{ID: "intent"}
			}
			f := &fakeClient{drafts: []store.Draft{d}}
			client := concurrentPublishClient{fakeClient: f, reconcileStarted: make(chan struct{}), resumeReconcile: make(chan struct{})}
			m := NewModel(client)
			if err := m.PreparePublish(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- m.ConfirmPublish(ctx, m.publishState()) }()
			<-client.reconcileStarted
			f.drafts[0].PublishIntent = &store.PublishIntent{ID: "intent"}
			_, refreshErr := m.Refresh(ctx)
			item := m.Groups()[0].Items[0]
			state := m.TrayState()
			close(client.resumeReconcile)
			if err := <-done; err != nil || refreshErr != nil {
				t.Fatalf("confirm: %v, refresh: %v", err, refreshErr)
			}
			if state != StateBusy || item.Badge != BadgeRunning || item.hasDraftWork() {
				t.Fatalf("in-flight draft became actionable: state=%v item=%#v", state, item)
			}
			if item := m.Groups()[0].Items[0]; len(item.PendingDrafts) != 1 || m.TrayState() != StatePending {
				t.Fatalf("remaining intent should be actionable after the request: %#v", item)
			}
		})
	}
}

func TestTrayConfirmationStaysBoundToItsPreview(t *testing.T) {
	ctx := context.Background()
	pending := draft("pending")
	pending.PublishIntent = &store.PublishIntent{ID: "intent"}
	fresh := draft("fresh")
	f := &fakeClient{drafts: []store.Draft{pending, fresh}}
	client := concurrentPublishClient{fakeClient: f, previewStarted: make(chan struct{}), resumePreview: make(chan struct{})}
	m := NewModel(client)
	done := make(chan error, 1)
	go func() { done <- m.preparePublish(ctx, pending.ID, pending.PublishIntent.ID) }()
	<-client.previewStarted
	err := m.PreparePublish(ctx, fresh.ID)
	close(client.resumePreview)
	if previewErr := <-done; err != nil || previewErr != nil {
		t.Fatalf("preview errors: %v, %v", err, previewErr)
	}
	if open, id, _, _ := m.ConfirmState(); !open || id != fresh.ID {
		t.Fatalf("late preview replaced latest confirmation: open=%v id=%q", open, id)
	}

	client = concurrentPublishClient{fakeClient: f, reconcileStarted: make(chan struct{}), resumeReconcile: make(chan struct{})}
	m = NewModel(client)
	if err := m.preparePublish(ctx, pending.ID, pending.PublishIntent.ID); err != nil {
		t.Fatal(err)
	}
	oldGeneration := m.publishState()
	go func() { done <- m.ConfirmPublish(ctx, oldGeneration) }()
	<-client.reconcileStarted
	err = m.PreparePublish(ctx, fresh.ID)
	close(client.resumeReconcile)
	if confirmErr := <-done; err != nil || confirmErr != nil {
		t.Fatalf("preview/confirm errors: %v, %v", err, confirmErr)
	}
	if open, id, _, _ := m.ConfirmState(); !open || id != fresh.ID {
		t.Fatalf("late confirmation closed the new dialog: open=%v id=%q", open, id)
	}
	if err := m.ConfirmPublish(ctx, oldGeneration); err == nil || f.postCalls != 0 {
		t.Fatalf("stale confirm dispatched a fresh publish: %v, posts=%d", err, f.postCalls)
	}
}

func TestPublishFlowUsesConfirmedDrops(t *testing.T) {
	d := draft("d1")
	d.HeadSHA = "123456789abcdef"
	f := &fakeClient{status: api.Status{Language: "zh"}, drafts: []store.Draft{d}}
	m := NewModel(f)
	m.SetDropped("d1", "s", true)
	m.SetDropped("d1", "b", true)
	if err := m.ConfirmPublish(context.Background(), m.publishState()); err == nil {
		t.Fatal("unconfirmed publish")
	}
	if f.postCalls != 0 {
		t.Fatal("post before confirm")
	}
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"b", "s"}
	if !reflect.DeepEqual(f.previewDrops, want) {
		t.Fatalf("preview drops %#v", f.previewDrops)
	}
	state := m.publishState()
	if state == nil || state.draftID != "d1" || state.repo != "o/r" || state.number != 7 ||
		state.headSHA != d.HeadSHA || state.kept != 0 || state.total != 2 || state.preview != "preview" {
		t.Fatalf("publish confirmation %+v", state)
	}
	m.SetDropped("d1", "b", false)
	if err := m.ConfirmPublish(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 1 || !reflect.DeepEqual(f.postDrops, want) {
		t.Fatalf("post %#v %#v", f.postCalls, f.postDrops)
	}
	if got := m.DropList("d1"); len(got) != 0 {
		t.Fatalf("drops not cleared %#v", got)
	}
	open, warnings := m.publishState() != nil, m.WarningsForPR("o/r", 7)
	if open || len(warnings) != 1 {
		t.Fatalf("state %v %#v", open, warnings)
	}
}

func TestPublishUsesRenderedSnapshotAfterPreviewReplacement(t *testing.T) {
	ctx := context.Background()
	d := draft("d1")
	f := &fakeClient{drafts: []store.Draft{d}}
	m := NewModel(f)
	m.SetDropped(d.ID, "b", true)
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	rendered := m.publishState()

	m.SetDropped(d.ID, "b", false)
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	latest := m.publishState()
	if latest == nil || latest == rendered || len(latest.drops) != 0 {
		t.Fatalf("expected replacement preview without drops, got %+v", latest)
	}
	if err := m.ConfirmPublish(ctx, rendered); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 1 || !reflect.DeepEqual(f.postDrops, []string{"b"}) {
		t.Fatalf("expected rendered drop, got %d posts with drops %#v", f.postCalls, f.postDrops)
	}
	if m.publishState() != nil {
		t.Fatal("posting the rendered snapshot did not close the replacement confirmation for the same draft")
	}
	if err := m.ConfirmPublish(ctx, latest); err == nil || f.postCalls != 1 {
		t.Fatalf("replacement confirmation returned %v with %d post calls", err, f.postCalls)
	}
	f.drafts[0].Status = store.DraftPosted
	if err := m.PreparePublish(ctx, d.ID); err == nil || m.ActionError() != err {
		t.Fatalf("posted draft returned %v with visible error %v", err, m.ActionError())
	}
	if m.publishState() != nil {
		t.Fatal("preview reopened the posted draft confirmation")
	}
	if got := m.WarningsForPR("o/r", 7); len(got) != 0 {
		t.Fatalf("new preview retained old post warnings: %v", got)
	}
	f.drafts[0].Status = store.DraftOpen
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if confirm := m.publishState(); confirm == nil || confirm.draftID != d.ID || m.ActionError() != nil {
		t.Fatalf("server reported an open draft but did not reopen cleanly: %+v, %v", confirm, m.ActionError())
	}
}

type postingClient struct {
	*fakeClient
	beforePostReturns func()
}

func (f *postingClient) PostDraft(ctx context.Context, id string, drops []string) (runner.PostResult, error) {
	f.beforePostReturns()
	return f.fakeClient.PostDraft(ctx, id, drops)
}

func TestPublishDialogCannotCancelInFlightPost(t *testing.T) {
	ctx := context.Background()
	d := draft("d1")
	f := &postingClient{fakeClient: &fakeClient{drafts: []store.Draft{d}, postErr: errors.New("post failed")}}
	m := NewModel(f)
	m.SetDropped(d.ID, "b", true)
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	confirm := m.publishState()
	f.beforePostReturns = func() {
		m.CancelPublish()
		if shown, posting := m.publishDialogState(); shown != confirm || !posting {
			t.Fatalf("cancel hid the posting confirmation: %+v, posting=%v", shown, posting)
		}
		if !m.isPostingDraft(d.ID) || m.isPostingDraft("d2") {
			t.Fatal("posting did not disable actions for only the affected draft")
		}
		if got := m.DropList(d.ID); !reflect.DeepEqual(got, []string{"b"}) {
			t.Fatalf("in-flight cancellation lost drop selection: %v", got)
		}
	}
	if err := m.ConfirmPublish(ctx, confirm); err != f.postErr {
		t.Fatalf("post returned %v, want %v", err, f.postErr)
	}
	if shown, posting := m.publishDialogState(); shown != confirm || posting {
		t.Fatalf("failed post did not restore the confirmation: %+v, posting=%v", shown, posting)
	}
	m.CancelPublish()
	if m.publishState() != nil {
		t.Fatal("confirmation could not be canceled after the post returned")
	}
}

func TestPublishConfirmationSingleUse(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{drafts: []store.Draft{draft("d1"), draft("d2")}}
	m := NewModel(f)
	if err := m.PreparePublish(ctx, "d1"); err != nil {
		t.Fatal(err)
	}
	confirmed := m.publishState()
	if err := m.ConfirmPublish(ctx, confirmed); err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmPublish(ctx, confirmed); err == nil || f.postCalls != 1 {
		t.Fatalf("duplicate confirmation returned %v with %d post calls", err, f.postCalls)
	}

	if err := m.PreparePublish(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
	queued := m.publishState()
	m.CancelPublish()
	if err := m.ConfirmPublish(ctx, queued); err == nil || f.postCalls != 1 {
		t.Fatalf("canceled confirmation returned %v with %d post calls", err, f.postCalls)
	}
}

type discardDuringPreviewClient struct {
	*fakeClient
	beforePreviewReturns func()
}

func (f *discardDuringPreviewClient) DraftPreview(ctx context.Context, id string, drop []string) (store.Draft, string, error) {
	draft, preview, err := f.fakeClient.DraftPreview(ctx, id, drop)
	if f.beforePreviewReturns != nil {
		f.beforePreviewReturns()
	}
	return draft, preview, err
}

func TestDiscardDraftInvalidatesPublishConfirmation(t *testing.T) {
	ctx := context.Background()
	d := draft("d1")
	f := &discardDuringPreviewClient{fakeClient: &fakeClient{drafts: []store.Draft{d, draft("d2")}}}
	m := NewModel(f)
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	rendered := m.publishState()
	if rendered == nil {
		t.Fatal("expected a publish confirmation")
	}
	f.beforePreviewReturns = func() {
		if err := m.DiscardDraft(ctx, d.ID); err != nil {
			t.Fatal(err)
		}
		if m.publishState() != nil {
			t.Fatal("discard did not close the confirmation")
		}
	}
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if m.publishState() != nil {
		t.Fatal("late preview reopened the discarded draft confirmation")
	}
	if err := m.ConfirmPublish(ctx, rendered); err == nil || f.postCalls != 0 {
		t.Fatalf("discarded draft confirmation returned %v and made %d post calls", err, f.postCalls)
	}
	f.beforePreviewReturns = nil
	if err := m.PreparePublish(ctx, "d2"); err != nil {
		t.Fatal(err)
	}
	if confirm := m.publishState(); confirm == nil || confirm.draftID != "d2" {
		t.Fatalf("discard blocked a different draft's confirmation: %+v", confirm)
	}
}

func TestPublishSelectionRestoredByDraft(t *testing.T) {
	ctx := context.Background()
	d1, d2 := draft("d1"), draft("d2")
	d2.HeadSHA = "other"
	f := &fakeClient{drafts: []store.Draft{d1, d2}}
	m := NewModel(f)
	m.SetDropped(d1.ID, "b", true)
	for _, tc := range []struct {
		id   string
		drop []string
		kept int
	}{
		{d1.ID, []string{"b"}, 1},
		{d2.ID, nil, 2},
		{d1.ID, []string{"b"}, 1},
	} {
		if err := m.PreparePublish(ctx, tc.id); err != nil {
			t.Fatal(err)
		}
		if state := m.publishState(); state == nil || state.kept != tc.kept || !reflect.DeepEqual(f.previewDrops, tc.drop) {
			t.Fatalf("draft %s: confirmation %+v, preview drops %#v", tc.id, state, f.previewDrops)
		}
		m.CancelPublish()
		if m.publishState() != nil || f.postCalls != 0 {
			t.Fatalf("draft %s: preview did not cancel without posting", tc.id)
		}
	}
	if err := m.DiscardDraft(ctx, d1.ID); err != nil {
		t.Fatal(err)
	}
	if got := m.DropList(d1.ID); len(got) != 0 {
		t.Fatalf("discarded draft still has drops %#v", got)
	}
}

func TestRejectedReconciliationKeepsDropsForNextPublish(t *testing.T) {
	ctx := context.Background()
	d := draft("d1")
	d.PublishIntent = &store.PublishIntent{ID: "original", Dropped: []string{"b"}}
	f := &fakeClient{drafts: []store.Draft{d}}
	m := NewModel(f)
	m.SetDropped(d.ID, "s", true)
	if err := m.preparePublish(ctx, d.ID, d.PublishIntent.ID); err != nil {
		t.Fatal(err)
	}
	f.drafts[0].PublishIntent = nil
	f.drafts[0].RetryDrops = []string{"b"}
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	if open, _, _, _ := m.ConfirmState(); open || f.postCalls != 0 {
		t.Fatal("reconciliation should close the dialog without a fresh publish")
	}
	if err := m.PreparePublish(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if f.previewDrops != nil || !reflect.DeepEqual(m.draftDropList(f.drafts[0]), []string{"b"}) {
		t.Fatalf("next preview should use persisted defaults: override %v", f.previewDrops)
	}
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 1 || f.postDrops != nil {
		t.Fatalf("fresh posts=%d drops=%v", f.postCalls, f.postDrops)
	}
}

func TestConfirmReconciliationUsesPreviewedIntent(t *testing.T) {
	ctx := context.Background()
	d := draft("d1")
	d.PublishIntent = &store.PublishIntent{ID: "original"}
	f := &fakeClient{drafts: []store.Draft{d}}
	m := NewModel(f)
	if err := m.preparePublish(ctx, d.ID, d.PublishIntent.ID); err != nil {
		t.Fatal(err)
	}
	f.drafts[0].PublishIntent = nil
	if err := m.ConfirmPublish(ctx, m.publishState()); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 0 || !reflect.DeepEqual(f.reconciled, []string{d.ID, "original"}) {
		t.Fatalf("publish calls %d, reconciliation %v", f.postCalls, f.reconciled)
	}
	if err := m.preparePublish(ctx, d.ID, "original"); err == nil {
		t.Fatal("reconcile entry opened a publish preview after the intent cleared")
	}
}

func TestStringsNotificationsAndIcon(t *testing.T) {
	langs := []string{"zh", "ja", "en"}
	base := stringTable["zh"]
	for _, lang := range langs {
		tbl := stringTable[lang]
		if len(tbl) != len(base) {
			t.Fatalf("string key count differs for %s: %d vs %d", lang, len(tbl), len(base))
		}
		for key := range base {
			if tbl[key] == "" {
				t.Fatalf("missing %s %s", lang, key)
			}
		}
	}
	title, body, id := NotificationText("zh", EventDraftReady{Repo: "o/r", Number: 7, DraftID: "d", Findings: 2, AttemptID: "a1"})
	if title != "Margo" || body != "Margo 对 o/r#7 有 2 条意见" || id != "draft:d" {
		t.Fatalf("zh %q %q %q", title, body, id)
	}
	_, body, _ = NotificationText("ja", EventDraftReady{Repo: "o/r", Number: 7, DraftID: "d", Findings: 2})
	if body != "Margo に o/r#7 へのコメントが 2 件あります" {
		t.Fatalf("ja %q", body)
	}
	_, body, _ = NotificationText("ja", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "d", Findings: 1})
	if body != "Margo が o/r#7 に 1 件のコメントを投稿しました" {
		t.Fatalf("ja posted %q", body)
	}
	_, body, _ = NotificationText("en", EventDraftReady{Repo: "o/r", Number: 7, DraftID: "d", Findings: 2})
	if body != "Margo has 2 comments on o/r#7" {
		t.Fatalf("en %q", body)
	}
	_, body, _ = NotificationText("zh", EventDraftReady{Repo: "o/r", Number: 7, DraftID: "d", Findings: 0})
	if body != "Margo 看过 o/r#7 了，没有意见" {
		t.Fatalf("zero %q", body)
	}
	_, body, id = NotificationText("zh", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "d", Findings: 2, AttemptID: "a2"})
	if body != "Margo 已在 o/r#7 发布了 2 条意见" || id != "posted:a2" {
		t.Fatalf("posted zh %q %q", body, id)
	}
	_, body, _ = NotificationText("en", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "d", Findings: 1})
	if body != "Margo posted 1 comment on o/r#7" {
		t.Fatalf("posted en one %q", body)
	}
	_, body, _ = NotificationText("en", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "d", Findings: 0})
	if body != "Margo posted a review on o/r#7 with no new comments" {
		t.Fatalf("posted en zero %q", body)
	}
	_, body, id = NotificationText("en", EventReviewError{Repo: "o/r", Number: 7, AttemptID: "a4", Error: "first\nsecond"})
	if body != "Margo could not review o/r#7: first" || id != "error:a4" {
		t.Fatalf("error %q %q", body, id)
	}
	_, _, readyID := NotificationText("en", EventDraftReady{Repo: "o/r", Number: 7, DraftID: "d1", AttemptID: "same"})
	_, _, postedID := NotificationText("en", EventDraftPosted{Repo: "o/r", Number: 7, DraftID: "d1", AttemptID: "same"})
	_, _, errID := NotificationText("en", EventReviewError{Repo: "o/r", Number: 7, AttemptID: "same", Error: "boom"})
	if readyID == postedID || postedID == errID || readyID == errID {
		t.Fatalf("notification IDs collided for same attempt: ready=%q posted=%q err=%q", readyID, postedID, errID)
	}
	for _, state := range []State{StateIdle, StateBusy, StatePending, StateError, StateOffline} {
		img, err := png.Decode(bytes.NewReader(StatusIcon(state, false)))
		if err != nil || img.Bounds().Dx() != 32 || img.Bounds().Dy() != 32 {
			t.Fatalf("icon %v %v", state, err)
		}
	}
}

func TestJobPublicationNoneOnlyShownForCompletedWatchJobs(t *testing.T) {
	for _, tc := range []struct {
		trigger policy.Trigger
		outcome string
		want    bool
	}{
		{policy.TriggerManual, state.OutcomeSucceeded, false},
		{policy.TriggerWatch, "", false},
		{policy.TriggerWatch, state.OutcomeFailed, false},
		{policy.TriggerWatch, state.OutcomeSucceeded, true},
	} {
		attempt := testAttempt("a", "o/r", 7, tc.outcome)
		attempt.Trigger = tc.trigger
		if got := showNoAutoPost(attempt); got != tc.want {
			t.Errorf("%s %s: showNoAutoPost=%v, want %v", tc.trigger, tc.outcome, got, tc.want)
		}
	}
}

func TestHiddenRefreshClearsOnlyConfigConnectionError(t *testing.T) {
	cfgErr := errors.New("invalid config JSON")
	for _, tc := range []struct {
		name    string
		readErr error
	}{
		{"connection error only", nil},
		{"earlier config read error", cfgErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := &countingClient{fakeClient: &fakeClient{}}
			m := NewModel(client)
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			initial, _ := m.configLoadState()
			if tc.readErr != nil {
				client.cfgErr = tc.readErr
				m.SetWindowVisible(true)
				if _, err := m.Refresh(ctx); err != nil {
					t.Fatal(err)
				}
				m.SetWindowVisible(false)
			}
			calls := client.configCalls.Load()
			client.statusErr = api.ErrNotRunning
			if _, err := m.Refresh(ctx); !errors.Is(err, api.ErrNotRunning) {
				t.Fatalf("status failure: %v", err)
			}
			if offline, _ := m.configLoadState(); offline.err != api.ErrNotRunning {
				t.Fatalf("offline config warning: %v", offline.err)
			}
			client.statusErr = nil
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			got, _ := m.configLoadState()
			if client.configCalls.Load() != calls || got.err != tc.readErr || got.lastSuccess != initial.lastSuccess {
				t.Fatalf("hidden recovery: reads=%d, want %d; error=%v, want %v; last success=%v, want %v",
					client.configCalls.Load(), calls, got.err, tc.readErr, got.lastSuccess, initial.lastSuccess)
			}
		})
	}
}

func TestHiddenRefreshRetriesConfigAfterConnectionFailure(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "poll"
		if manual {
			name = "manual reload"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := &countingClient{fakeClient: &fakeClient{status: api.Status{Language: "en"}}}
			m := NewModel(f)
			m.SetWindowVisible(true)
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			readErr := errors.New("invalid config")
			f.cfgErr = readErr
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			previous, _ := m.configLoadState()
			f.cfgErr = api.ErrNotRunning
			if manual {
				if err := m.prepareConfigReload()(ctx); !errors.Is(err, api.ErrNotRunning) || m.ActionError() != err {
					t.Fatalf("reload did not report connection failure: %v; action=%v", err, m.ActionError())
				}
			} else if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			_, _, _, _, _, _, refresh := m.refreshSnapshot()
			if got, _ := m.configLoadState(); got.err != api.ErrNotRunning || got.lastSuccess != previous.lastSuccess ||
				m.refresh.config.err != readErr || refresh.config.err != api.ErrNotRunning {
				t.Fatalf("connection failure replaced config read state: effective=%+v read=%v", got, m.refresh.config.err)
			}
			m.SetWindowVisible(false)
			configCalls, metricsCalls := f.configCalls.Load(), f.metricsCalls.Load()
			f.cfgErr = nil
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			if got, _ := m.configLoadState(); got.err != nil || f.configCalls.Load() != configCalls+1 || f.metricsCalls.Load() != metricsCalls {
				t.Fatalf("hidden recovery: freshness=%+v config=%d metrics=%d", got, f.configCalls.Load(), f.metricsCalls.Load())
			}
		})
	}
}

func TestConfigReconnectPreservesUnsavedEdits(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"refused", api.ErrNotRunning},
		{"deadline", context.DeadlineExceeded},
		{"reset", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}},
		{"truncated response", io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testConfigReconnectPreservesUnsavedEdits(t, tc.err)
		})
	}
}

func testConfigReconnectPreservesUnsavedEdits(t *testing.T, connErr error) {
	t.Helper()
	ctx := context.Background()
	f := &fakeClient{hasCfg: true, cfg: store.DefaultConfig()}
	f.cfg.Model = "original"
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Model = "unsaved"
	m.cfgDirty = true
	m.SetWindowVisible(true)
	f.cfgErr = connErr
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if freshness, _ := m.configLoadState(); !errors.Is(freshness.err, connErr) {
		t.Fatalf("config connection error was not recorded: %+v", freshness)
	}
	m.syncConfigFormUI()
	m.SetWindowVisible(false)
	f.cfgErr = nil
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if freshness, _ := m.configLoadState(); freshness.err != nil {
		t.Fatalf("config error after reconnect: %v", freshness.err)
	}
	m.syncConfigFormUI()
	if !m.cfgDirty || m.cfgForm.Model != "unsaved" || m.cfgBase.Model != "original" {
		t.Fatalf("reconnect discarded unsaved edits: dirty=%v form=%q baseline=%q", m.cfgDirty, m.cfgForm.Model, m.cfgBase.Model)
	}
}

func TestConfigRecoveryKeepsDirtyFormAndClearsTooltipWarning(t *testing.T) {
	ctx := context.Background()
	f := &fakeClient{status: api.Status{Language: "en"}, hasCfg: true, cfg: store.DefaultConfig()}
	f.cfg.Model = "original"
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Model = "unsaved"
	m.stageConfigEdit()
	m.cfgForm.NewRepoName = "acme/widget"
	m.cfgForm.NewRepoMode = 2
	m.cfgForm.NewPersonLogin = "octocat"
	m.cfgForm.NewPersonModel = "custom-model"
	m.cfgForm.NewProvName = "custom-provider"
	m.cfgForm.NewProvProto = "custom-protocol"
	m.cfgForm.NewProvURL = "https://example.com/v1"
	m.cfgForm.NewProvKeyEnv = "CUSTOM_API_KEY"
	f.cfgErr = errors.New("invalid config")
	if _, err := m.Refresh(ctx); err != nil || !strings.Contains(m.Tooltip(), m.Text("refreshDegraded")) {
		t.Fatalf("config failure not shown in online tooltip: err=%v tip=%q", err, m.Tooltip())
	}
	m.syncConfigFormUI()
	f.cfgErr = nil
	f.cfg.Model = "repaired"
	if _, err := m.Refresh(ctx); err != nil || strings.Contains(m.Tooltip(), m.Text("refreshDegraded")) {
		t.Fatalf("config recovery did not clear tooltip warning: err=%v tip=%q", err, m.Tooltip())
	}
	m.syncConfigFormUI()
	if !m.cfgDirty || m.cfgForm.Model != "unsaved" || m.cfgBase.Model != "original" {
		t.Fatalf("recovery discarded unsaved edits: dirty=%v form=%q baseline=%q", m.cfgDirty, m.cfgForm.Model, m.cfgBase.Model)
	}
	fm := m.cfgForm
	if fm.NewRepoName != "acme/widget" || fm.NewRepoMode != 2 ||
		fm.NewPersonLogin != "octocat" || fm.NewPersonModel != "custom-model" ||
		fm.NewProvName != "custom-provider" || fm.NewProvProto != "custom-protocol" ||
		fm.NewProvURL != "https://example.com/v1" || fm.NewProvKeyEnv != "CUSTOM_API_KEY" {
		t.Fatalf("background recovery discarded add-item drafts: %#v", fm)
	}
}

func TestBackgroundRepairDoesNotReplacePendingRecovery(t *testing.T) {
	ctx := context.Background()
	f := &configReadClient{snapshot: api.ConfigSnapshot{Revision: "original"}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	refresh := func() {
		t.Helper()
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	m.syncConfigFormUI()
	// With no staged changes the latest healthy recovery should be applied.

	f.snapshot.Revision = ""
	f.err = errors.New("read failed")
	refresh()
	f.snapshot = api.ConfigSnapshot{Config: store.Config{Model: "recovered"}, Revision: "recovered"}
	f.err = nil
	refresh()
	f.snapshot = api.ConfigSnapshot{Config: store.Config{Model: "latest"}, Revision: "latest"}
	refresh()
	f.snapshot = api.ConfigSnapshot{Config: store.Config{Model: "corrupt"}, Revision: "corrupt"}
	f.err = &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}
	refresh()

	m.syncConfigFormUI()
	if m.cfgForm.Model != "latest" || m.cfgRevision != "latest" || m.cfgRecovery {
		t.Fatalf("did not apply the latest healthy recovery: model=%q revision=%q repair=%v", m.cfgForm.Model, m.cfgRevision, m.cfgRecovery)
	}
	if m.configLoadError() != f.err || m.canRepairConfigForm() {
		t.Fatal("the latest read error must still be visible without treating the recovered form as a repair form")
	}
}

func TestConfigLoadFailureStaleSnapshotAndRecovery(t *testing.T) {
	ctx := context.Background()
	loadErr := errors.New("invalid config JSON")
	cfg := store.DefaultConfig()
	cfg.Model = "last-good"
	f := &fakeClient{status: api.Status{Language: "en"}, cfg: cfg, hasCfg: true, cfgErr: loadErr}
	m := NewModel(f)
	m.SetWindowVisible(true)

	freshness, path := m.configLoadState()
	if freshness.err != nil || path != "" {
		t.Fatalf("before load: path=%q freshness=%+v", path, freshness)
	}

	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, _, online := m.Snapshot()
	freshness, path = m.configLoadState()
	if ready, _ := m.syncConfigFormUI(); ready || !online || path != "/tmp/margo/config.json" || m.panelWarning("navConfig", freshness) != fmt.Sprintf(m.Text("refreshUnavailable"), m.Text("navConfig"), "invalid config JSON") {
		t.Fatalf("first failure: ready=%v online=%v path=%q freshness=%+v", ready, online, path, freshness)
	}
	for _, page := range []int{PageConfig, PageRepos} {
		m.SetActivePage(page)
		_ = ui.Render(m.View, 1180, 760, 1)
	}

	f.cfgErr = nil
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	freshness, _ = m.configLoadState()
	lastSuccess := freshness.lastSuccess
	if ready, _ := m.syncConfigFormUI(); !ready || freshness.err != nil || lastSuccess.IsZero() {
		t.Fatalf("successful load: ready=%v freshness=%+v", ready, freshness)
	}

	f.cfg.Model = "repaired"
	f.cfgErr = loadErr
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	freshness, path = m.configLoadState()
	snap, _ := m.ConfigAndMetrics()
	if ready, _ := m.syncConfigFormUI(); !ready || freshness.err != loadErr || freshness.lastSuccess != lastSuccess || path == "" || snap.Config.Model != "last-good" {
		t.Fatalf("late failure: ready=%v path=%q freshness=%+v model=%q", ready, path, freshness, snap.Config.Model)
	}
	if got := m.panelWarning("navConfig", freshness); !strings.HasPrefix(got, m.Text("navConfig")+" stale") {
		t.Fatalf("stale warning: %q", got)
	}
	if err := m.prepareConfigSave(snap.Config, snap.Revision)(ctx); !errors.Is(err, loadErr) || f.cfg.Model != "repaired" {
		t.Fatalf("stale save: error=%v persisted model=%q", err, f.cfg.Model)
	}
	for _, page := range []int{PageConfig, PageRepos} {
		m.SetActivePage(page)
		_ = ui.Render(m.View, 1180, 760, 1)
	}

	f.cfgErr = nil
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	freshness, _ = m.configLoadState()
	snap, _ = m.ConfigAndMetrics()
	if m.panelWarning("navConfig", freshness) != "" || snap.Config.Model != "repaired" {
		t.Fatalf("retry recovery: freshness=%+v model=%q", freshness, snap.Config.Model)
	}

	f.statusErr = api.ErrNotRunning
	if _, err := m.Refresh(ctx); !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("failed connection: %v", err)
	}
	freshness, path = m.configLoadState()
	if freshness.err != api.ErrNotRunning || path == "" {
		t.Fatalf("failed connection did not mark config stale: path=%q freshness=%+v", path, freshness)
	}
}

func TestViewRenderStates(t *testing.T) {
	d := draft("d1")
	d.Rechecks = []finding.Recheck{{ID: "b", Status: finding.RecheckResolved, Title: "bug", Note: "fixed"}}
	view := testPRView("o/r", 7)
	view.Title = "t"
	f := &fakeClient{status: api.Status{Language: "zh", Version: "v"}, drafts: []store.Draft{d}, prs: []engine.PRView{view}}
	m := NewModel(f)
	_ = ui.Render(m.View, 900, 600, 1)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select("o/r", 7)
	_ = ui.Render(m.View, 900, 600, 1)
	m.SetDropped("d1", "b", true)
	if err := m.PreparePublish(context.Background(), "d1"); err != nil {
		t.Fatal(err)
	}
	_ = ui.Render(m.View, 900, 600, 1)
}

func TestServiceBuildLabelAndUpgradeWarning(t *testing.T) {
	m := &Model{}
	legacy := api.Status{Version: "0.1.0"}
	if got := m.serviceBuildLabel(legacy); got != "0.1.0" {
		t.Fatalf("legacy service build label = %q", got)
	}
	if got := m.serviceVersionWarning(legacy); !strings.Contains(got, "重启服务") {
		t.Fatalf("legacy service warning = %q", got)
	}
	v2 := api.Status{Version: "v2.0.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	if want := fmt.Sprintf("v2.0.0 · API v%d", api.APIVersion); m.serviceBuildLabel(v2) != want {
		t.Fatalf("v2 service build label = %q, want %q", m.serviceBuildLabel(v2), want)
	}
	if got := m.serviceVersionWarning(v2); got != "" {
		t.Fatalf("v2 service warning = %q, want empty", got)
	}
}

func TestDaemonHealthStatusState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		health *api.DaemonHealth
		online bool
		key    string
		pulse  bool
	}{
		{"legacy pause", nil, true, "paused", false},
		{"starting", &api.DaemonHealth{Readiness: api.DaemonStarting}, true, "daemonStarting", true},
		{"unknown readiness", &api.DaemonHealth{Readiness: "future"}, true, "daemonStarting", true},
		{"recovery failed", &api.DaemonHealth{Readiness: api.DaemonRecoveryFailed}, true, "serviceRecoveryFailed", true},
		{"discovery pause with running jobs", &api.DaemonHealth{Readiness: api.DaemonReady, DiscoveryPaused: true}, true, "online", true},
		{"offline with old snapshot", &api.DaemonHealth{Readiness: api.DaemonStarting}, false, "offline", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := api.Status{Paused: true, Health: tc.health}
			if key, pulse := statusServiceState(status, tc.online, "offline", true, true); key != tc.key || pulse != tc.pulse {
				t.Fatalf("status state = %q, pulse = %v; want %q, %v", key, pulse, tc.key, tc.pulse)
			}
		})
	}
	status := api.Status{Language: "en", Paused: true, Health: &api.DaemonHealth{Readiness: api.DaemonReady, DiscoveryPaused: true}}
	f := &fakeClient{status: status, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := m.discoveryHealthLabels(status.Health); !reflect.DeepEqual(got, []string{"Discovery paused", "No successful poll yet"}) {
		t.Fatalf("initial health labels = %v", got)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	reset := now.Add(time.Hour)
	status.Health.LastSuccessfulPollAt = &now
	status.Health.PollSummary = &api.PollSummary{FailedOwners: 1, FailedRepos: 2, SkippedRepos: 3, RateLimited: true, RateLimitResetAt: &reset}
	want := []string{"Discovery paused", "GitHub limit reset " + statusLocalTime(reset), "1 failed owner, 2 failed repos, 3 skipped repos", "Last poll " + statusLocalTime(now)}
	if got := m.discoveryHealthLabels(status.Health); !reflect.DeepEqual(got, want) {
		t.Fatalf("degraded health labels = %v, want %v", got, want)
	}
	status.Health.PollSummary = &api.PollSummary{FailureKind: "open_pulls"}
	want = []string{"Discovery paused", "Could not read open pull requests", "Last poll " + statusLocalTime(now)}
	if got := m.discoveryHealthLabels(status.Health); !reflect.DeepEqual(got, want) {
		t.Fatalf("open-pull DB failure labels = %v, want %v", got, want)
	}
	status.Health.PollSummary = &api.PollSummary{FailureKind: "timeout"}
	want = []string{"Discovery paused", "Poll timed out before completion", "Last poll " + statusLocalTime(now)}
	if got := m.discoveryHealthLabels(status.Health); !reflect.DeepEqual(got, want) {
		t.Fatalf("poll timeout labels = %v, want %v", got, want)
	}
	_ = ui.Render(m.View, 900, 600, 1)
}

func TestClosedTrayDaemonHealth(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	reset := now.Add(time.Hour)
	issue := &api.PollSummary{FailedRepos: 2, SkippedRepos: 3, RateLimited: true, RateLimitResetAt: &reset}
	counts := "Margo: 1 running, 0 queued, 0 need attention"
	for _, tc := range []struct {
		name   string
		health *api.DaemonHealth
		state  State
		tip    []string
	}{
		{"legacy", nil, StateBusy, []string{counts}},
		{"starting", &api.DaemonHealth{Readiness: api.DaemonStarting}, StateOffline, []string{"Daemon not ready", counts, "No successful poll yet"}},
		{"unknown", &api.DaemonHealth{Readiness: "future"}, StateOffline, []string{"Daemon not ready", counts, "No successful poll yet"}},
		{"recovery failed", &api.DaemonHealth{Readiness: api.DaemonRecoveryFailed, DiscoveryPaused: true}, StateError, []string{"JOB RECOVERY FAILED", counts, "Discovery paused", "No successful poll yet"}},
		{"ready and paused", &api.DaemonHealth{Readiness: api.DaemonReady, DiscoveryPaused: true, LastSuccessfulPollAt: &now}, StateBusy, []string{counts, "Discovery paused", "Last poll " + statusLocalTime(now)}},
		{"ready with poll issues", &api.DaemonHealth{Readiness: api.DaemonReady, LastSuccessfulPollAt: &now, PollSummary: issue}, StateBusy, []string{
			counts,
			"GitHub limit reset " + statusLocalTime(reset),
			"2 failed repos, 3 skipped repos",
			"Last poll " + statusLocalTime(now),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClient{status: api.Status{Language: "en", Health: tc.health}, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
			m := NewModel(f)
			m.SetWindowVisible(false)
			if _, err := m.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := m.TrayState(); got != tc.state {
				t.Fatalf("tray state = %v, want %v", got, tc.state)
			}
			got := strings.Split(m.Tooltip(), "\n")
			if len(got) < len(tc.tip) || !reflect.DeepEqual(got[:len(tc.tip)], tc.tip) {
				t.Fatalf("tooltip = %q, want prefix %q", got, tc.tip)
			}
		})
	}
}

func TestDaemonTooltipFitsCriticalLinesWithinWindowsLimit(t *testing.T) {
	now := time.Date(2026, 1, 1, 16, 30, 45, 0, time.FixedZone("UTC+8", 8*60*60))
	reset := now.Add(time.Hour)
	health := &api.DaemonHealth{
		Readiness: api.DaemonRecoveryFailed, DiscoveryPaused: true, LastSuccessfulPollAt: &now,
		PollSummary: &api.PollSummary{SkippedRepos: 3, RateLimited: true, RateLimitResetAt: &reset},
	}
	f := &fakeClient{status: api.Status{Language: "en", Health: health}, attempts: []engine.AttemptView{testRunningAttempt("1", "o/r", 7)}}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	units := utf16.Encode([]rune(m.Tooltip()))
	if len(units) <= 127 {
		t.Fatalf("fixture no longer exercises tooltip truncation: %q", m.Tooltip())
	}
	truncated := string(utf16.Decode(units[:127]))
	for _, want := range []string{"JOB RECOVERY FAILED", "Margo: 1 running, 0 queued, 0 need attention", "Discovery paused", "GitHub limit reset " + statusLocalTime(reset)} {
		if !strings.Contains(truncated, want) {
			t.Errorf("Windows tooltip %q missing %q", truncated, want)
		}
	}
}

func TestServiceVersionWarningDistinguishesLegacyAndUnreportedBuilds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status api.Status
		want   string
	}{
		{"en legacy v2", api.Status{Language: "en", Version: "0.1.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, "The running service build (0.1.0) predates this release. Restart the service with the updated binary."},
		{"en unreported v2", api.Status{Language: "en", Version: "", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, "The running service does not report its build. Restart the service with the updated binary."},
		{"en pre-v2 master", api.Status{Language: "en", Version: "git-0123456789ab"}, "The running service uses an older API or state format. Back up the state directory before restarting with the updated binary."},
		{"en newer api", api.Status{Language: "en", Version: "v3.0.0", APIVersion: api.APIVersion + 1, FormatVersion: state.FormatVersion}, "The running service uses a newer API or state format than this tray supports. Update the tray and restart the service with a matching build."},
		{"zh legacy v2", api.Status{Language: "zh", Version: "0.1.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, "运行中的服务构建版本（0.1.0）早于此发行版。请使用更新后的程序重启服务。"},
		{"zh unreported v2", api.Status{Language: "zh", Version: "", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}, "运行中的服务未报告构建版本。请使用更新后的程序重启服务。"},
		{"zh pre-v2 master", api.Status{Language: "zh", Version: "git-0123456789ab"}, "运行中的服务使用的是旧版 API 或状态格式。请先备份状态目录，再用更新后的程序重启服务。"},
		{"zh newer api", api.Status{Language: "zh", Version: "v3.0.0", APIVersion: api.APIVersion + 1, FormatVersion: state.FormatVersion}, "运行中的服务使用了比当前托盘更新的 API 或状态格式。请更新托盘，并使用匹配的版本重启服务。"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := &Model{status: tc.status}
			if got := m.serviceVersionWarning(tc.status); got != tc.want {
				t.Errorf("service warning = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestViewFourStagePagesSubpagesAndThemes(t *testing.T) {
	now := time.Now()
	d := draft("d1")
	d.FullReason = "base changed"
	d.Findings[0].Path = "internal/tray/view.go"
	d.Findings[0].StartLine = 10
	d.Findings[0].EndLine = 25
	d.Findings[0].Severity = finding.SeverityError
	d.Findings[0].Scenario = "When user clicks publish twice"
	d.Findings[0].Evidence = []finding.Ref{{Path: "internal/tray/view.go", StartLine: 12, EndLine: 18, Note: "missing guard"}}
	d.Findings[0].Example = "if busy { return }"
	d.Findings[0].Fix = "Disable button while publishing"
	d.Rechecks = []finding.Recheck{{ID: "r1", Status: finding.RecheckResolved, Title: "race fixed", Note: "verified"}}

	st := api.Status{
		Language: "zh",
		Version:  "v0.1.0",
		Attempts: map[string]int{state.OutcomeFailed: 1},
	}
	st.Watch.Hour = 3
	st.Watch.HourLimit = 10
	st.Watch.Day = 12
	st.Watch.DayLimit = 40

	baseCfg := store.DefaultConfig()
	baseCfg.Model = "auto/grok-4.7"
	baseCfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true}}
	baseCfg.Providers = []store.ProviderConfig{{Name: "magpie", Protocol: "openai-responses", BaseURL: "http://127.0.0.1:3425/v1"}}
	baseCfg.People = []store.PersonConfig{{Login: "alice", Model: "claude-sonnet-4"}}

	running10 := testRunningAttempt("10", "o/r", 7)
	running10.Stage = "survey"
	running10.StartedAt = now
	failed11 := testAttempt("11", "o/r", 8, state.OutcomeFailed)
	failed11.Error = "rate limit exceeded"
	failed11.StartedAt = now
	done12 := testAttempt("12", "o/r", 7, state.OutcomeSucceeded)
	done12.Publish = &state.Publication{Status: "failed", Error: "GitHub returned 500", Warnings: []string{"Retry with: margo post d1"}}
	view7 := testPRView("o/r", 7)
	view7.Title = "Refactor tray UI"
	view7.Author = "alice"
	view7.HTMLURL = "https://github.com/o/r/pull/7"
	view7.Running = &running10
	view7.Last = &done12
	view8 := testPRView("o/r", 8)
	view8.Title = "Fix retry loop"
	view8.Author = "bob"
	view8.Last = &failed11
	viewManual := testPRView("m/m", 2)
	viewManual.Title = "Manual PR"
	viewManual.Author = "carol"
	viewManual.Eligible = false
	f := &fakeClient{
		status:   st,
		cfg:      baseCfg,
		hasCfg:   true,
		attempts: []engine.AttemptView{done12, failed11, running10},
		prs:      []engine.PRView{view7, view8, viewManual},
		drafts:   []store.Draft{d},
		metrics: api.Metrics{
			TotalJobs:      5,
			DoneJobs:       4,
			ErrorJobs:      1,
			Usage:          llm.Usage{UncachedInput: 1200, CacheRead: 4800, Output: 600, Reasoning: 150},
			CacheHitRate:   0.8,
			AvgDurationSec: 38.5,
			AvgTokSec:      64.2,
			ByModel:        []api.ModelMetrics{{Model: "auto/grok-4.7", Runs: 4, Usage: llm.Usage{CacheRead: 4800, Output: 600}, CacheHitRate: 0.8}},
			ByRepo:         []api.RepoMetrics{{Repo: "o/r", Runs: 4, Usage: llm.Usage{CacheRead: 4800, Output: 600}, AvgDuration: 38.5}},
			Recent:         []api.RunMetric{{AttemptID: "a9", Repo: "o/r", Number: 7, Model: "auto/grok-4.7", Status: "done", DurationSec: 38.5, Usage: llm.Usage{CacheRead: 4800, Output: 600}}},
		},
	}
	m := NewModel(f)
	if m.ActivePage() != PageWorkbench {
		t.Fatalf("expected default PageWorkbench, got %d", m.ActivePage())
	}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select("o/r", 7)
	m.SetExpanded("b", true)
	m.SetDropped("d1", "s", true)

	img := ui.Render(m.View, 1180, 760, 1)
	if img.Bounds().Dx() != 1180 || img.Bounds().Dy() != 760 {
		t.Fatalf("unexpected render bounds %v", img.Bounds())
	}

	for _, mode := range []int{1, 2} {
		m.themeMode = mode
		for page := PageWorkbench; page <= PageConfig; page++ {
			m.SetActivePage(page)
			if page == PageConfig {
				for sub := ConfigSubModel; sub <= ConfigSubUI; sub++ {
					m.SetConfigSubPage(sub)
					_ = ui.Render(m.View, 1180, 760, 1)
				}
			} else {
				_ = ui.Render(m.View, 1180, 760, 1)
			}
		}
	}

	m.JumpToLimits()
	if m.ActivePage() != PageConfig || m.ConfigSubPage() != ConfigSubPolling {
		t.Fatalf("JumpToLimits landed on page=%d sub=%d", m.ActivePage(), m.ConfigSubPage())
	}
	m.JumpToPR("o/r", 8)
	if m.ActivePage() != PageWorkbench || m.WBMode() != wbModePRs {
		t.Fatalf("JumpToPR landed on page=%d mode=%d", m.ActivePage(), m.WBMode())
	}

	m.SetActivePage(PageRuns)
	m.enqueueAdvOpen = true
	for qf := 0; qf <= queueFilterHistory; qf++ {
		m.queueFilter = qf
		_ = ui.Render(m.View, 1180, 760, 1)
	}
	m.SetActivePage(PageWorkbench)
	m.SetWBMode(wbModePRs)
	m.enqueueAdvOpen = false

	m.sidebarWidth = 180
	_ = ui.Render(m.View, 1180, 760, 1)
	if m.sidebarWidth != 240 {
		t.Fatalf("expected sidebarWidth clamped to 240, got %v", m.sidebarWidth)
	}

	for tab := 0; tab < 4; tab++ {
		m.filterTab = tab
		_ = ui.Render(m.View, 1180, 760, 1)
	}
	m.filterTab = 0
	m.searchQuery = "nonexistent-pr"
	_ = ui.Render(m.View, 1180, 760, 1)
	m.searchQuery = "o/r#7"
	if got := m.filteredGroups(m.Groups()); len(got) != 1 || len(got[0].Items) != 1 {
		t.Fatalf("expected o/r#7 search match, got %#v", got)
	}
}

type revisionClient struct {
	fakeClient
	revision string
	saving   chan struct{}
	proceed  chan struct{}
}

func (f *revisionClient) SaveConfig(_ context.Context, cfg store.Config, revision string) (api.ConfigSnapshot, error) {
	if f.saving != nil {
		close(f.saving)
		<-f.proceed
		f.saving = nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if revision != f.revision {
		return api.ConfigSnapshot{}, store.ErrConfigConflict
	}
	f.revision = cfg.Model
	f.cfg = cfg
	return api.ConfigSnapshot{Config: cfg, Revision: f.revision}, nil
}

func (f *revisionClient) Config(context.Context) (api.ConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return api.ConfigSnapshot{Config: f.cfg, Revision: f.revision}, nil
}

func (f *fakeClient) cfgSnapshot() store.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg
}

func (f *fakeClient) actionOrderSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actionOrder...)
}

func (f *fakeClient) probeCallsSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.probeCalls...)
}

func (f *fakeClient) providerKeySnapshot(name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providerKeys[name]
}

func TestConfigSaveDoesNotChainAcrossRefreshedForm(t *testing.T) {
	ctx := context.Background()
	initial := store.Config{Model: "initial"}
	f := &revisionClient{fakeClient: fakeClient{cfg: initial}, revision: "initial"}
	m := NewModel(f)
	m.SetWindowVisible(true)
	refreshForm := func() {
		t.Helper()
		if _, err := m.Refresh(ctx); err != nil {
			t.Fatal(err)
		}
		m.syncConfigFormUI()
	}
	refreshForm()
	newer := store.Config{Model: "newer", Watch: store.WatchConfig{AutoPost: true}}
	if err := m.prepareConfigSave(newer, m.cfgRevision)(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	f.cfg, f.revision = initial, "initial"
	refreshForm()
	if m.cfgRevision != "initial" || m.cfgForm.WatchAutoPost {
		t.Fatal("background refresh did not adopt the restored config")
	}
	f.cfg, f.revision = newer, "newer"
	edited := initial
	edited.Model = "edited"
	if err := m.prepareConfigSave(edited, m.cfgRevision)(ctx); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("save from a restored form: got %v, want conflict", err)
	}
	if f.revision != "newer" || !f.cfg.Watch.AutoPost {
		t.Fatal("save from a restored form overwrote the newer config")
	}
}

func TestConsecutiveConfigSavesUsePreviousLocalRevision(t *testing.T) {
	saving, proceed := make(chan struct{}), make(chan struct{})
	f := &revisionClient{revision: "initial", saving: saving, proceed: proceed}
	m := NewModel(f)
	ctx := context.Background()
	first := m.prepareConfigSave(store.Config{Model: "first"}, "initial")
	done := make(chan error, 1)
	go func() { done <- first(ctx) }()
	<-saving
	second := m.prepareConfigSave(store.Config{Model: "second"}, "initial")
	close(proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); saved != "" {
		t.Fatalf("first save published a form reset while the second was pending")
	}
	if err := second(ctx); err != nil || f.cfg.Model != "second" {
		t.Fatalf("second save: model %q, %v", f.cfg.Model, err)
	}
	f.revision = "external"
	third := m.prepareConfigSave(store.Config{Model: "third"}, "second")
	if err := third(ctx); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("external edit was not detected: %v", err)
	}
}

func TestDelayedConfigSaveKeepsNewerEdits(t *testing.T) {
	ctx := context.Background()
	saving, proceed := make(chan struct{}), make(chan struct{})
	initial := store.Config{Model: "initial"}
	f := &revisionClient{cfg: initial, revision: "initial", saving: saving, proceed: proceed}
	m := NewModel(f)
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.Model = "submitted"
	m.markConfigEdited()
	next, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	save := m.prepareConfigSave(next, m.cfgRevision)
	done := make(chan error, 1)
	go func() { done <- save(ctx) }()
	<-saving
	m.cfgForm.Model = "newer edit"
	m.markConfigEdited()
	close(proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); saved != "" || !m.cfgDirty || m.cfgForm.Model != "newer edit" {
		t.Fatalf("delayed response: saved=%q dirty=%v model=%q", saved, m.cfgDirty, m.cfgForm.Model)
	}
	if m.cfgRevision != "submitted" || m.cfgBase.Model != "submitted" {
		t.Fatalf("form base was not advanced to the successful save: revision=%q model=%q", m.cfgRevision, m.cfgBase.Model)
	}
	next, err = m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareConfigSave(next, m.cfgRevision)(ctx); err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); saved != "configSaved" || m.cfgDirty || f.cfg.Model != "newer edit" {
		t.Fatalf("second save: saved=%q dirty=%v persisted=%q", saved, m.cfgDirty, f.cfg.Model)
	}
}

func TestConfigReloadConfirmation(t *testing.T) {
	f := &revisionClient{cfg: store.Config{Model: "saved"}, revision: "saved"}
	m := NewModel(f)
	ctx := context.Background()
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	m.cfgForm.NewProvName = "editing"
	m.markConfigEdited()
	if action := m.requestConfigReload(); action != nil || !m.confirmReload {
		t.Fatalf("dirty reload action=%v confirm=%v, want no action and confirmation", action != nil, m.confirmReload)
	}
	m.confirmReload = false
	if action := m.requestConfigReload(); action != nil || !m.confirmReload {
		t.Fatal("dirty provider draft did not require confirmation")
	}
}
func TestConfigConfirmationsDoNotReplaceEachOther(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.markConfigEdited()
	m.requestConfigReload()
	if action := m.prepareAutoPostConfirmation(); action != nil || m.confirmAutoPost != nil || !m.confirmReload {
		t.Fatal("auto-post request replaced a reload confirmation")
	}

	m.confirmReload = false
	if action := m.prepareAutoPostConfirmation(); action == nil {
		t.Fatal("auto-post confirmation did not open")
	}
	confirmation := m.confirmAutoPost
	if action := m.requestConfigReload(); action != nil || m.confirmReload || m.confirmAutoPost != confirmation {
		t.Fatal("reload request replaced an auto-post confirmation")
	}
}

func TestConfigReloadKeepsEditsAfterConfirmation(t *testing.T) {
	f := &revisionClient{cfg: store.Config{Model: "saved"}, revision: "saved"}
	m := NewModel(f)
	reload := m.requestConfigReload()
	if reload == nil {
		t.Fatal("clean reload unexpectedly asked for confirmation")
	}
	m.cfgForm.Model = "new edit"
	m.markConfigEdited()
	if err := reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); !m.cfgDirty || m.cfgForm.Model != "new edit" || saved != "" {
		t.Fatalf("reload after later edit: saved=%q dirty=%v model=%q", saved, m.cfgDirty, m.cfgForm.Model)
	}
}

func TestConfigReloadAdvancesRevisionAfterUnconsumedSave(t *testing.T) {
	ctx := context.Background()
	f := &revisionClient{cfg: store.Config{Model: "original"}, revision: "original"}
	m := NewModel(f)
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()

	m.cfgForm.Model = "submitted"
	m.markConfigEdited()
	save := m.prepareConfigSave(store.Config{Model: "submitted"}, m.cfgRevision)
	m.requestConfigReload()
	if !m.confirmReload {
		t.Fatal("reload did not ask for confirmation")
	}
	reload := m.prepareConfigReload()
	if err := save(ctx); err != nil {
		t.Fatal(err)
	}
	m.cfgForm.Model = "newer"
	m.markConfigEdited()
	if err := reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); saved != "" || !m.cfgDirty || m.cfgForm.Model != "newer" {
		t.Fatalf("reload replaced newer edits: saved=%q dirty=%v model=%q", saved, m.cfgDirty, m.cfgForm.Model)
	}
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareConfigSave(cfg, m.cfgRevision)(ctx); err != nil {
		t.Fatalf("saving after reload with retained edits: %v", err)
	}
	if m.cfgBase.Model != "submitted" || f.cfg.Model != "newer" {
		t.Fatalf("base=%q persisted=%q; want submitted base and newer persisted", m.cfgBase.Model, f.cfg.Model)
	}
}

func TestConfigReloadDoesNotRebaseNewerEditsOntoExternalChange(t *testing.T) {
	ctx := context.Background()
	f := &revisionClient{cfg: store.Config{Model: "original"}, revision: "original"}
	m := NewModel(f)
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()

	m.cfgForm.Model = "submitted"
	m.markConfigEdited()
	save := m.prepareConfigSave(store.Config{Model: "submitted"}, m.cfgRevision)
	reload := m.prepareConfigReload()
	if err := save(ctx); err != nil {
		t.Fatal(err)
	}
	f.cfg.Watch.AutoPost = true
	f.revision = "external"
	m.cfgForm.Model = "newer"
	m.markConfigEdited()
	if err := reload(ctx); err != nil {
		t.Fatal(err)
	}
	if _, saved := m.syncConfigFormUI(); saved != "" || !m.cfgDirty || m.cfgForm.Model != "newer" || m.cfgForm.WatchAutoPost {
		t.Fatalf("form changed after external reload: saved=%q dirty=%v model=%q auto-post=%v",
			saved, m.cfgDirty, m.cfgForm.Model, m.cfgForm.WatchAutoPost)
	}
	if m.cfgRevision != "original" || m.cfgBase.Model != "original" {
		t.Fatalf("external read advanced the retained form: revision=%q base=%q", m.cfgRevision, m.cfgBase.Model)
	}
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.prepareConfigSave(cfg, m.cfgRevision)(ctx); !errors.Is(err, store.ErrConfigConflict) {
		t.Fatalf("save after external change: got %v, want conflict", err)
	}
	if f.revision != "external" || f.cfg.Model != "submitted" || !f.cfg.Watch.AutoPost {
		t.Fatalf("save modified the external config: revision=%q model=%q auto-post=%v",
			f.revision, f.cfg.Model, f.cfg.Watch.AutoPost)
	}
}

func TestStaleConfigReloadDoesNotInstallRepairState(t *testing.T) {
	ctx := context.Background()
	f := &configReadClient{snapshot: api.ConfigSnapshot{Config: store.Config{Model: "original"}, Revision: "original"}}
	m := NewModel(f)
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()

	reload := m.prepareConfigReload()
	m.cfgForm.Model = "newer"
	m.markConfigEdited()
	f.snapshot = api.ConfigSnapshot{Config: store.Config{Model: "corrupt"}, Revision: "corrupt"}
	f.err = &api.Error{Status: http.StatusBadRequest, Message: "invalid idle_timeout"}
	if err := reload(ctx); !errors.Is(err, f.err) {
		t.Fatalf("reload error = %v, want %v", err, f.err)
	}
	m.syncConfigFormUI()
	if m.cfgRevision != "original" || m.cfgRecovery || m.cfgBase.Model != "original" ||
		!m.cfgDirty || m.cfgForm.Model != "newer" || m.canRepairConfigForm() {
		t.Fatalf("stale repair reload: revision=%q recovery=%v base=%q dirty=%v model=%q",
			m.cfgRevision, m.cfgRecovery, m.cfgBase.Model, m.cfgDirty, m.cfgForm.Model)
	}
	if err := m.prepareConfigSave(store.Config{Model: "newer"}, m.cfgRevision)(ctx); !errors.Is(err, f.err) {
		t.Fatalf("retained form must not be allowed to repair the file: %v", err)
	}
}

func TestAutoPostConfirmation(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Who = "requested"
	cfg.Watch.Owners = []string{"discover-org"}
	cfg.Repos = []store.RepoConfig{
		{Name: "team/watched", Watch: true},
		{Name: "other/unwatched"},
		{Name: "discover-org/unchecked"},
	}
	f := &fakeClient{cfg: cfg, hasCfg: true, githubLogin: "service-bot", status: api.Status{Language: "en"}}
	f.inventory = &api.WatchInventory{State: "complete", InventoryVersion: "a", ConfigRevision: "current", Login: "service-bot", Repos: []api.WatchRepo{{Name: "team/watched", InScope: true}}}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPublish)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 1)
	m.Redraw = func() { redraw <- struct{}{} }
	tester := ui.NewTester(m.View, 1180, 760)
	wait := func() {
		t.Helper()
		select {
		case <-redraw:
		case <-time.After(time.Second):
			t.Fatal("action did not finish")
		}
		tester.Frame()
	}
	click := func(key string) {
		t.Helper()
		if err := tester.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
	}
	click("cfgAutoPost")
	wait()
	for _, label := range []string{"@service-bot", "team/watched", "discover-org", m.Text("ruleActiveSummary"), m.Text("cfgAutoPostWarning"), m.Text("cfgAutoPostDiscovered"), m.Text("cfgAutoPostExisting")} {
		if !tester.HasText(label) {
			t.Errorf("missing confirmation detail %q", label)
		}
	}
	if tester.HasText("other/unwatched") || m.cfgForm.WatchAutoPost || f.cfg.Watch.AutoPost {
		t.Fatal("prompt included an unwatched repo or enabled auto-post without confirmation")
	}
	click("cancel")
	if m.cfgForm.WatchAutoPost || f.cfg.Watch.AutoPost || m.confirmAutoPost != nil {
		t.Fatal("cancel changed auto-post or kept the prompt open")
	}
	click("cfgAutoPost")
	wait()
	click("cfgAutoPostEnable")
	wait()
	if !m.cfgForm.WatchAutoPost || !f.cfg.Watch.AutoPost {
		t.Fatal("confirm did not save auto-post")
	}
	click("cfgAutoPost")
	if m.cfgForm.WatchAutoPost || !f.cfg.Watch.AutoPost || m.confirmAutoPost != nil || !tester.HasText(m.Text("cfgAutoPostPendingOff")) {
		t.Fatal("disabling auto-post should stage a change and clearly indicate it is still on")
	}
	click("cfgApplyChanges")
	wait()
	if f.cfg.Watch.AutoPost {
		t.Fatal("applying the staged change did not disable auto-post")
	}
	f.saveErr = errors.New("settings save rejected")
	click("cfgAutoPost")
	wait()
	click("cfgAutoPostEnable")
	wait()
	if m.cfgForm.WatchAutoPost || f.cfg.Watch.AutoPost || !tester.HasText(f.saveErr.Error()) {
		t.Fatal("a failed save should leave auto-post off and display the reason")
	}
	click("cancel")
	m.cfgForm.Concurrency = "5"
	m.stageConfigEdit()
	tester.Frame()
	if m.configApplyError() != nil || m.ActionError() != nil || !tester.HasText(m.Text("cfgPendingChanges")) {
		t.Fatal("cancelled auto-post failure leaked into the settings draft")
	}
	m.cfgForm.Concurrency = intToStr(m.cfgBase.Concurrency)
	m.stageConfigEdit()
	tester.Frame()
	f.identityErr = errors.New("could not verify identity")
	click("cfgAutoPost")
	wait()
	_, enableVisible := tester.Find(m.Text("cfgAutoPostEnable"))
	if !tester.HasText(m.Text("cfgIdentityUnavailable")) || enableVisible || f.cfg.Watch.AutoPost {
		t.Fatal("auto-post prompt did not fail closed for an unavailable identity")
	}
}

func TestEnableAutoPostKeepsNewerEdits(t *testing.T) {
	ctx := context.Background()
	saving, proceed := make(chan struct{}), make(chan struct{})
	f := &revisionClient{
		fakeClient: fakeClient{cfg: func() store.Config { cfg := store.DefaultConfig(); cfg.Model = "initial"; return cfg }(), githubLogin: "service-bot"},
		revision:   "initial",
		saving:     saving,
		proceed:    proceed,
	}
	f.inventory = &api.WatchInventory{State: "complete", InventoryVersion: "a", ConfigRevision: "initial", Login: "service-bot"}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	if err := m.prepareConfigReload()(ctx); err != nil {
		t.Fatal(err)
	}
	m.syncConfigFormUI()
	if err := m.prepareAutoPostConfirmation()(ctx); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 8)
	m.Redraw = func() { redraw <- struct{}{} }
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("save did not reach the expected state")
		}
	}
	m.enableAutoPost()
	wait(saving)
	m.cfgForm.WatchOwners = "newer-edit"
	m.markConfigEdited()
	close(proceed)
	wait(redraw)
	_ = ui.Render(m.View, 1180, 760, 1)
	persisted := f.cfgSnapshot()
	if !m.cfgForm.WatchAutoPost || !persisted.Watch.AutoPost || m.confirmAutoPost != nil ||
		m.cfgForm.WatchOwners != "newer-edit" || !m.cfgDirty || m.cfgSavedKey != "" {
		t.Fatalf("enable did not reconcile with the newer edit: form=%+v persisted auto-post=%v dirty=%v saved=%q",
			m.cfgForm, persisted.Watch.AutoPost, m.cfgDirty, m.cfgSavedKey)
	}
	m.saveForm()
	waitPhaseB(t, func() bool { return m.autoPostState().done })
	if len(f.cfgSnapshot().Watch.Owners) != 0 {
		t.Fatal("owner expansion bypassed confirmation")
	}
	m.enableAutoPost()
	waitPhaseB(t, func() bool { return m.autoPostState().enableDone })
	if err := m.autoPostState().enableErr; err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for len(f.cfgSnapshot().Watch.Owners) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	persisted = f.cfgSnapshot()
	if !persisted.Watch.AutoPost || len(persisted.Watch.Owners) == 0 || persisted.Watch.Owners[0] != "newer-edit" {
		t.Fatalf("subsequent explicit apply persisted auto-post=%v owners=%v", persisted.Watch.AutoPost, persisted.Watch.Owners)
	}
}

func TestEnableAutoPostBlockedByUnavailableConfig(t *testing.T) {
	for _, tt := range []struct {
		name     string
		recovery bool
		dirty    bool
		errorKey string
	}{
		{name: "recovery", recovery: true, errorKey: "cfgAutoPostRecovery"},
		{name: "unapplied changes", dirty: true, errorKey: "cfgAutoPostApplyFirst"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeClient{githubLogin: "octocat", inventory: &api.WatchInventory{State: "complete", InventoryVersion: "a", ConfigRevision: "current", Login: "octocat"}}
			m := NewModel(f)
			m.cfgRevision = "current"
			m.cfgForm.Repos = []store.RepoConfig{{Name: "acme/app", Watch: true}}
			m.cfgRecovery = tt.recovery
			m.cfgDirty = tt.dirty
			if err := m.prepareAutoPostConfirmation()(context.Background()); err != nil {
				t.Fatal(err)
			}
			m.enableAutoPost()
			if m.cfgForm.WatchAutoPost || m.cfgSaveSeq != 0 {
				t.Fatal("blocked confirmation enabled auto-post or submitted a save")
			}
			if got := m.autoPostState().enableErr; got == nil || got.Error() != m.Text(tt.errorKey) {
				t.Fatalf("blocked confirmation error: %v, want %q", got, m.Text(tt.errorKey))
			}
		})
	}
}

func TestProviderTemplatesAreValid(t *testing.T) {
	for _, provider := range providerTemplates {
		if err := provider.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaveConfigNoDeadlockAndSync(t *testing.T) {
	cfgInit := store.DefaultConfig()
	cfgInit.Watch.Owners = []string{"klarkxy"}
	f := &fakeClient{status: api.Status{Language: "zh"}, cfg: cfgInit, hasCfg: true}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	_ = ui.Render(m.View, 1180, 760, 1)
	if ready, _ := m.syncConfigFormUI(); ready {
		t.Fatal("config should not be ready before Refresh")
	}

	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	ready, _ := m.syncConfigFormUI()
	if !ready {
		t.Fatal("config should be ready after Refresh")
	}
	m.cfgForm.WatchAuthors = toggleCSVRole(m.cfgForm.WatchAuthors, "CONTRIBUTOR")
	if !hasCSVRole(m.cfgForm.WatchAuthors, "CONTRIBUTOR") {
		t.Fatalf("expected CONTRIBUTOR toggled on: %q", m.cfgForm.WatchAuthors)
	}
	cfg, err := m.cfgForm.toConfig(m.cfgBase)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Watch.Owners) != 1 || cfg.Watch.Owners[0] != "klarkxy" {
		t.Fatalf("expected Watch.Owners preserved, got %#v", cfg.Watch.Owners)
	}
	cfg.Plan = "groups"
	if err := m.prepareConfigSave(cfg, m.cfgRevision)(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, savedKey := m.syncConfigFormUI()
	if savedKey != "configSaved" || m.cfgForm.PlanIdx != 1 {
		t.Fatalf("unexpected post-save state: savedKey=%q planIdx=%d", savedKey, m.cfgForm.PlanIdx)
	}

	m.cfgForm.NewRepoName = "acme/widget"
	m.cfgForm.NewProvName = "openai"
	m.cfgForm.NewPersonLogin = "octocat"
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _ = m.syncConfigFormUI()
	if m.cfgForm.NewRepoName != "acme/widget" || m.cfgForm.NewProvName != "openai" || m.cfgForm.NewPersonLogin != "octocat" {
		t.Fatalf("background refresh clobbered draft inputs: %#v", m.cfgForm)
	}
}

func TestNormalizePRRefAndZeroTypingPresets(t *testing.T) {
	if got := normalizePRRef("https://github.com/klarkxy/margo/pull/8?w=1", ""); got != "klarkxy/margo#8" {
		t.Fatalf("unexpected URL parse %q", got)
	}
	if got := normalizePRRef("#114", "klarkxy/ds-dot"); got != "klarkxy/ds-dot#114" {
		t.Fatalf("unexpected short PR ref %q", got)
	}
	if got := normalizePRRef("118", "klarkxy/ds-dot"); got != "klarkxy/ds-dot#118" {
		t.Fatalf("unexpected numeric PR ref %q", got)
	}

	m := NewModel(&fakeClient{})
	fnds := []finding.Finding{
		{ID: "b1", Kind: finding.KindBug},
		{ID: "n1", Kind: finding.KindInvestigate},
	}
	m.SetAllDroppedExceptBugs("d1", fnds, true)
	drops := m.DropList("d1")
	if len(drops) != 1 || drops[0] != "n1" {
		t.Fatalf("expected only non-bug finding dropped, got %#v", drops)
	}
	m.SetAllDroppedExceptBugs("d1", fnds, false)
	if len(m.DropList("d1")) != 0 {
		t.Fatalf("expected all findings restored")
	}

	roles := allDisplayRoles("OWNER, CUSTOM_ROLE, FIRST_TIME_CONTRIBUTOR")
	hasCustom := false
	for _, r := range roles {
		if r == "CUSTOM_ROLE" {
			hasCustom = true
		}
	}
	if !hasCustom || !hasCSVRole("OWNER, FIRST_TIME_CONTRIBUTOR", "FIRST_TIME_CONTRIBUTOR") {
		t.Fatalf("expected allDisplayRoles to surface custom & extended GitHub roles: %#v", roles)
	}
}

func TestAuthorsClearedStaysEmptyAcrossFormAndResolveWatch(t *testing.T) {
	unsetForm := newConfigForm(store.Config{})
	if unsetForm.WatchAuthors != "OWNER, MEMBER, COLLABORATOR" {
		t.Fatalf("unset WatchAuthors = %q", unsetForm.WatchAuthors)
	}
	unsetForm.WatchAuthors = ""
	cfg, err := unsetForm.toConfig(store.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watch.Authors == nil || len(cfg.Watch.Authors) != 0 {
		t.Fatalf("cleared Authors = %#v, want non-nil empty slice", cfg.Watch.Authors)
	}
	reloaded := newConfigForm(cfg)
	if reloaded.WatchAuthors != "" {
		t.Fatalf("reloaded WatchAuthors = %q, want empty", reloaded.WatchAuthors)
	}
	ws, err := store.ResolveWatch(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws.Authors) != 0 {
		t.Fatalf("ResolveWatch cleared Authors = %#v, want empty", ws.Authors)
	}
}

func TestNormalizePRRefRejectsSignedAndZeroNumbers(t *testing.T) {
	for _, tc := range []struct {
		raw, repo, want string
	}{
		{"42", "klarkxy/margo", "klarkxy/margo#42"},
		{"#42", "klarkxy/margo", "klarkxy/margo#42"},
		{"+8", "klarkxy/margo", "+8"},
		{"-1", "klarkxy/margo", "-1"},
		{"0", "klarkxy/margo", "0"},
		{"https://github.com/klarkxy/margo/pull/8", "", "klarkxy/margo#8"},
		{"https://github.com/klarkxy/margo/pull/+8", "", "https://github.com/klarkxy/margo/pull/+8"},
		{"https://github.com/klarkxy/margo/issues/8", "", "https://github.com/klarkxy/margo/issues/8"},
	} {
		if got := normalizePRRef(tc.raw, tc.repo); got != tc.want {
			t.Fatalf("normalizePRRef(%q, %q) = %q, want %q", tc.raw, tc.repo, got, tc.want)
		}
	}
}

func TestDraftOriginFor(t *testing.T) {
	for _, tc := range []struct {
		name       string
		trigger    policy.Trigger
		publish    *state.Publication
		incomplete bool
		want       draftOrigin
	}{
		{name: "manual trigger with nil publish", trigger: policy.TriggerManual, want: draftOriginManual},
		{name: "watch failed", trigger: policy.TriggerWatch, publish: &state.Publication{Status: "failed"}, want: draftOriginAutoFailed},
		{name: "watch skipped incomplete", trigger: policy.TriggerWatch, publish: &state.Publication{Status: "skipped"}, incomplete: true, want: draftOriginIncomplete},
		{name: "watch nil publish", trigger: policy.TriggerWatch, want: draftOriginNotPosted},
		{name: "watch skipped complete", trigger: policy.TriggerWatch, publish: &state.Publication{Status: "skipped"}, want: draftOriginNotPosted},
		{name: "watch posted", trigger: policy.TriggerWatch, publish: &state.Publication{Status: "posted"}, want: draftOriginUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := engine.AttemptView{Trigger: tc.trigger, Publish: tc.publish}
			summary := store.DraftSummary{Incomplete: tc.incomplete}
			if got := draftOriginFor(attempt, summary); got != tc.want {
				t.Fatalf("draftOriginFor() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGroupsDraftOriginUsesAttemptsBeforeHistoryTruncation(t *testing.T) {
	d := draft("draft-origin")
	producer := testAttempt("draft-producer", "o/r", d.Number, state.OutcomeSucceeded)
	producer.Trigger = policy.TriggerManual
	producer.DraftID = d.ID
	attempts := make([]engine.AttemptView, 0, 4)
	for i := 0; i < 3; i++ {
		attempts = append(attempts, testAttempt(fmt.Sprintf("newer-%d", i), "o/r", d.Number, state.OutcomeSucceeded))
	}
	attempts = append(attempts, producer)
	m := &Model{}
	groups := m.groupsFor(attempts, nil, testSummaries([]store.Draft{d}))
	item, ok := findPRItem(groups, "o/r", d.Number)
	if !ok || !item.HasDraft {
		t.Fatalf("draft item missing: %#v", groups)
	}
	if item.DraftOrigin != draftOriginManual {
		t.Fatalf("DraftOrigin = %v, want %v", item.DraftOrigin, draftOriginManual)
	}
	if len(item.Attempts) != 3 {
		t.Fatalf("history attempts len = %d, want truncation to 3: %#v", len(item.Attempts), item.Attempts)
	}
	for _, attempt := range item.Attempts {
		if attempt.ID == producer.ID {
			t.Fatalf("draft-producing attempt was not truncated: %#v", item.Attempts)
		}
	}

	unrelated := testAttempt("unrelated-draft", "o/r", d.Number, state.OutcomeSucceeded)
	unrelated.Trigger = policy.TriggerManual
	unrelated.DraftID = "other-draft"
	groups = m.groupsFor([]engine.AttemptView{unrelated}, nil, testSummaries([]store.Draft{d}))
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || !item.HasDraft {
		t.Fatalf("draft item without attempts missing: %#v", groups)
	}
	if item.DraftOrigin != draftOriginUnknown {
		t.Fatalf("DraftOrigin without matching attempt = %v, want %v", item.DraftOrigin, draftOriginUnknown)
	}

	// When the producing attempt falls out of the global 200-attempt window,
	// DraftSummary publication metadata still preserves origin and reason.
	summaryWithPub := store.SummarizeDraft(d, false)
	summaryWithPub.Trigger = string(policy.TriggerWatch)
	summaryWithPub.PublishStatus = "skipped"
	summaryWithPub.PublishReason = engine.ReasonAccountUnverified
	groups = m.groupsFor(nil, nil, []store.DraftSummary{summaryWithPub})
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || item.DraftOrigin != draftOriginNotPosted {
		t.Fatalf("DraftOrigin from summary = %v, want %v", item.DraftOrigin, draftOriginNotPosted)
	}

	summaryFailed := store.SummarizeDraft(d, false)
	summaryFailed.Trigger = string(policy.TriggerWatch)
	summaryFailed.PublishStatus = "failed"
	summaryFailed.PublishError = "HTTP 301: Moved Permanently"
	groups = m.groupsFor(nil, nil, []store.DraftSummary{summaryFailed})
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || item.DraftOrigin != draftOriginAutoFailed {
		t.Fatalf("DraftOrigin from failed summary = %v, want %v", item.DraftOrigin, draftOriginAutoFailed)
	}

	summaryIncomplete := store.SummarizeDraft(d, false)
	summaryIncomplete.Trigger = string(policy.TriggerWatch)
	summaryIncomplete.Incomplete = true
	groups = m.groupsFor(nil, nil, []store.DraftSummary{summaryIncomplete})
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || item.DraftOrigin != draftOriginIncomplete {
		t.Fatalf("DraftOrigin from incomplete watch summary = %v, want %v", item.DraftOrigin, draftOriginIncomplete)
	}

	summaryRecheck := store.SummarizeDraft(d, false)
	summaryRecheck.Trigger = "recheck"
	summaryRecheck.PublishStatus = "skipped"
	summaryRecheck.PublishReason = engine.ReasonRepoMoved
	groups = m.groupsFor(nil, nil, []store.DraftSummary{summaryRecheck})
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || item.DraftOrigin != draftOriginNotPosted {
		t.Fatalf("DraftOrigin from recheck summary = %v, want %v", item.DraftOrigin, draftOriginNotPosted)
	}

	// Missing Trigger must stay unknown even if Incomplete, avoiding mislabeling legacy/manual drafts.
	summaryUntagged := store.SummarizeDraft(d, false)
	summaryUntagged.Incomplete = true
	groups = m.groupsFor(nil, nil, []store.DraftSummary{summaryUntagged})
	item, ok = findPRItem(groups, "o/r", d.Number)
	if !ok || item.DraftOrigin != draftOriginUnknown {
		t.Fatalf("DraftOrigin from untagged incomplete summary = %v, want %v", item.DraftOrigin, draftOriginUnknown)
	}
}

func TestGroupsMarksReviewedCurrentHead(t *testing.T) {
	view7 := testPRView("o/r", 7)
	view7.Head = "abc"
	view8 := testPRView("o/r", 8)
	view8.Head = "def"
	fc := &fakeClient{
		prs: []engine.PRView{view7, view8},
		drafts: []store.Draft{
			{ID: "d7", Owner: "o", Repo: "r", Number: 7, HeadSHA: "abc", Status: store.DraftPosted},
		},
	}
	m := NewModel(fc)
	m.Refresh(context.Background())
	groups := m.Groups()
	if len(groups) != 1 || len(groups[0].Items) != 2 {
		t.Fatalf("groups = %#v", groups)
	}
	seen := map[int]bool{}
	for _, it := range groups[0].Items {
		seen[it.Number] = it.ReviewedCurrentHead
	}
	if !seen[7] || seen[8] {
		t.Fatalf("ReviewedCurrentHead map = %#v, want 7:true 8:false", seen)
	}
}

func TestReposPageWatchModeSourceAndSingleWhoEditor(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"acme"}
	cfg.Repos = []store.RepoConfig{
		{Name: "acme/inherited"},
	}
	f := &fakeClient{cfg: cfg, hasCfg: true, status: api.Status{Language: "en", WatchedRepos: []string{"acme/inherited"}}}
	m := NewModel(f)
	m.SetActivePage(PageRepos)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 4)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}
	tester := ui.NewTester(m.View, 1180, 760)
	if !tester.HasText(fmt.Sprintf(m.Text("repoStatusOwner"), "acme")) {
		t.Fatalf("expected owner-discovery status on repos page")
	}
	if err := tester.Click("acme/inherited"); err != nil {
		t.Fatal(err)
	}
	tester.Frame()
	if err := tester.Click(m.Text("repoWatchExclude")); err != nil {
		t.Fatalf("click exclude: %v", err)
	}
	clickConfigApply(t, m, tester)
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("save after exclude did not finish")
	}
	tester.Frame()
	if got := m.cfgForm.Repos[0].EffectiveWatchMode(); got != store.RepoWatchExclude {
		t.Fatalf("repo mode = %q, want exclude", got)
	}
	if !f.hasCfg || len(f.cfg.Repos) != 1 || f.cfg.Repos[0].EffectiveWatchMode() != store.RepoWatchExclude || f.cfg.Repos[0].Watch {
		t.Fatalf("saved repo = %#v, want explicit exclude", f.cfg.Repos)
	}
	if !tester.HasText(m.Text("repoStatusExcluded")) {
		t.Fatalf("expected manual exclude status")
	}

	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	tester.Frame()
	if tester.HasText(m.Text("whoReq")) || tester.HasText(m.Text("discoveryAllAuthors")) {
		t.Fatalf("polling config page should not render a duplicate watch.who editor")
	}

	form := configForm{
		WatchOwners: "acme",
		Repos: []store.RepoConfig{
			{Name: "acme/inherited"},
			{Name: "acme/excluded", WatchMode: store.RepoWatchExclude},
			{Name: "other/explicit", Watch: true},
		},
	}
	wantNames := []string{"acme/inherited", "other/explicit"}
	var got []string
	for _, row := range repoRows(form, wantNames) {
		if row.Watched {
			got = append(got, row.Name)
		}
	}
	if !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("watchedRepoNames = %v, want %v", got, wantNames)
	}
}

func TestEffectiveFallbackUsesInheritedValue(t *testing.T) {
	client := &fakeClient{
		status: api.Status{Language: "en"},
		effective: api.EffectiveConfig{Settings: []store.EffectiveSetting{
			{Key: "watch.max_jobs", Value: "5", Source: "inherited from concurrency"},
		}},
	}
	m := NewModel(client)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, source := m.EffectiveFallback("watch.max_jobs", "1"); got != "5" || source != "inherited from concurrency" {
		t.Fatalf("fallback %q source %q", got, source)
	}
	if got, source := m.EffectiveFallback("watch.debounce", "3m"); got != "3m" || source != "" {
		t.Fatalf("missing key should use literal, got %q source %q", got, source)
	}
	client2 := &fakeClient{status: api.Status{Language: "en"}, effectiveErr: fmt.Errorf("down")}
	m2 := NewModel(client2)
	_, _ = m2.Refresh(context.Background())
	if got, source := m2.EffectiveFallback("watch.max_jobs", "1"); got != "1" || source != "" {
		t.Fatalf("error should use literal, got %q source %q", got, source)
	}
}

func TestChoiceValuesEqualNormalizesDurations(t *testing.T) {
	if !choiceValuesEqual("2m0s", "2m") || !choiceValuesEqual(" 45m ", "45m0s") {
		t.Fatal("equivalent durations should match")
	}
	if choiceValuesEqual("2m", "3m") {
		t.Fatal("non-equal durations should not match")
	}
	if !choiceValuesEqual(" 5 ", "5") {
		t.Fatal("trimmed strings should match")
	}
}

func TestChoiceTileAndQuotaPillNoOpOnActiveOption(t *testing.T) {
	val := ""
	changes := 0
	view := ui.NewTester(func(c *ui.Context) {
		if uiChoiceTile(c, "Concurrency", &val, "2", "Inherited from concurrency", [][2]string{
			{"1", "1"},
			{"2", "2"},
			{"4", "4"},
		}) {
			changes++
		}
	}, 420, 140)
	if !view.HasText("Inherited from concurrency") {
		t.Fatal("expected fallback source subtitle when value is unset")
	}
	if err := view.Click("2"); err != nil {
		t.Fatalf("click active fallback pill: %v", err)
	}
	if changes != 0 || val != "" {
		t.Fatalf("clicking active fallback mutated state: changes=%d val=%q", changes, val)
	}
	if !view.HasText("Inherited from concurrency") {
		t.Fatal("source subtitle should remain while value is unset")
	}
	if err := view.Click("4"); err != nil {
		t.Fatalf("click new pill: %v", err)
	}
	if changes != 1 || val != "4" {
		t.Fatalf("clicking different pill = (changes=%d, val=%q), want (1, \"4\")", changes, val)
	}
	view.Frame()
	if view.HasText("Inherited from concurrency") {
		t.Fatal("source subtitle should disappear once explicit value is set")
	}

	durVal := "2m0s"
	durChanges := 0
	durView := ui.NewTester(func(c *ui.Context) {
		if uiChoiceTile(c, "Interval", &durVal, "5m", "", [][2]string{
			{"2m", "2m"},
			{"5m", "5m"},
		}) {
			durChanges++
		}
	}, 420, 140)
	if err := durView.Click("2m"); err != nil {
		t.Fatalf("click equivalent duration pill: %v", err)
	}
	if durChanges != 0 || durVal != "2m0s" {
		t.Fatalf("clicking equivalent duration mutated state: changes=%d val=%q", durChanges, durVal)
	}
	if err := durView.Click("5m"); err != nil {
		t.Fatalf("click different duration pill: %v", err)
	}
	if durChanges != 1 || durVal != "5m" {
		t.Fatalf("clicking different duration = (changes=%d, val=%q), want (1, \"5m\")", durChanges, durVal)
	}

	cfg := store.DefaultConfig()
	cfg.Watch.JobTimeout = "45m0s"
	cfg.Watch.Limits.PerHour = 0
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}
	status.Watch.Hour, status.Watch.HourLimit = 1, 3
	status.Watch.Day, status.Watch.DayLimit = 2, 20
	f := &fakeClient{
		status: status,
		cfg:    cfg,
		hasCfg: true,
		effective: api.EffectiveConfig{Settings: []store.EffectiveSetting{
			{Key: "watch.interval", Value: "2m", Source: "default"},
			{Key: "watch.job_timeout", Value: "45m0s", Source: "config"},
			{Key: "watch.limits.per_hour", Value: "3", Source: "default"},
		}},
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubPolling)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	redraw := make(chan struct{}, 8)
	m.Redraw = func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}

	pollView := ui.NewTester(m.View, 1180, 900)
	if err := pollView.Click(m.Text("advancedToggle")); err != nil {
		t.Fatal(err)
	}
	chooseLimit(t, pollView, m.Text("qInterval"), m.Text("limitFollowDefault"))
	chooseLimit(t, pollView, m.Text("qJobTimeout"), m.Text("limitCustomValue"))
	chooseLimit(t, pollView, m.Text("quotaHour"), m.Text("limitFollowDefault"))
	if m.cfgForm.WatchInterval != "" || m.cfgForm.WatchTimeout != "45m0s" || m.cfgForm.LimitPerHour != "" {
		t.Fatalf("clicking active options mutated form: interval=%q timeout=%q hour=%q", m.cfgForm.WatchInterval, m.cfgForm.WatchTimeout, m.cfgForm.LimitPerHour)
	}
	if m.cfgDirty || f.saveCalls != 0 {
		t.Fatalf("clicking active options triggered save: dirty=%v saveCalls=%d", m.cfgDirty, f.saveCalls)
	}

	editLimit(t, pollView, m.Text("quotaHour"), "10")
	clickConfigApply(t, m, pollView)
	select {
	case <-redraw:
	case <-time.After(time.Second):
		t.Fatal("save after selecting hourly quota did not finish")
	}
	if m.cfgForm.LimitPerHour != "10" || f.saveCalls != 1 || f.cfg.Watch.Limits.PerHour != 10 {
		t.Fatalf("after quota click: form=%q saveCalls=%d saved=%d", m.cfgForm.LimitPerHour, f.saveCalls, f.cfg.Watch.Limits.PerHour)
	}

	offlineCfg := store.DefaultConfig()
	offlineCfg.Watch.Debounce = ""
	fOffline := &fakeClient{
		status:       api.Status{Language: "en", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
		cfg:          offlineCfg,
		hasCfg:       true,
		effectiveErr: errors.New("effective config unavailable"),
	}
	mOffline := NewModel(fOffline)
	mOffline.SetActivePage(PageConfig)
	mOffline.SetConfigSubPage(ConfigSubPolling)
	mOffline.SetWindowVisible(true)
	if _, err := mOffline.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	offlineRedraw := make(chan struct{}, 4)
	mOffline.Redraw = func() {
		select {
		case offlineRedraw <- struct{}{}:
		default:
		}
	}
	offlinePollView := ui.NewTester(mOffline.View, 1180, 900)
	editLimit(t, offlinePollView, mOffline.Text("qDebounce"), "3m")
	clickConfigApply(t, mOffline, offlinePollView)
	select {
	case <-offlineRedraw:
	case <-time.After(time.Second):
		t.Fatal("save after selecting 3m debounce did not finish")
	}
	if mOffline.cfgForm.WatchDebounce != "3m" || fOffline.saveCalls != 1 || fOffline.cfg.Watch.Debounce != "3m" {
		t.Fatalf("watch.debounce offline fallback should be 5m so 3m triggers save: form=%q saveCalls=%d saved=%q", mOffline.cfgForm.WatchDebounce, fOffline.saveCalls, fOffline.cfg.Watch.Debounce)
	}
}

func TestSettingsPageHidesGitHubUserUntilReadyAndShowsOfflineService(t *testing.T) {
	hasTextContaining := func(view *ui.Tester, substr string) bool {
		for _, txt := range view.Texts() {
			if strings.Contains(txt, substr) {
				return true
			}
		}
		return false
	}

	mLoading := NewModel(&fakeClient{status: api.Status{Language: "en", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}})
	mLoading.SetActivePage(PageConfig)
	loadingView := ui.NewTester(mLoading.View, 1180, 760)
	if !loadingView.HasText(mLoading.Text("cfgLoading")) {
		t.Fatal("expected loading state on unrefreshed settings page")
	}
	if hasTextContaining(loadingView, "Active GitHub account") || loadingView.HasText(mLoading.Text("cfgGitHubDefault")) {
		t.Fatalf("unready loading settings page rendered GitHub account: %v", loadingView.Texts())
	}

	f := &configReadClient{
		fakeClient: fakeClient{status: api.Status{Language: "en", Version: "0.2.0", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion}},
		snapshot: api.ConfigSnapshot{
			Config:           store.DefaultConfig(),
			Path:             "/tmp/margo/config.json",
			Revision:         "current",
			ActiveGitHubUser: "octocat",
			RestartRequired:  true,
		},
		err: api.ErrNotRunning,
	}
	m := NewModel(f)
	m.SetActivePage(PageConfig)
	m.SetConfigSubPage(ConfigSubUI)
	_, _ = m.Refresh(context.Background())
	errView := ui.NewTester(m.View, 1180, 760)
	if hasTextContaining(errView, "Active GitHub account") || errView.HasText(m.Text("cfgGitHubDefault")) || errView.HasText(m.Text("cfgRestartNeeded")) {
		t.Fatalf("unready error settings page rendered GitHub header: %v", errView.Texts())
	}

	f.err = nil
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	onlineView := ui.NewTester(m.View, 1180, 760)
	if onlineView.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), "octocat")) {
		t.Fatalf("GitHub header should not be on appearance page: %v", onlineView.Texts())
	}
	m.SetConfigSubPage(ConfigSubPublish)
	onlineView.Frame()
	if !onlineView.HasText(fmt.Sprintf(m.Text("cfgGitHubActive"), "octocat")) || !onlineView.HasText(m.Text("cfgRestartNeeded")) {
		t.Fatalf("publish page missing GitHub header: %v", onlineView.Texts())
	}
	m.SetConfigSubPage(ConfigSubUI)
	onlineView.Frame()
	wantVer := fmt.Sprintf("0.2.0 · API v%d", api.APIVersion)
	if onlineView.HasText(wantVer) {
		t.Fatal("service version should be behind Diagnostics")
	}
	if err := onlineView.Click(m.Text("limitDiagnostics")); err != nil {
		t.Fatal(err)
	}
	onlineView.Frame()
	if !onlineView.HasText(wantVer) {
		t.Fatalf("online ConfigSubUI missing service version: %v", onlineView.Texts())
	}

	f.statusErr = api.ErrNotRunning
	_, _ = m.Refresh(context.Background())
	offlineView := ui.NewTester(m.View, 1180, 760)
	if !offlineView.HasText(m.Text("serviceOffline")) {
		t.Fatalf("offline ConfigSubUI missing offline label %q: %v", m.Text("serviceOffline"), offlineView.Texts())
	}
	if offlineView.HasText(wantVer) {
		t.Fatalf("offline ConfigSubUI should not show version label: %v", offlineView.Texts())
	}
}

func TestStatusBarWrapsHealthLabelsWithoutCrushingError(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.Local)
	reset := now.Add(time.Hour)
	status := api.Status{
		Language:      "en",
		APIVersion:    api.APIVersion,
		FormatVersion: state.FormatVersion,
		Health: &api.DaemonHealth{
			Readiness:            api.DaemonReady,
			DiscoveryPaused:      true,
			LastSuccessfulPollAt: &now,
			PollSummary: &api.PollSummary{
				FailedOwners:     1,
				FailedRepos:      2,
				SkippedRepos:     3,
				RateLimited:      true,
				RateLimitResetAt: &reset,
			},
		},
	}
	m := NewModel(&fakeClient{status: status})
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	const errMsg = "refresh failed: upstream gateway timeout"
	running := []engine.AttemptView{testRunningAttempt("a1", "o/r", 7)}

	view := ui.NewTester(func(c *ui.Context) {
		m.statusBar(c, status, running, true, "", errors.New(errMsg))
	}, 640, 180)
	for _, want := range m.discoveryHealthLabels(status.Health) {
		if !view.HasText(want) {
			t.Fatalf("ticker missing health label %q", want)
		}
	}
	rect, ok := view.Find(errMsg)
	if !ok {
		t.Fatalf("ticker error %q not found in wrapped ticker bar", errMsg)
	}
	if rect.W < 120 || rect.X+rect.W > 640 {
		t.Fatalf("ticker error squeezed or clipped on narrow window: rect=%+v", rect)
	}

	longErr := "refresh failed: upstream gateway timeout while fetching pull request metadata from GitHub API endpoint"
	m.SetWindowVisible(true)
	narrowView := ui.NewTester(func(c *ui.Context) {
		m.statusBar(c, status, running, true, "", errors.New(longErr))
	}, 480, 220)
	longRect, ok := narrowView.Find(longErr)
	if !ok {
		t.Fatalf("long ticker error not found on 480px window")
	}
	if longRect.W < 120 || longRect.X+longRect.W > 480 {
		t.Fatalf("long ticker error squeezed or overflowed 480px window: rect=%+v", longRect)
	}
}

func TestPublishFailureDoesNotEmitDraftReadyAndSkippedAutoPostNotifies(t *testing.T) {
	ctx := context.Background()

	f1 := &fakeClient{status: api.Status{Language: "en"}}
	m1 := NewModel(f1)
	if _, err := m1.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	failedPub := testAttempt("a1", "o/r", 7, state.OutcomeSucceeded)
	failedPub.DraftID = "d1"
	failedPub.Publish = &state.Publication{Status: "failed", Error: "GitHub 500"}
	f1.attempts = []engine.AttemptView{failedPub}
	f1.drafts = []store.Draft{draft("d1")}
	events, err := m1.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("publish failure emitted %d events (%#v), want only 1 EventReviewError", len(events), events)
	}
	if ev, ok := events[0].(EventReviewError); !ok || !ev.Publish || ev.AttemptID != "a1" {
		t.Fatalf("got event %#v, want EventReviewError{Publish:true, AttemptID:a1}", events[0])
	}

	f2 := &fakeClient{status: api.Status{Language: "en"}}
	m2 := NewModel(f2)
	if _, err := m2.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	a2 := testAttempt("a2", "o/r", 7, state.OutcomeSucceeded)
	a2.DraftID = "d2"
	d2 := draft("d2")
	d2.Posting = true
	f2.attempts = []engine.AttemptView{a2}
	f2.drafts = []store.Draft{d2}
	events, err = m2.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("publishing draft emitted premature events: %#v", events)
	}
	a2.Publish = &state.Publication{Status: "skipped"}
	d2.Posting = false
	f2.attempts = []engine.AttemptView{a2}
	f2.drafts = []store.Draft{d2}
	events, err = m2.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("skipped auto-post emitted %d events (%#v), want EventDraftReady", len(events), events)
	}
	if ev, ok := events[0].(EventDraftReady); !ok || ev.DraftID != "d2" || ev.AttemptID != "a2" {
		t.Fatalf("got event %#v, want EventDraftReady{DraftID:d2, AttemptID:a2}", events[0])
	}
}

func TestGroupsUnwatchedFailedPRDraftOnlyAttemptsAndPublishFailedRetention(t *testing.T) {
	ctx := context.Background()

	failedManual := testAttempt("m1", "unwatched/repo", 9, state.OutcomeFailed)
	failedManual.Trigger = policy.TriggerManual
	unwatched := engine.PRView{
		Key:     state.NewPRKey("unwatched", "repo", 9),
		Tracked: false,
		State:   "",
		Last:    &failedManual,
	}
	runningAttempt := testRunningAttempt("r1", "o/r", 10)
	runningView := testPRView("o/r", 10)
	runningView.Running = &runningAttempt
	runningView.Reason = policy.ReasonRetryBackoff
	if prRetrying(runningView) {
		t.Fatal("prRetrying should be false while view.Running != nil")
	}
	zeroFin := testAttempt("z1", "o/r", 11, state.OutcomeFailed)
	zeroFin.FinishedAt = time.Time{}
	zeroView := testPRView("o/r", 11)
	zeroView.Last = &zeroFin
	if relevantError(zeroView, nil) {
		t.Fatal("relevantError should be false when FinishedAt is zero")
	}

	draftOnly := draft("draft-only")
	draftOnly.Owner, draftOnly.Repo, draftOnly.Number = "draftonly", "repo", 5
	pubFail := testAttempt("pf", "draftonly/repo", 5, state.OutcomeSucceeded)
	pubFail.DraftID = draftOnly.ID
	pubFail.Publish = &state.Publication{Status: "failed", Error: "500"}
	attempts := []engine.AttemptView{
		failedManual,
		testAttempt("h1", "draftonly/repo", 5, state.OutcomeSucceeded),
		testAttempt("h2", "draftonly/repo", 5, state.OutcomeSucceeded),
		testAttempt("h3", "draftonly/repo", 5, state.OutcomeSucceeded),
		testAttempt("h4", "draftonly/repo", 5, state.OutcomeSucceeded),
		pubFail,
	}
	f := &fakeClient{
		status:   api.Status{Language: "en"},
		prs:      []engine.PRView{unwatched},
		drafts:   []store.Draft{draftOnly},
		attempts: attempts,
	}
	m := NewModel(f)
	if _, err := m.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	groups := m.Groups()
	unwatchedItem, ok := findPRItem(groups, "unwatched/repo", 9)
	if !ok || unwatchedItem.Badge != BadgeError || m.TrayState() != StateError {
		t.Fatalf("unwatched failed PR missing or wrong badge: ok=%v item=%+v state=%v", ok, unwatchedItem, m.TrayState())
	}
	draftItem, ok := findPRItem(groups, "draftonly/repo", 5)
	if !ok || len(draftItem.Attempts) == 0 {
		t.Fatalf("draft-only PR did not attach attempts: ok=%v item=%+v", ok, draftItem)
	}
	foundPubFail := false
	for _, a := range draftItem.Attempts {
		if a.ID == "pf" {
			foundPubFail = true
		}
	}
	if !foundPubFail {
		t.Fatalf("unresolved publishFailed attempt was pruned from draft-only PR: %+v", draftItem.Attempts)
	}
}

func TestHeroPRCardRendersDraftOriginBadge(t *testing.T) {
	m := &Model{status: api.Status{Language: "en"}}
	item := PRItem{Repo: "o/r", Number: 7, Badge: BadgePending, HasDraft: true, DraftOrigin: draftOriginAutoFailed}
	tester := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 900, 240)
	if !tester.HasText(m.Text("draftOriginAutoFailed")) {
		t.Fatalf("heroPRCard missing draft origin badge: %q", tester.Texts())
	}
}

func TestHeroPRCardRendersFullReasonAndGatesCancelButton(t *testing.T) {
	d := draft("d-full")
	d.FullReason = "base changed"
	view := testPRView("o/r", 7)
	f := &fakeClient{
		status: api.Status{Language: "en", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion},
		prs:    []engine.PRView{view},
		drafts: []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	groups := m.Groups()
	detailView := ui.NewTester(func(c *ui.Context) { m.detail(c, groups, groups) }, 900, 600)
	if !detailView.HasText(m.Text("fullReview")) || !detailView.HasText("base changed") {
		t.Fatalf("detail heroPRCard did not render fullReview/FullReason: %v", detailView.Texts())
	}

	for _, tc := range []struct {
		name       string
		view       engine.PRView
		wantCancel bool
	}{
		{"running", func() engine.PRView {
			v := testPRView("o/r", 7)
			a := testRunningAttempt("a1", "o/r", 7)
			v.Running = &a
			return v
		}(), true},
		{"manual request", func() engine.PRView { v := testPRView("o/r", 7); v.Request = &state.Request{Via: "tray"}; return v }(), true},
		{"watch queued", func() engine.PRView { v := testPRView("o/r", 7); v.Action = policy.ActionRun; return v }(), false},
		{"retry backoff", func() engine.PRView { v := testPRView("o/r", 7); v.Reason = policy.ReasonRetryBackoff; return v }(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := PRItem{Repo: "o/r", Number: 7, Title: "PR", View: tc.view}
			tt := ui.NewTester(func(c *ui.Context) { m.heroPRCard(c, item) }, 800, 200)
			_, got := tt.AccessByRole(ui.RoleButton, m.Text("cancel"))
			if got != tc.wantCancel {
				t.Errorf("heroPRCard cancel button = %v, want %v", got, tc.wantCancel)
			}
		})
	}
}
