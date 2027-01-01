package gh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func issueTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &Client{BaseURL: server.URL, Token: "token", HTTP: server.Client()}
}

func TestDiscoverIssues(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" || r.Method != "POST" {
			t.Errorf("unexpected request %v", r.URL)
		}
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":9,"repository":{"nameWithOwner":"O/R"}},{"number":4,"repository":{"nameWithOwner":"o/r"}},{"number":8,"repository":{"nameWithOwner":"o/foreign"}},{"number":99,"repository":{"nameWithOwner":"o/r"}}]}}}}}`)
	})
	body := "#1 #2 #3 fixes #4 RESOLVED: O/R#2 closes https://github.com/o/r/pull/3 #99 other/r#7 [#15](https://github.com/other/r/issues/15) `#6`\n~~~go\n#5\n~~~\n    #10\nfixed [#11](https://github.com/o/r/issues/11)"
	refs, warn := client.DiscoverIssues(context.Background(), "o", "r", 99, body)
	want := []IssueRef{{9, "closing", "closingIssuesReferences"}, {4, "closing", "closingIssuesReferences"}, {2, "requirement", "body"}, {11, "requirement", "body"}, {1, "mention", "body"}, {3, "related PR", "body"}}
	if warn != "" || !slices.Equal(refs, want) {
		t.Fatalf("refs=%v warning=%q", refs, warn)
	}
}

func TestDiscoverIssuesPartialAndLimit(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"errors":[{"message":"secret"}],"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[{"number":42,"repository":{"nameWithOwner":"o/r"}}]}}}}}`)
	})
	refs, warn := client.DiscoverIssues(context.Background(), "o", "r", 99, "#1 #2 #3 #4 #5 #6 #7 #8 #9 #10 #11 #12 #13 closes #14")
	if len(refs) != 12 || refs[0].Number != 42 || refs[1].Number != 14 || refs[11].Number != 10 || !strings.Contains(warn, "12") || !strings.Contains(warn, "incomplete") || strings.Contains(warn, "secret") {
		t.Fatalf("refs=%v warning=%q", refs, warn)
	}
}

func TestDiscoverIssuesFallback(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "secret", http.StatusForbidden) })
	refs, warn := client.DiscoverIssues(context.Background(), "o", "r", 99, "fixes #4")
	if !slices.Equal(refs, []IssueRef{{4, "requirement", "body"}}) || warn == "" || strings.Contains(warn, "secret") {
		t.Fatalf("refs=%v warning=%q", refs, warn)
	}
	_, err := client.GetIssue(context.Background(), "o", "r", 4)
	if IssueReadError(err) != "permission denied" {
		t.Fatalf("unsafe label %q", IssueReadError(err))
	}
}

func TestGetIssueNumberMismatch(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/issues/1" {
			t.Errorf("unexpected request %s", r.URL)
		}
		fmt.Fprint(w, `{"number":2,"comments":1}`)
	})
	if _, err := client.GetIssue(context.Background(), "o", "r", 1); err == nil {
		t.Fatal("accepted a different issue")
	}
}

