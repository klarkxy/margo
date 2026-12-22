package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

func TestDoctorChecksReviewerAccessWithoutModel(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.GitHub.User = "reviewer"
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"reviewer"}`)
		case "/graphql":
			fmt.Fprint(w, `{"data":{"viewer":{"login":"reviewer"},"repository":{"nameWithOwner":"o/r","isPrivate":false,"viewerPermission":null,"pullRequests":{"totalCount":0}}}}`)
		case "/user/repository_invitations":
			fmt.Fprint(w, `[{"repository":{"full_name":"o/r"},"html_url":"https://github.com/o/r/invitations"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	old := newGitHubClient
	t.Cleanup(func() { newGitHubClient = old })
	newGitHubClient = func(_ context.Context, user string) (*gh.Client, error) {
		return &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Token: "reviewer-token", User: user}, nil
	}
	var stdout, stderr bytes.Buffer
	if code := runDoctorIO(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor exit %d: %s", code, stderr.String())
	}
	for _, want := range []string{"o/r", "read pull requests:", "submit review:", "settings/access"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("missing %q in %q", want, stdout.String())
		}
	}
	if !strings.Contains(stderr.String(), "model probe skipped") {
		t.Errorf("missing model skip: %s", stderr.String())
	}
}

func writeServeInfoForTest(t *testing.T, server *httptest.Server) {
	t.Helper()
	stateDir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	addr := strings.TrimPrefix(server.URL, "http://")
	data := fmt.Sprintf(`{"addr":%q,"token":"test"}`, addr)
	if err := os.WriteFile(filepath.Join(stateDir, "serve.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorDaemonDiscoveryHonorsCancellation(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{}`)
	}))
	defer server.Close()
	writeServeInfoForTest(t, server)
	old := newGitHubClient
	t.Cleanup(func() { newGitHubClient = old })
	newGitHubClient = func(ctx context.Context, _ string) (*gh.Client, error) { return nil, ctx.Err() }
	cfg := store.Config{Repos: []store.RepoConfig{{Name: "o/r", Watch: true}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := doctorRepoAccess(ctx, cfg); !errors.Is(err, context.Canceled) || calls.Load() != 0 {
		t.Fatalf("daemon discovery ignored cancellation: calls=%d err=%v", calls.Load(), err)
	}
}

func TestDoctorUsesCurrentCompleteServiceAccess(t *testing.T) {
	fixture := newCLIServiceFixture(t, nil, func(cfg *store.Config) {
		cfg.GitHub.User = "bot"
		cfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true}}
	})
	_ = fixture
	local := errors.New("local access check requested")
	old := newGitHubClient
	t.Cleanup(func() { newGitHubClient = old })
	newGitHubClient = func(context.Context, string) (*gh.Client, error) { return nil, local }
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	status, err := doctorRepoAccess(context.Background(), cfg)
	if err != nil || len(status) != 1 || status[0].Repo != "o/r" {
		t.Fatalf("wanted service snapshot, got status=%+v err=%v", status, err)
	}

	fixture.repoInfo.access = nil
	if _, err := doctorRepoAccess(context.Background(), cfg); !errors.Is(err, local) {
		t.Fatalf("incomplete service snapshot should fall back locally: err=%v", err)
	}
}

func TestDoctorAccessErrorFailsDespiteSuccessfulModelProbe(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.Model = "test/example"
	cfg.Providers = []store.ProviderConfig{{Name: "test", BaseURL: "https://example.test"}}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Watch: true}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	var doctorState store.DoctorState
	for _, protocol := range []string{llm.ProtocolAnthropic, llm.ProtocolOpenAIResponses, llm.ProtocolOpenAIChat} {
		doctorState.Results = append(doctorState.Results, store.DoctorResult{Provider: "test", Model: "example", Protocol: protocol, CheckedAt: time.Now(), SystemOK: true})
	}
	if err := store.SaveDoctorState(doctorState); err != nil {
		t.Fatal(err)
	}
	old := newGitHubClient
	t.Cleanup(func() { newGitHubClient = old })
	newGitHubClient = func(context.Context, string) (*gh.Client, error) { return nil, errors.New("reviewer unavailable") }
	var stdout, stderr bytes.Buffer
	if code := runDoctorIO(nil, &stdout, &stderr); code != 1 || !strings.Contains(stdout.String(), "selected protocol:") || !strings.Contains(stderr.String(), "reviewer unavailable") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
}

func TestDoctorFallsBackWhenNativeEndpointFailsCheck(t *testing.T) {
	store.IsolateUserDirsForTest(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"klarkxy/grok-4.6","tool_call":true,"context_window":500000,"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer server.Close()
	cfg := store.DefaultConfig()
	cfg.Model = "magpie/klarkxy/grok-4.6"
	cfg.Providers = []store.ProviderConfig{{Name: "magpie", BaseURL: server.URL}}
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveDoctorState(store.DoctorState{Results: []store.DoctorResult{
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: llm.ProtocolOpenAIResponses, SystemOK: false, ToolsOK: true, CacheOK: true, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: llm.ProtocolAnthropic, SystemOK: false, ToolsOK: true, CacheOK: false, CheckedAt: now},
		{Provider: "magpie", Model: "klarkxy/grok-4.6", Protocol: llm.ProtocolOpenAIChat, SystemOK: true, ToolsOK: true, CacheOK: true, CheckedAt: now},
	}}); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runDoctorIO([]string{"magpie/klarkxy/grok-4.6"}, &stdout, &stderr); code != 0 {
		t.Fatalf("doctor exit %d: stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "selected protocol: openai-chat (doctor fallback; magpie native_endpoints openai-responses failed check: system=false tools=true)") {
		t.Fatalf("unexpected doctor output:\n%s", out)
	}
}
