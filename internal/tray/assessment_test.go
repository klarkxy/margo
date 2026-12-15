package tray

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func TestDetailViewRendersAssessmentCardForZeroFindingDraft(t *testing.T) {
	cfg := store.DefaultConfig()
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
	d := draft("d-assess")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 206, "abcdef123456"
	d.Findings = nil
	d.Assessment = &finding.Assessment{
		Verdict:   finding.AssessmentNeedsDecision,
		Summary:   "核验了 `internal/review/run.go` (planner -> reviewer) 与 `internal/sink/github.go` 的评估链路。",
		Direction: "建议确认在分组数 < 上限时是否保留单组快速路径上的方向评估输出。",
	}
	pr := testPRView("klarkxy/margo", 206)
	pr.Head = d.HeadSHA
	f := &fakeClient{
		status: status,
		cfg:    cfg,
		hasCfg: true,
		prs:    []engine.PRView{pr},
		drafts: []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select("klarkxy/margo", 206)
	var texts []string
	deadline := time.Now().Add(15 * time.Second)
	for {
		groups := m.Groups()
		detailView := ui.NewTester(func(c *ui.Context) { m.detail(c, groups, groups) }, 900, 600)
		texts = detailView.Texts()
		if (detailView.HasText("审查摘要") && detailView.HasText("方向评估")) || time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{
		"审查摘要",
		"需要决定",
		"方向评估",
		"核验了 `internal/review/run.go` (planner -> reviewer) 与 `internal/sink/github.go` 的评估链路。",
		"建议确认在分组数 < 上限时是否保留单组快速路径上的方向评估输出。",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("detail view missing %q in texts:\n%s", want, joined)
		}
	}
	for _, entity := range []string{"&lt;", "&gt;"} {
		if strings.Contains(joined, entity) {
			t.Fatalf("detail view leaked HTML entity %q in texts:\n%s", entity, joined)
		}
	}
}

func TestDetailViewRendersVerdictOnlyAssessmentCard(t *testing.T) {
	cfg := store.DefaultConfig()
	status := api.Status{Language: "zh", APIVersion: api.APIVersion, FormatVersion: state.FormatVersion, Version: "dev"}
	d := draft("d-verdict-only")
	d.Owner, d.Repo, d.Number, d.HeadSHA = "klarkxy", "margo", 206, "abcdef123456"
	d.Findings = nil
	d.Assessment = &finding.Assessment{
		Verdict: finding.AssessmentNeedsDecision,
	}
	pr := testPRView("klarkxy/margo", 206)
	pr.Head = d.HeadSHA
	f := &fakeClient{
		status: status,
		cfg:    cfg,
		hasCfg: true,
		prs:    []engine.PRView{pr},
		drafts: []store.Draft{d},
	}
	m := NewModel(f)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Select("klarkxy/margo", 206)
	var texts []string
	deadline := time.Now().Add(15 * time.Second)
	for {
		groups := m.Groups()
		detailView := ui.NewTester(func(c *ui.Context) { m.detail(c, groups, groups) }, 900, 600)
		texts = detailView.Texts()
		if (detailView.HasText("审查摘要") && detailView.HasText("需要决定")) || time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"审查摘要", "需要决定"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("verdict-only detail view missing %q in texts:\n%s", want, joined)
		}
	}
}
