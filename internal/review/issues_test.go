package review

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/source"
)

func TestIssueCatalogBudget(t *testing.T) {
	pr := &source.PRRef{Owner: "o", Repo: "r", DiscoveryNote: "formal links unavailable", Issues: []source.LinkedIssue{
		{Number: 1, Relation: "mention", Body: "background note"},
		{Number: 2, Relation: "related PR", Body: "hidden PR"},
		{Number: 3, Relation: "mention", ReadError: "permission denied"},
	}}
	for i := 4; i <= 12; i++ {
		pr.Issues = append(pr.Issues, source.LinkedIssue{Number: i, Relation: "closing", Title: strings.Repeat("题", 160), Body: strings.Repeat("文", 9000), CommentCount: 80, Comments: []source.IssueComment{{Body: strings.Repeat("讨", 2000)}}})
	}
	got := issueCatalog(pr)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) > catalogRunes || strings.Contains(got, "hidden") {
		t.Fatalf("invalid catalog (%d bytes)", len(got))
	}
	for _, s := range []string{"background note", "formal links unavailable", "#1 [mention]", "#2 [related PR]", "body omitted from catalog (use read_discussion kind=body)", "permission denied", "#12 [closing]", "### #12\n\n文", "80 comments", "[issue truncated]", "[comment truncated]", "discussion truncated"} {
		if !strings.Contains(got, s) {
			t.Errorf("missing %q", s)
		}
	}
}

func TestIssueCatalogSharedAcrossReviewPaths(t *testing.T) {
	for _, path := range []string{"survey", "groups", "empty"} {
		t.Run(path, func(t *testing.T) {
			in := surveyTestInput(t)
			in.Mode = source.ModePR
			in.PR = &source.PRRef{Owner: "o", Repo: "r", Number: 7}
			if path != "empty" {
				in.PR.Issues = []source.LinkedIssue{{Number: 12, Relation: "closing", Source: "GitHub", Body: "fixed requirement", DiscussionError: "permission denied"}}
			}
			if path == "empty" {
				in.Diff.Files = in.Diff.Files[:1]
			}
			artifacts, err := NewArtifacts()
			if err != nil {
				t.Fatal(err)
			}
			survey := &surveyRoleStreamer{}
			opts := Options{Input: in, Client: survey, Model: "fake", Plan: "survey", Artifacts: artifacts, Language: "en"}
			if path == "groups" {
				opts.Plan = "groups"
			}
			common := BuildCommon(in, "en")
			if _, err := Run(context.Background(), opts); err != nil {
				t.Fatal(err)
			}
			requests, want := survey.requests, 4
			if len(requests) != want {
				t.Fatalf("got %d requests, want %d", len(requests), want)
			}
			for _, req := range requests {
				parts := req.Messages[0].Parts
				if req.System != common.System || parts[0].Text != common.Repository || parts[1].Text != common.Change {
					t.Fatal("shared prefix changed")
				}
				if path == "empty" {
					if strings.Contains(parts[1].Text, "## Linked issues") {
						t.Fatal("empty catalog")
					}
					continue
				}
				for _, text := range []string{"#12 [closing]", "fixed requirement", "discussion not loaded (permission denied)"} {
					if !strings.Contains(parts[1].Text, text) {
						t.Errorf("missing %q", text)
					}
				}
			}
			if path != "empty" {
				opts.Checkpoints = NewCheckpointStore(t.TempDir())
				key := ComputeInputFingerprint(common, opts)
				first, release := beginCheckpoint(opts, common, key)
				first.recordSurveyDone(agent.Result{Text: "old summary"}, AgentReport{}, "task")
				release()
				in.PR.Issues[0].Body = "changed requirement"
				current := BuildCommon(in, "en")
				second, release := beginCheckpoint(opts, current, ComputeInputFingerprint(current, opts))
				defer release()
				if second.cp.SurveyDone {
					t.Fatal("reused stale checkpoint after requirement edit")
				}
			}
		})
	}
}

