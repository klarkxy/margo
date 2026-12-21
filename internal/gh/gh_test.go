package gh

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseRef(t *testing.T) {
	tests := []struct {
		in          string
		owner, repo string
		number      int
		wantErr     bool
	}{
		{in: "owner/repo#123", owner: "owner", repo: "repo", number: 123},
		{in: "o-r/r.r#1", owner: "o-r", repo: "r.r", number: 1},
		{in: "https://github.com/owner/repo/pull/42", owner: "owner", repo: "repo", number: 42},
		{in: "https://github.com/owner/repo/pull/42/files", owner: "owner", repo: "repo", number: 42},
		{in: "https://github.com/owner/repo/pull/42?x=1#discussion", owner: "owner", repo: "repo", number: 42},
		{in: "https://github.com/owner/repo/pull/42/commits/abc", owner: "owner", repo: "repo", number: 42},
		{in: "owner/repo", wantErr: true},
		{in: "owner/repo#0", wantErr: true},
		{in: "owner/repo#x", wantErr: true},
		{in: "owner/repo#+1", wantErr: true},
		{in: "owner/repo/extra#1", wantErr: true},
		{in: "http://github.com/owner/repo/pull/1", wantErr: true},
		{in: "https://example.com/owner/repo/pull/1", wantErr: true},
		{in: "https://github.com/owner/repo/issues/1", wantErr: true},
		{in: "https://github.com/owner/repo/pull/x", wantErr: true},
	}
	for _, tt := range tests {
		owner, repo, n, err := ParseRef(tt.in)
		if tt.wantErr {
			if err == nil {
				t.Errorf("%s: expected error, got %s/%s#%d", tt.in, owner, repo, n)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tt.in, err)
			continue
		}
		if owner != tt.owner || repo != tt.repo || n != tt.number {
			t.Errorf("%s: got %s/%s#%d", tt.in, owner, repo, n)
		}
	}
}

func TestMatchRemote(t *testing.T) {
	tests := []struct {
		remote string
		want   bool
	}{
		{"https://github.com/owner/repo", true},
		{"https://github.com/owner/repo.git", true},
		{"https://github.com/owner/repo/", true},
		{"https://github.com/OWNER/REPO", true},
		{"git@github.com:owner/repo", true},
		{"git@github.com:owner/repo.git", true},
		{"git@github.com:owner/repo.git/", true},
		{"ssh://git@github.com/owner/repo", true},
		{"ssh://git@github.com/owner/repo.git", true},
		{"ssh://git@github.com/owner/repo.git/", true},
		{"https://github.com/owner/other", false},
		{"https://github.com/owner/repo/extra", false},
		{"https://example.com/owner/repo", false},
		{"http://github.com/owner/repo", false},
		{"git@example.com:owner/repo", false},
		{"ssh://github.com/owner/repo", false},
		{"ssh://git@github.com/owner/repo/extra", false},
	}
	for _, tt := range tests {
		if got := MatchRemote(tt.remote, "owner", "repo"); got != tt.want {
			t.Errorf("%s: got %v want %v", tt.remote, got, tt.want)
		}
	}
}

func TestGetPRAndHeaders(t *testing.T) {
	const token = "secret-token-for-test"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls/7" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("bad authorization header")
		}
		if r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" || r.Header.Get("User-Agent") != "margo" {
			t.Errorf("missing GitHub headers: %#v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"number":7,"title":"title","body":"body","state":"open","draft":false,"html_url":"https://github.com/o/r/pull/7","user":{"login":"alice"},"head":{"sha":"headsha"},"base":{"sha":"basesha","ref":"main"}}`))
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, Token: token, HTTP: server.Client()}
	pr, err := client.GetPR(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 7 || pr.Title != "title" || pr.Body != "body" || pr.Author != "alice" || pr.State != "open" || pr.HTMLURL == "" || pr.HeadSHA != "headsha" || pr.BaseSHA != "basesha" || pr.BaseRef != "main" {
		t.Fatalf("bad PR: %#v", pr)
	}
}

