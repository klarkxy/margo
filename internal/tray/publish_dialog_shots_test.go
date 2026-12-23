package tray

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// publishShotClient is a fake service for the publish and discard dialog
// screenshots: it returns a full preview body and can hold a post in flight
// so the submitting state is captured without touching GitHub.
type publishShotClient struct {
	*fakeClient
	preview     string
	postStarted chan struct{}
	releasePost chan struct{}
}

func (f *publishShotClient) DraftPreview(_ context.Context, id string, drop []string) (store.Draft, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewIDs = append(f.previewIDs, id)
	f.previewDrops = append([]string(nil), drop...)
	for _, d := range f.drafts {
		if d.ID == id {
			return d, f.preview, nil
		}
	}
	return store.Draft{}, "", store.ErrDraftNotFound
}

func (f *publishShotClient) PostDraft(_ context.Context, id string, drop []string) (runner.PostResult, error) {
	f.mu.Lock()
	f.postCalls++
	f.postDrops = append([]string(nil), drop...)
	f.mu.Unlock()
	if f.postStarted != nil {
		f.postStarted <- struct{}{}
	}
	if f.releasePost != nil {
		<-f.releasePost
	}
	return runner.PostResult{}, nil
}

func publishShotPreview(lang string) string {
	long := baselineLongText[lang]
	switch lang {
	case "en":
		return fmt.Sprintf("Posting 2 review findings to klarkxy/margo#154 (head 32cca84).\n\nSummary\n%s\n\nInline findings\n1. internal/tray/model.go:983-991 %s\n2. internal/tray/view.go:218-223 %s\n\nDropped locally\n- internal/api/client.go:77-80 timeout strategy needs a check.", long.summary, long.title, long.direction)
	case "ja":
		return fmt.Sprintf("klarkxy/margo#154（コミット 32cca84）にレビュー指摘 2 件を投稿します。\n\n概要\n%s\n\nインライン指摘\n1. internal/tray/model.go:983-991 %s\n2. internal/tray/view.go:218-223 %s\n\nローカルで除外\n- internal/api/client.go:77-80 タイムアウト方針の確認。", long.summary, long.title, long.direction)
	default:
		return fmt.Sprintf("将向 klarkxy/margo#154（提交 32cca84）发布 2 条审查意见。\n\n总体结论\n%s\n\n行内意见\n1. internal/tray/model.go:983-991 %s\n2. internal/tray/view.go:218-223 %s\n\n本地跳过\n- internal/api/client.go:77-80 确认慢速连接下的超时策略。", long.summary, long.title, long.direction)
	}
}

type publishShotOptions struct {
	reconcile bool
	posting   bool
}