func TestDiscussionPage(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/issues/7/comments" || q.Get("per_page") != "20" || q.Get("page") != "3" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, `[{"id":5000000000,"user":{"login":"alice"},"body":"first","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-02-01T00:00:00Z"},{"id":5000000001,"user":null,"body":"second"}]`)
	})
	got, err := client.DiscussionPage(context.Background(), "o", "r", 7, 3)
	want := []DiscussionComment{
		{ID: 5000000000, Author: "alice", Body: "first", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-02-01T00:00:00Z"},
		{ID: 5000000001, Body: "second"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("comments=%+v err=%v", got, err)
	}
}

func TestGetIssueRecentDiscussion(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, `{"number":1,"comments":12,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-02-01T00:00:00Z"}`)
		case "/repos/o/r/issues/1/comments":
			switch r.URL.Query().Get("page") {
			case "3":
				fmt.Fprint(w, `[{"body":"11"},{"body":"12"}]`)
			case "2":
				fmt.Fprint(w, `[{"body":"6"},{"body":"7"},{"body":"8"},{"body":"9"},{"body":"10"}]`)
			default:
				t.Errorf("unexpected page %s", r.URL)
			}
		case "/repos/o/r/issues/2":
			fmt.Fprint(w, `{"number":2,"comments":12,"pull_request":{}}`)
		case "/repos/o/r/issues/3":
			fmt.Fprint(w, `{"number":3,"comments":0}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
	})
	issue, err := client.GetIssue(context.Background(), "o", "r", 1)
	if err != nil || issue.CommentCount != 12 || len(issue.Comments) != 5 || issue.Comments[0].Body != "8" || issue.Comments[4].Body != "12" {
		t.Fatalf("issue=%+v err=%v", issue, err)
	}
	if issue.CreatedAt != "2026-01-01T00:00:00Z" || issue.UpdatedAt != "2026-02-01T00:00:00Z" {
		t.Fatalf("issue timestamps = %q, %q", issue.CreatedAt, issue.UpdatedAt)
	}
	for _, n := range []int{2, 3} {
		issue, err = client.GetIssue(context.Background(), "o", "r", n)
		if err != nil || issue.IsPR != (n == 2) || len(issue.Comments) != 0 || issue.DiscussionError != "" {
			t.Fatalf("issue=%+v err=%v", issue, err)
		}
	}
}

func TestBodyIssueRefsChineseAndEnglishKeywords(t *testing.T) {
	body := strings.Join([]string{
		"关联需求 #101",
		"相关需求#102",
		"需求：#103",
		"修复 #104、#105",
		"解决 #106",
		"**需求**: #107",
		"Part of #205",
		"Fixes #206, #207, and #208",
		"Implements #209 and #210",
		"关联 #301",
		"相关 #302",
		"Ref #303",
		"See #304",
		"Related to #305",
		"plain #306",
		"本 PR 不相关 #307，遗留问题未解决 #308，非需求 #309，已关闭 #310",
		"修复 https://github.com/o/r/pull/401",
		"修复 other/r#501",
		"修复 #99",
	}, "\n")
	got := bodyIssueRefs(body, "o", "r", 99)
	want := []IssueRef{
		{101, "requirement", "body"},
		{102, "requirement", "body"},
		{103, "requirement", "body"},
		{104, "requirement", "body"},
		{105, "requirement", "body"},
		{106, "requirement", "body"},
		{107, "requirement", "body"},
		{205, "requirement", "body"},
		{206, "requirement", "body"},
		{207, "requirement", "body"},
		{208, "requirement", "body"},
		{209, "requirement", "body"},
		{210, "requirement", "body"},
		{301, "mention", "body"},
		{302, "mention", "body"},
		{303, "mention", "body"},
		{304, "mention", "body"},
		{305, "mention", "body"},
		{306, "mention", "body"},
		{307, "mention", "body"},
		{308, "mention", "body"},
		{309, "mention", "body"},
		{310, "mention", "body"},
		{401, "related PR", "body"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got=%+v\nwant=%+v", got, want)
	}
}

func TestDiscoverIssuesWeakMentionsDoNotCrowdOutFixes(t *testing.T) {
	client := issueTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":{"repository":{"pullRequest":{"closingIssuesReferences":{"nodes":[]}}}}}`)
	})
	body := "See #1 Ref #2 Related #3 关联 #4 相关 #5 See #6 Ref #7 Related #8 关联 #9 相关 #10 See #11 Ref #12\nFixes #50"
	refs, warn := client.DiscoverIssues(context.Background(), "o", "r", 99, body)
	if len(refs) != 12 || refs[0].Number != 50 || refs[0].Relation != "requirement" || !strings.Contains(warn, "12") {
		t.Fatalf("refs=%+v warn=%q", refs, warn)
	}
}