func TestIssueCatalogFairDiscussion(t *testing.T) {
	for _, n := range []int{2, 12} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			pr := &source.PRRef{Owner: "o", Repo: "r"}
			for i := 1; i <= n; i++ {
				item := source.LinkedIssue{Number: i, Relation: "closing", CommentCount: 5}
				if n == 12 {
					item.Body = strings.Repeat("需", 5000)
				}
				for j := 1; j <= 5; j++ {
					item.Comments = append(item.Comments, source.IssueComment{Author: "alice", Body: fmt.Sprintf("决定%d-%d%s结论%d-%d", i, j, strings.Repeat("字", 580), i, j)})
				}
				pr.Issues = append(pr.Issues, item)
			}
			got := issueCatalog(pr)
			if !utf8.ValidString(got) || utf8.RuneCountInString(got) > 18000 {
				t.Fatal("invalid catalog")
			}
			for i := 1; i <= n; i++ {
				count := strings.Count(got, fmt.Sprintf("#### Comment by alice on #%d\n", i))
				_, row, ok := strings.Cut(got, fmt.Sprintf("- #%d [", i))
				row, _, _ = strings.Cut(row, "\n")
				if !ok || !strings.Contains(row, fmt.Sprintf("%d discussion excerpts", count)) || !strings.Contains(got, fmt.Sprintf("决定%d-5", i)) || !strings.Contains(got, fmt.Sprintf("结论%d-5", i)) {
					t.Fatalf("issue #%d rendered %d, row %q, latest decision missing or count wrong", i, count, row)
				}
				if n == 2 && count != 5 {
					t.Errorf("spare budget unused for #%d", i)
				}
				if n == 12 && (count == 0 || count >= 5 || !strings.Contains(row, fmt.Sprintf("%d omitted", 5-count))) {
					t.Errorf("inaccurate coverage for #%d: %s", i, row)
				}
			}
		})
	}
}

func TestMentionBodiesRedistributeUnusedBudget(t *testing.T) {
	pr := &source.PRRef{}
	for i := 1; i <= 12; i++ {
		size := 255
		if i == 1 {
			size = 4850
		}
		pr.Issues = append(pr.Issues, source.LinkedIssue{Number: i, Relation: "mention", Body: strings.Repeat("界", size)})
	}
	got := issueCatalog(pr)
	if strings.Count(got, "界") != 4850+11*255 || strings.Count(got, "[mention]") != 24 || strings.Contains(got, "omitted") || strings.Contains(got, "truncated") {
		t.Fatal("expected all twelve background bodies in full")
	}
}

func TestMentionBodiesPreserveRequirementsAndReadStatus(t *testing.T) {
	pr := &source.PRRef{Issues: []source.LinkedIssue{
		{Number: 1, Relation: "mention", Body: strings.Repeat("文", 9000)},
		{Number: 2, Relation: "mention", Body: "   "},
		{Number: 3, Relation: "mention", Body: "unread", ReadError: "permission denied"},
		{Number: 4, Relation: "closing", Body: strings.Repeat("需", 3900)},
		{Number: 5, Relation: "requirement", Body: strings.Repeat("求", 3900)},
	}}
	got := issueCatalog(pr)
	for _, want := range []string{"empty body", "not loaded (permission denied)", "### #1 [mention]\n\n文", "[issue truncated]", pr.Issues[3].Body, pr.Issues[4].Body} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %.40s", want)
		}
	}
	if strings.Contains(got, "unread") || utf8.RuneCountInString(got) > catalogRunes {
		t.Fatal("unexpected body coverage")
	}
	var b strings.Builder
	b.WriteString(strings.Repeat("需", issueBodyRunes-100))
	appendMentionBodies(&b, pr.Issues[:1], make([]string, 1), strings.TrimSpace)
	if utf8.RuneCountInString(b.String()) != issueBodyRunes || !strings.HasSuffix(b.String(), "[issue truncated]") {
		t.Fatal("expected a truncated mention to fill the remaining budget")
	}
	b.Reset()
	b.WriteString(strings.Repeat("a", issueBodyRunes-20))
	rows := make([]string, 1)
	appendMentionBodies(&b, pr.Issues[:1], rows, strings.TrimSpace)
	if !strings.Contains(rows[0], "body omitted from catalog (use read_discussion kind=body)") || b.Len() != issueBodyRunes-20 {
		t.Fatal("expected on-demand fallback")
	}
}
