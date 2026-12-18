package tray

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func tooLargeView(repo string, number int) engine.PRView {
	view := errorPRView(repo, number, "err-too-large")
	view.Last.ErrorClass = policy.ErrClassTooLarge
	view.Last.Error = "too_large: 13000 lines, over the 5000 line limit"
	return view
}

func TestTooLargeSkipIsNotAnErrorOrRetry(t *testing.T) {
	view := tooLargeView("o/r", 7)
	if relevantError(view, nil) {
		t.Fatal("a policy skip must not count as a relevant error")
	}
	if canRetryPR(view) || canRetryAttempt(*view.Last, view) {
		t.Fatal("a policy skip must not be retryable")
	}
	if badgeFor(PRItem{View: view}, nil) == BadgeError {
		t.Fatal("a policy skip must not raise the error badge")
	}

	ctx := context.Background()
	f := &fakeClient{status: api.Status{Language: "en"}, prs: []engine.PRView{view}, attempts: []engine.AttemptView{*view.Last}}
	m := NewModel(f)
	events, err := m.Refresh(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if _, ok := ev.(EventReviewError); ok {
			t.Fatalf("a policy skip raised a failure notification: %#v", ev)
		}
	}
	if m.TrayState() == StateError {
		t.Fatal("a policy skip put the tray into the error state")
	}
	if err := m.RetryAll(ctx); err != nil {
		t.Fatalf("RetryAll: %v", err)
	}
	if err := m.Retry(ctx, "o/r", 7, view.Last.ID); err == nil {
		t.Fatal("a single retry was accepted for a policy skip")
	}
	if len(f.reviewRequests) != 0 {
		t.Fatalf("a policy skip was re-dispatched: %+v", f.reviewRequests)
	}
}

func discoveredRepoRow() repoRow {
	return repoRow{Name: "org/app", Owner: "org", Index: -1, Mode: store.RepoWatchInherit, Watched: true, Status: repoRowWatchedByOwner}
}

func openMoreSettings(t *testing.T, v *ui.Tester, m *Model) {
	t.Helper()
	if err := v.Click(m.Text("repoMoreSettings")); err != nil {
		t.Fatalf("open more settings: %v; texts=%v", err, v.Texts())
	}
	v.Frame()
}

func TestRepoEditorMaxLinesUsesCurrentFrameText(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	m, _ := phaseBFixture(t, cfg)
	row := discoveredRepoRow()
	v := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)
	openMoreSettings(t, v, m)
	label := row.Name + " · " + m.Text("qMaxLines")

	editLimit(t, v, label, "800")
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].MaxLines != 800 {
		t.Fatalf("the first valid entry must apply in the same frame: %#v", m.cfgForm.Repos)
	}

	editLimit(t, v, label, "abc")
	if _, err := m.cfgForm.toConfig(m.cfgBase); err == nil {
		t.Fatal("an invalid entry must block the projection")
	}
	if raw := m.cfgForm.RepoMaxLinesInputs["org/app"]; raw != "abc" {
		t.Fatalf("the draft must keep the invalid text: %q", raw)
	}

	// Clearing after an invalid entry must follow the default again. With the
	// previous frame's parse result the value stayed at the last valid number.
	editLimit(t, v, label, "")
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].MaxLines != 0 {
		t.Fatalf("clearing an invalid entry must clear the value: %#v", m.cfgForm.Repos)
	}
	if _, err := m.cfgForm.toConfig(m.cfgBase); err != nil {
		t.Fatalf("clearing must restore a valid draft: %v", err)
	}
}

func TestMaxLinesUndoOnDiscoveredRepoDropsEmptyShell(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Watch.Owners = []string{"org"}
	m, _ := phaseBFixture(t, cfg)
	row := discoveredRepoRow()
	v := ui.NewTester(func(c *ui.Context) { m.repoEditor(c, pal(c), row) }, 960, 900)
	openMoreSettings(t, v, m)
	editLimit(t, v, row.Name+" · "+m.Text("qMaxLines"), "abc")
	if len(m.cfgForm.Repos) != 1 {
		t.Fatalf("expected an inherit shell, got %#v", m.cfgForm.Repos)
	}
	if fields := m.pendingConfigFields(); !slices.Contains(fields, "repos.org/app.max_lines") {
		t.Fatalf("pending fields = %v", fields)
	}
	base := newConfigForm(m.cfgBase)
	change := m.configChange("repos.org/app.max_lines", &base)
	if change.undo == nil {
		t.Fatalf("missing undo: %+v", change)
	}
	change.undo()
	m.stageConfigEdit()
	if len(m.cfgForm.Repos) != 0 {
		t.Fatalf("undo left the empty shell: %#v", m.cfgForm.Repos)
	}
	if _, ok := m.cfgForm.RepoMaxLinesInputs["org/app"]; ok {
		t.Fatal("undo left the input")
	}
}

