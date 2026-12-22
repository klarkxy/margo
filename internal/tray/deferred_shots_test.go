package tray

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// publicationDeferredFixture renders the #292 state: a watch review finished
// while GitHub rejected the pre-publish read, so the draft stays local and the
// detail has to explain the retry.
func publicationDeferredFixture(t *testing.T, lang string) (*Model, store.Draft, engine.AttemptView) {
	t.Helper()
	d := t04ShotDraft("t05-shot-deferred-"+lang, 160, "fix(engine): keep the draft when the pre-publish read fails", &finding.Assessment{
		Verdict:   finding.AssessmentApproved,
		Summary:   "核对了发布前的读取失败只在写入阶段之前发生，草稿与结论文本保持不变。",
		Direction: "补发前重新确认账号、head 与草稿状态，恢复后只补一次。",
	})
	run := testAttempt("run-160-"+lang, "klarkxy/margo", 160, state.OutcomeSucceeded)
	run.Trigger = policy.TriggerWatch
	run.DraftID = d.ID
	run.Head = d.HeadSHA
	run.Publish = &state.Publication{
		Status:  engine.PublicationDeferred,
		Reason:  "github_read_server",
		RetryAt: time.Now().Add(3 * time.Minute).Truncate(time.Minute),
		Account: "klarkxy",
	}
	cfg := store.DefaultConfig()
	// The deferral only exists while auto-post is enabled; the footer must
	// agree with the publication state.
	cfg.Watch.AutoPost = true
	cfg.Repos = []store.RepoConfig{{Name: "klarkxy/margo", WatchMode: store.RepoWatchInclude}}
	f := &detailHistoryClient{
		fakeClient: &fakeClient{
			status:   api.Status{Language: lang, APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"},
			cfg:      cfg,
			hasCfg:   true,
			prs:      []engine.PRView{t04PRFor(d)},
			drafts:   []store.Draft{d},
			attempts: []engine.AttemptView{run},
		},
		history: []engine.AttemptView{run},
	}
	m := NewModel(f)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	m.Select("klarkxy/margo", 160)
	return m, d, run
}

func TestWorkbenchShots05DeferredPublication(t *testing.T) {
	if os.Getenv("MARGO_WORKBENCH_SHOTS") == "" {
		t.Skip()
	}
	for _, lang := range []string{"zh", "en", "ja"} {
		for _, size := range []struct {
			name    string
			w, h    int
			compact bool
		}{
			{"wide", 1180, 760, false},
			{"narrow", 480, 750, true},
		} {
			m, d, run := publicationDeferredFixture(t, lang)
			reason := m.publicationReasonText(run.Publish.Reason)
			retry := fmt.Sprintf(m.Text("autoPostRetryAt"), run.Publish.RetryAt.Local().Format("01-02 15:04"))
			next := m.Text("autoPostNextOptional")
			m.compactDetail = size.compact
			v := ui.NewTester(m.View, size.w, size.h)
			baselineSettle(t, m, v, func(*ui.Tester) bool { return v.HasText(m.Text("publish")) || v.HasText(m.Text("draftPreviewPublish")) })
			if err := v.Click(fmt.Sprintf("%s %d", m.Text("historyTab"), 1)); err != nil {
				t.Fatalf("%s %s: history tab: %v", lang, size.name, err)
			}
			baselineSettle(t, m, v, func(v *ui.Tester) bool {
				return m.historyDraft == d.ID && v.HasText(reason) && v.HasText(retry) && v.HasText(next)
			})
			name := fmt.Sprintf("publication-deferred-%s-%s", lang, size.name)
			baselineNoOverflow(t, v, baselineSize{name: name, w: size.w, h: size.h})
			baselineShot(t, name, v)
		}
	}
}