func TestCreateReviewPostsFixedCommentEvent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/pulls/7/reviews" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var payload struct {
			CommitID string `json:"commit_id"`
			Body     string `json:"body"`
			Event    string `json:"event"`
			Comments []struct {
				Path      string `json:"path"`
				Body      string `json:"body"`
				Line      int    `json:"line"`
				Side      string `json:"side"`
				StartLine int    `json:"start_line"`
				StartSide string `json:"start_side"`
			} `json:"comments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if payload.Event != "COMMENT" || payload.CommitID != "abc" || len(payload.Comments) != 1 || payload.Comments[0].Side != "RIGHT" || payload.Comments[0].StartSide != "RIGHT" {
			t.Errorf("bad review payload: %#v", payload)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":99,"html_url":"https://github.com/o/r/pull/7#pullrequestreview-99"}`))
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, HTTP: server.Client()}
	result, err := client.CreateReview(context.Background(), "o", "r", 7, ReviewRequest{
		CommitID: "abc",
		Body:     "body",
		Comments: []ReviewComment{{Path: "x.go", Body: "comment", Line: 12, Side: "RIGHT", StartLine: 10, StartSide: "RIGHT"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ID != 99 || !strings.Contains(result.HTMLURL, "pullrequestreview-99") {
		t.Fatalf("bad result: %#v", result)
	}
}

func TestAPIErrorContainsMessageAndErrorsButNotToken(t *testing.T) {
	const token = "secret-token-for-test"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test-Header", "must-not-appear")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"Validation Failed for secret-token-for-test","errors":[{"field":"line","code":"invalid","detail":"secret-token-for-test"}]}`))
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, Token: token, HTTP: server.Client()}
	_, err := client.GetPR(context.Background(), "o", "r", 7)
	if err == nil {
		t.Fatal("expected error")
	}
	text := err.Error()
	if !strings.Contains(text, "HTTP 422") || !strings.Contains(text, "Validation Failed") || !strings.Contains(text, `"field":"line"`) {
		t.Fatalf("error missing GitHub details: %s", text)
	}
	if strings.Contains(text, token) || strings.Contains(text, "must-not-appear") || strings.Contains(text, "X-Test-Header") {
		t.Fatalf("error leaked token or headers: %s", text)
	}
}

func TestNewClientTokenPrecedence(t *testing.T) {
	t.Setenv("GH_TOKEN", "gh-token")
	t.Setenv("GITHUB_TOKEN", "github-token")
	client, err := NewClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if client.Token != "gh-token" || client.BaseURL != "https://api.github.com" {
		t.Fatalf("bad client: base=%s token=%q", client.BaseURL, client.Token)
	}
	t.Setenv("GH_TOKEN", "")
	client, err = NewClient(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if client.Token != "github-token" {
		t.Fatalf("fallback token %q", client.Token)
	}
}

func TestIssueRefs(t *testing.T) {
	cases := []struct {
		body string
		want []int
	}{
		{"fixes #12 and #12 again", []int{12, 12}},
		{"owner/repo#13 then https://github.com/owner/repo/issues/14", []int{13, 14}},
		{"https://github.com/OWNER/REPO/pull/15", []int{15}},
		{"&#16 x#17 /#18 other/repo#19 #20", []int{20}},
		{"#1 #2 #3 #4", []int{1, 2, 3, 4}},
		{"use the color `#090812` here", nil},
		{"inline `#12` but real #13", []int{13}},
		{"```" + "\n" + "fixes #14" + "\n" + "```" + "\n" + "and #15", []int{15}},
		{"#016 is leading zero", nil},
		{"owner/repo#016 leading zero but cross-repo form keeps working for #7", []int{16, 7}},
	}
	for _, tc := range cases {
		var got []int
		for _, ref := range bodyIssueRefs(tc.body, "owner", "repo", 99) {
			got = append(got, ref.Number)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%q: got %v want %v", tc.body, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("%q: got %v want %v", tc.body, got, tc.want)
			}
		}
	}
	if got := bodyIssueRefs("#12", "owner", "repo", 12); len(got) != 0 {
		t.Fatalf("self was not excluded: %v", got)
	}
}

func TestGetIssueMapsFieldsAndCapsComments(t *testing.T) {
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/o/r/issues/12":
			fmt.Fprint(w, `{"number":12,"title":"issue title","body":"issue body","state":"open","user":{"login":"alice"}}`)
		case "/repos/o/r/issues/12/comments":
			if r.URL.Query().Get("per_page") != "5" {
				t.Errorf("per_page=%q", r.URL.Query().Get("per_page"))
			}
			fmt.Fprint(w, `[{"body":"c1","user":{"login":"u1"}},{"body":"c2","user":{"login":"u2"}},{"body":"c3","user":{"login":"u3"}},{"body":"c4","user":{"login":"u4"}},{"body":"c5","user":{"login":"u5"}},{"body":"c6","user":{"login":"u6"}}]`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, Token: "token", HTTP: server.Client()}
	issue, err := client.GetIssue(context.Background(), "o", "r", 12)
	if err != nil {
		t.Fatal(err)
	}
	if issue.Number != 12 || issue.Title != "issue title" || issue.Body != "issue body" || issue.State != "open" || issue.Author != "alice" {
		t.Fatalf("bad issue: %#v", issue)
	}
	if issue.CommentCount != -1 || len(issue.Comments) != 5 || issue.Comments[0].Author != "u2" || issue.Comments[4].Body != "c6" {
		t.Fatalf("bad comments: %#v", issue.Comments)
	}
	for _, method := range methods {
		if method != http.MethodGet {
			t.Fatalf("non-GET method %s", method)
		}
	}
	if len(methods) != 2 {
		t.Fatalf("requests %v", methods)
	}
}

func TestGetIssueCommentsErrorKeepsBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/repos/o/r/issues/12/comments" {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"message":"comments broken"}`)
			return
		}
		fmt.Fprint(w, `{"number":12,"title":"issue title","body":"issue body","state":"open","user":{"login":"alice"}}`)
	}))
	defer server.Close()
	client := &Client{BaseURL: server.URL, Token: "token", HTTP: server.Client()}
	issue, err := client.GetIssue(context.Background(), "o", "r", 12)
	if err != nil || issue.Body != "issue body" || issue.DiscussionError != "unavailable" {
		t.Fatalf("issue=%+v err=%v", issue, err)
	}
}

