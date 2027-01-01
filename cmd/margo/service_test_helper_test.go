package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

type cliRepoInfo struct {
	access []gh.RepoAccess
	err    error
}

func (s *cliRepoInfo) RepoAccess() []gh.RepoAccess { return s.access }
func (s *cliRepoInfo) CanWriteReview(owner, repo string) error {
	if s.err != nil {
		return s.err
	}
	return nil
}
func (s *cliRepoInfo) WriteReviewAvailable(owner, repo string) bool { return s.err == nil }
func (s *cliRepoInfo) WatchedRepoNames(cfg store.Config) []string {
	out := make([]string, 0, len(cfg.Repos))
	for _, repo := range cfg.Repos {
		if repo.Watch {
			out = append(out, repo.Name)
		}
	}
	return out
}
func (s *cliRepoInfo) Health() watch.Health { return watch.Health{} }

type cliServiceFixture struct {
	harness  *enginetest.Harness
	repoInfo *cliRepoInfo
	client   *api.Client
	github   *httptest.Server
	stop     func()
	cancel   context.CancelFunc
}

func newCLIServiceFixture(t *testing.T, githubHandler http.HandlerFunc, configure func(*store.Config)) *cliServiceFixture {
	return newCLIServiceFixtureSeeded(t, githubHandler, configure, nil)
}

func newCLIServiceFixtureSeeded(t *testing.T, githubHandler http.HandlerFunc, configure func(*store.Config), seed func(*enginetest.Harness)) *cliServiceFixture {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	cfg := store.DefaultConfig()
	cfg.Model = "m"
	if configure != nil {
		configure(&cfg)
	}
	harness := enginetest.New(t, enginetest.Options{NoAutoStart: true, Config: func(engineCfg *store.Config) {
		*engineCfg = cfg
	}})
	if err := store.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	if seed != nil {
		seed(harness)
	}
	harness.Start()
	if githubHandler == nil {
		githubHandler = http.NotFound
	}
	ghServer := httptest.NewServer(githubHandler)
	t.Cleanup(ghServer.Close)
	ghClient := &gh.Client{BaseURL: ghServer.URL, Token: "fake", HTTP: ghServer.Client(), User: "bot"}
	repoInfo := &cliRepoInfo{access: []gh.RepoAccess{{
		Repo: "o/r", Reviewer: "bot", ReadPulls: gh.AccessAvailable, WriteReview: gh.AccessAvailable,
	}}}
	backend := api.Backend{
		Engine:  harness.Engine,
		Watcher: repoInfo,
		GitHub:  ghClient,
		Config:  func() (store.Config, error) { return cfg, nil },
	}
	handler := api.NewServer(backend)
	stateDir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	_, stop, err := api.ListenIn(ctx, handler, "", stateDir)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	client, err := api.DiscoverIn(stateDir)
	if err != nil {
		stop()
		cancel()
		t.Fatal(err)
	}
	oldEnsure := ensureService
	ensureService = func(context.Context, string, time.Duration) (*api.Client, error) { return client, nil }
	t.Cleanup(func() {
		ensureService = oldEnsure
		stop()
		cancel()
	})
	return &cliServiceFixture{harness: harness, repoInfo: repoInfo, client: client, github: ghServer, stop: stop, cancel: cancel}
}

func captureOutput(t *testing.T, fn func()) (string, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	ro, wo, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	re, we, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = wo, we
	fn()
	_ = wo.Close()
	_ = we.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	out, err1 := io.ReadAll(ro)
	errOut, err2 := io.ReadAll(re)
	_ = ro.Close()
	_ = re.Close()
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	return string(out), string(errOut)
}

func writeCLIConfig(t *testing.T, content string) {
	t.Helper()
	path, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodeJSONBody(t *testing.T, r *http.Request, out any) {
	t.Helper()
	if err := json.NewDecoder(r.Body).Decode(out); err != nil {
		t.Fatalf("decode %s body: %v", r.URL.Path, err)
	}
}
