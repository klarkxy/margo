package review

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
)

func TestInitialPartsCacheL1(t *testing.T) {
	common := CommonPrompts{Repository: "repo-rules", Change: "diff-body"}

	survey := surveyInitialParts(common, "survey-task")
	if survey[0].Cache {
		t.Fatal("surveyInitialParts should not mark L1 Cache=true")
	}
	if !survey[1].Cache {
		t.Fatal("surveyInitialParts should mark L2 Cache=true")
	}

	group := initialParts(common, "group-task")
	if !group[0].Cache || !group[1].Cache {
		t.Fatalf("initialParts should mark both L1 and L2 Cache=true, got L1=%v L2=%v", group[0].Cache, group[1].Cache)
	}
}

func TestMarkLastPartCacheSkipsThinking(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Parts: []llm.Part{{Kind: llm.PartText, Text: "hi"}}},
		{Role: "assistant", Parts: []llm.Part{
			{Kind: llm.PartText, Text: "summary"},
			{Kind: llm.PartReasoning, Text: "internal"},
		}},
	}
	marked := markLastPartCache(msgs)
	if !marked[1].Parts[0].Cache {
		t.Fatal("expected last non-reasoning part to be marked Cache=true")
	}
	if marked[1].Parts[1].Cache {
		t.Fatal("reasoning part must not be marked Cache=true")
	}
	if msgs[1].Parts[0].Cache {
		t.Fatal("markLastPartCache must not mutate caller slice")
	}
}

func TestDifferentLanguageGroupsShareByteIdenticalL0ToL2Prefixes(t *testing.T) {
	goFile := &diff.File{
		Path: "api/server.go", Status: diff.StatusModified, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "package api"}}}},
	}
	sqlFile := &diff.File{
		Path: "db/001_migrate.sql", Status: diff.StatusAdded, Added: 2,
		Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 2, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "CREATE INDEX idx ON t(a);"}}}},
	}
	input := &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Repository rules always win."}},
		Diff:  &diff.Set{Files: []*diff.File{goFile, sqlFile}},
	}
	common := BuildCommon(input, "en")

	// L0-L2 must NEVER contain built-in checklist markers.
	for name, prefix := range map[string]string{"L0": common.System, "L1": common.Repository, "L2": common.Change} {
		if strings.Contains(prefix, "## Language and domain checklists") ||
			strings.Contains(prefix, "# Go review checklist") ||
			strings.Contains(prefix, "# SQL and migration review checklist") {
			t.Fatalf("%s must not contain language checklists:\n%s", name, prefix)
		}
	}

	groupGo := plan.Group{Index: 1, Items: []plan.Item{{File: goFile}}}
	groupSQL := plan.Group{Index: 2, Items: []plan.Item{{File: sqlFile}}}

	goParts := initialParts(common, ReviewTask(groupGo, 2, common.FullDiff, "en"))
	sqlParts := initialParts(common, ReviewTask(groupSQL, 2, common.FullDiff, "en"))
	surveyParts := surveyInitialParts(common, SurveyTaskForInput(input, "en"))

	if goParts[0].Text != sqlParts[0].Text || goParts[0].Text != surveyParts[0].Text {
		t.Fatal("L1 prefix differs across language groups and survey")
	}
	if goParts[1].Text != sqlParts[1].Text || goParts[1].Text != surveyParts[1].Text {
		t.Fatal("L2 prefix differs across language groups and survey")
	}
	if !strings.Contains(goParts[2].Text, "# Go review checklist") || strings.Contains(goParts[2].Text, "# SQL and migration review checklist") {
		t.Fatalf("Go group L3 task has wrong checklist:\n%s", goParts[2].Text)
	}
	if !strings.Contains(sqlParts[2].Text, "# SQL and migration review checklist") || strings.Contains(sqlParts[2].Text, "# Go review checklist") {
		t.Fatalf("SQL group L3 task has wrong checklist:\n%s", sqlParts[2].Text)
	}
	if !strings.Contains(surveyParts[2].Text, `<rules for="api/server.go">`) || !strings.Contains(surveyParts[2].Text, `<rules for="db/001_migrate.sql">`) {
		t.Fatalf("Survey L3 task missing multi-language <rules> blocks:\n%s", surveyParts[2].Text)
	}
}