func TestNewClientForUserIgnoresEnvAndUsesUserToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "env-token")
	t.Setenv("GITHUB_TOKEN", "env-token-2")
	old := ghAuthToken
	defer func() { ghAuthToken = old }()
	var users []string
	ghAuthToken = func(ctx context.Context, user string) (string, error) {
		users = append(users, user)
		return "bot-token", nil
	}
	client, err := NewClientFor(context.Background(), "margorita114514")
	if err != nil {
		t.Fatal(err)
	}
	if client.Token != "bot-token" || len(users) != 1 || users[0] != "margorita114514" {
		t.Fatalf("token=%q users=%v", client.Token, users)
	}
	token, err := client.TokenFunc(context.Background())
	if err != nil || token != "bot-token" {
		t.Fatalf("TokenFunc token=%q err=%v", token, err)
	}
}

func TestNewClientForUserFailureNamesUser(t *testing.T) {
	old := ghAuthToken
	defer func() { ghAuthToken = old }()
	ghAuthToken = func(context.Context, string) (string, error) { return "", fmt.Errorf("missing") }
	_, err := NewClientFor(context.Background(), "margorita114514")
	if err == nil || !strings.Contains(err.Error(), `gh user "margorita114514"`) || !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("err %v", err)
	}
}

func TestWriteRequestGraphQL(t *testing.T) {
	body := func(q string) []byte {
		b, _ := json.Marshal(map[string]string{"query": q})
		return b
	}
	cases := []struct {
		name  string
		query string
		write bool
	}{
		{"mutation", "mutation { addComment(input:{}) { clientMutationId } }", true},
		{"query", "query { viewer { login } }", false},
		{"shorthand", "{ viewer { login } }", false},
		{"comment then query", "# read-only\nquery { viewer { login } }", false},
		{"comment then mutation", "# write\nmutation { x }", true},
		{"leading blank lines", "\n\n  query { viewer { login } }", false},
	}
	for _, tc := range cases {
		if got := writeRequest(http.MethodPost, "/graphql", body(tc.query)); got != tc.write {
			t.Errorf("%s: writeRequest=%v want %v", tc.name, got, tc.write)
		}
	}
	if writeRequest(http.MethodGet, "/repos/o/r", nil) {
		t.Error("GET must never be a write")
	}
}

func TestWriteRequestGraphQLFragmentMutation(t *testing.T) {
	body := func(q string) []byte {
		b, _ := json.Marshal(map[string]string{"query": q})
		return b
	}
	cases := []struct {
		name  string
		query string
		write bool
	}{
		{"fragment then mutation", "fragment F on X { id }\nmutation { x }", true},
		{"fragment only", "fragment F on X { id }\nquery { viewer { login } }", false},
		{"mutation no space brace", "mutation{x}", true},
		{"mutation in string", "query { search(query: \"mutation\") { totalCount } }", false},
		{"mutation in comment", "# mutation\nquery { x }", false},
		{"mutationlike field", "query { mutationCount }", false},
	}
	for _, tc := range cases {
		if got := writeRequest(http.MethodPost, "/graphql", body(tc.query)); got != tc.write {
			t.Errorf("%s: writeRequest=%v want %v", tc.name, got, tc.write)
		}
	}
}