func publishShotFixture(t *testing.T, lang string, opts publishShotOptions) (*Model, *publishShotClient, store.Draft, runner.PostResult) {
	t.Helper()
	long := baselineLongText[lang]
	cfg := store.DefaultConfig()
	cfg.Repos = []store.RepoConfig{{Name: baselineRepo, WatchMode: store.RepoWatchInclude}}
	c := &publishShotClient{
		fakeClient: &fakeClient{
			status:      baselineStatus(lang),
			cfg:         cfg,
			hasCfg:      true,
			githubLogin: "klarkxy",
		},
		preview: publishShotPreview(lang),
	}
	d := draft("draft-7f3a2c9e")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 154, "32cca84f9a1b"
	d.Title = long.title
	d.Findings = []finding.Finding{
		{ID: "race", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "internal/tray/model.go", StartLine: 983, EndLine: 991, Title: long.title, Scenario: long.summary},
		{ID: "cache", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "internal/tray/view.go", StartLine: 218, EndLine: 223, Title: long.direction},
		{ID: "timeout", Kind: finding.KindInvestigate, Severity: finding.SeverityWarning, Path: "internal/api/client.go", StartLine: 77, EndLine: 80, Title: long.provider},
	}
	other := draft("draft-other")
	other.Owner, other.Repo, other.Number = "klarkxy", "margo", 151
	receipt := runner.PostResult{
		ReviewID: 701,
		HTMLURL:  "https://github.com/klarkxy/margo/pull/154#pullrequestreview-701",
		Warnings: []string{"部分行内意见写入失败，可重新核对发布结果。"},
	}
	if lang == "en" {
		receipt.Warnings = []string{"Some inline comments could not be written; reconcile the publish result."}
	}
	if lang == "ja" {
		receipt.Warnings = []string{"一部のインラインコメントを書き込めませんでした。投稿結果を照合してください。"}
	}
	if opts.reconcile {
		d.PublishIntent = &store.PublishIntent{ID: "intent-9f2c", Dropped: []string{"b"}}
		d.Posted = &store.PostRecord{ReviewID: receipt.ReviewID, HTMLURL: receipt.HTMLURL}
	}
	c.drafts = []store.Draft{d, other}
	run := testAttempt("run-154", baselineRepo, 154, state.OutcomeSucceeded)
	run.Head, run.DraftID = d.HeadSHA, d.ID
	c.attempts = []engine.AttemptView{run}
	selected := testPRView(baselineRepo, 154)
	selected.Head, selected.Title, selected.Author = d.HeadSHA, long.title, "klarkxy"
	c.prs = []engine.PRView{selected, testPRView(baselineRepo, 151)}
	if opts.posting {
		c.postStarted = make(chan struct{}, 1)
		c.releasePost = make(chan struct{})
	}
	m := NewModel(c)
	m.SetWindowVisible(true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select(baselineRepo, 154)
	m.SetDropped(d.ID, "b", true)
	return m, c, d, receipt
}

func TestZZShotsPublishDialog(t *testing.T) {
	dir := os.Getenv("MARGO_WORKBENCH_SHOTS")
	if dir == "" {
		t.Skip("set MARGO_WORKBENCH_SHOTS to render publish dialog screenshots")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	shot := func(t *testing.T, m *Model, lang, scenario string, size baselineSize, want func(*ui.Tester) bool) {
		t.Helper()
		m.compactDetail = size.w < 780
		v := ui.NewTester(m.View, size.w, size.h)
		baselineSettle(t, m, v, want)
		baselineNoOverflow(t, v, size)
		baselineShot(t, fmt.Sprintf("%s-%s-%dx%d", scenario, lang, size.w, size.h), v)
	}
	ctx := context.Background()

	for _, lang := range baselineLanguages {
		t.Run("preview-"+lang, func(t *testing.T) {
			m, _, d, _ := publishShotFixture(t, lang, publishShotOptions{})
			if err := m.PreparePublish(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			confirm := m.publishState()
			title := m.Text("confirmPublish")
			kept := fmt.Sprintf(m.Text("keptCount"), 2, 2)
			for _, size := range baselineSizes {
				shot(t, m, lang, "publish-preview", size, func(v *ui.Tester) bool {
					return confirm != nil && v.HasText(title) && v.HasText(kept)
				})
			}
		})

		t.Run("reconcile-"+lang, func(t *testing.T) {
			m, _, d, receipt := publishShotFixture(t, lang, publishShotOptions{reconcile: true})
			if err := m.PreparePublish(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			title := m.Text("reconcileDraft")
			intent := fmt.Sprintf(m.Text("publishIntentID"), "intent-9f2c")
			link := fmt.Sprintf("%s: #%d", m.Text("openGitHub"), receipt.ReviewID)
			for _, size := range baselineSizes {
				shot(t, m, lang, "publish-reconcile", size, func(v *ui.Tester) bool {
					return v.HasText(title) && v.HasText(intent) && v.HasText(link)
				})
			}
		})

		t.Run("posting-"+lang, func(t *testing.T) {
			m, c, d, _ := publishShotFixture(t, lang, publishShotOptions{posting: true})
			if err := m.PreparePublish(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			confirm := m.publishState()
			done := make(chan error, 1)
			go func() { done <- m.ConfirmPublish(ctx, confirm) }()
			select {
			case <-c.postStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("posting never started")
			}
			title := m.Text("publishingDraft")
			for _, size := range baselineSizes {
				shot(t, m, lang, "publish-posting", size, func(v *ui.Tester) bool {
					return m.isPostingDraft(d.ID) && v.HasText(title)
				})
			}
			close(c.releasePost)
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("posting failed: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("posting never finished")
			}
		})

		t.Run("discard-"+lang, func(t *testing.T) {
			m, _, d, _ := publishShotFixture(t, lang, publishShotOptions{})
			m.requestDiscard(d)
			question := m.Text("discardDraftQuestion")
			for _, size := range baselineSizes {
				shot(t, m, lang, "discard-confirm", size, func(v *ui.Tester) bool {
					return v.HasText(question)
				})
			}
			// A narrower window forces the wrapped action row branch.
			wrapped := ui.NewTester(m.discardDialog, 190, 520)
			baselineSettle(t, m, wrapped, func(v *ui.Tester) bool { return v.HasText(question) })
			cancelRect := roleButton(t, wrapped, m.Text("cancel"))
			confirmRect := roleButton(t, wrapped, m.Text("discardDraftConfirm"))
			if rectsOverlap(cancelRect, confirmRect) || confirmRect.Y < cancelRect.Y+cancelRect.H-0.5 {
				t.Fatalf("wrapped discard actions did not stack cleanly: cancel=%+v confirm=%+v", cancelRect, confirmRect)
			}
			baselineShot(t, fmt.Sprintf("discard-confirm-wrap-%s-190x520", lang), wrapped)
		})
	}
}