func TestPendingFieldsKeepOtherChangesWhenMaxLinesIsInvalid(t *testing.T) {
	cfg := store.DefaultConfig()
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.Concurrency = "5"
	m.cfgForm.MaxLines = "-1"
	m.cfgForm.Repos = []store.RepoConfig{{Name: "o/r"}}
	m.cfgForm.RepoMaxLinesInputs = map[string]string{"o/r": "abc"}
	fields := m.pendingConfigFields()
	for _, want := range []string{"max_lines", "repos.o/r.max_lines", "concurrency"} {
		if !slices.Contains(fields, want) {
			t.Fatalf("pending fields %v missing %q", fields, want)
		}
	}
}

func TestReposGroupUndoClearsMaxLinesInputs(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}}
	m, _ := phaseBFixture(t, cfg)
	m.cfgForm.Repos = []store.RepoConfig{{Name: "o/r", MaxLines: 800}}
	m.cfgForm.RepoTokenInputs = map[string]string{"o/r": "2M"}
	m.cfgForm.RepoMaxLinesInputs = map[string]string{"o/r": "800"}
	base := newConfigForm(m.cfgBase)
	change := m.configChange("repos", &base)
	if change.undo == nil {
		t.Fatal("missing group undo")
	}
	change.undo()
	if len(m.cfgForm.RepoMaxLinesInputs) != 0 || len(m.cfgForm.RepoTokenInputs) != 0 {
		t.Fatalf("group undo left inputs: %v %v", m.cfgForm.RepoMaxLinesInputs, m.cfgForm.RepoTokenInputs)
	}
	if m.cfgForm.Repos[0].MaxLines != 0 {
		t.Fatalf("group undo left the value: %#v", m.cfgForm.Repos[0])
	}
}

func TestResolveRepoConflictKeepsMaxLines(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.cfgForm.Repos = []store.RepoConfig{
		{Name: "o/r", Model: "a", MaxLines: 100},
		{Name: "O/R", Model: "b", MaxLines: 900},
	}
	m.cfgForm.RepoMaxLinesInputs = map[string]string{"o/r": "900"}
	choice := repoChoices{Name: 1, Mode: 1, Model: 1, Effort: 1, Intensity: 1, Plan: 1, Timeout: 1, IdleTimeout: 1, Language: 1, TokensPerDay: 1, MaxLines: 2, AutoPost: 1}
	m.resolveRepoConflict([]int{0, 1}, choice)
	if len(m.cfgForm.Repos) != 1 || m.cfgForm.Repos[0].MaxLines != 900 {
		t.Fatalf("merged repo = %#v", m.cfgForm.Repos)
	}
	if _, ok := m.cfgForm.RepoMaxLinesInputs["o/r"]; ok {
		t.Fatal("the merged row kept a pending input")
	}
}

func TestDeleteRepoRuleClearsMaxLinesInputAndSummaryShowsIt(t *testing.T) {
	m := NewModel(&fakeClient{})
	m.cfgForm.Repos = []store.RepoConfig{{Name: "o/r", MaxLines: 800}}
	m.cfgForm.RepoMaxLinesInputs = map[string]string{"o/r": "800"}
	if summary := m.repoOverrideSummary(m.cfgForm.Repos[0]); !strings.Contains(summary, "800") {
		t.Fatalf("override summary = %q", summary)
	}
	m.deleteRepoRule(0)
	if _, ok := m.cfgForm.RepoMaxLinesInputs["o/r"]; ok {
		t.Fatal("delete left the input")
	}
}

func TestDuplicateRepoMaxLinesInputIsStillValidated(t *testing.T) {
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: "o/r"}, {Name: "O/R"}}
	f := newConfigForm(cfg)
	f.RepoMaxLinesInputs = map[string]string{"o/r": "abc"}
	if _, err := f.toConfig(cfg); err == nil {
		t.Fatal("an invalid input on a duplicated repository must still fail")
	}
}
