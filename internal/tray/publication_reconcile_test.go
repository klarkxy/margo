package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func reconcileStateModel(t *testing.T, lang string, reconcile bool) *Model {
	t.Helper()
	d := t04ShotDraft("reconcile-"+lang, 170, "fix(engine): reconcile an uncertain publish", &finding.Assessment{
		Verdict:   finding.AssessmentApproved,
		Summary:   "核对未知写入后的对账路径，草稿与结论保持不变。",
		Direction: "先确认是否已发布，再决定是否重新发布。",
	})
	d.Status = store.DraftOpen
	d.PublishIntent = &store.PublishIntent{ID: "intent-" + lang}
	run := testAttempt("run-170-"+lang, "klarkxy/margo", 170, state.OutcomeSucceeded)
	run.Trigger = policy.TriggerWatch
	run.DraftID, run.Head = d.ID, d.HeadSHA
	run.Publish = &state.Publication{Status: "failed", Reconcile: reconcile, Error: "GitHub did not confirm the review result"}
	cfg := store.DefaultConfig()
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	f := &fakeClient{
		status:   api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
		cfg:      cfg,
		hasCfg:   true,
		prs:      []engine.PRView{t04PRFor(d)},
		drafts:   []store.Draft{d},
		attempts: []engine.AttemptView{run},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select("klarkxy/margo", 170)
	return m
}
