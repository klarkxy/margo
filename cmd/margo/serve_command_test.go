package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func serveStatusFixture(t *testing.T, version string, schema int) string {
	t.Helper()
	return serveStatusResponseFixture(t, fmt.Sprintf(`{"version":%q,"schema_version":%d}`, version, schema))
}

func TestServeRestartRefusesLegacyDaemon(t *testing.T) {
	serveStatusResponseFixture(t, `{"version":"old","api_version":3,"format_version":1,"readiness":"ready"}`)
	var stdout, stderr bytes.Buffer
	if code := runServeRestart(t.Context(), &stdout, &stderr); code == 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "does not support checkpoint restart") {
		t.Fatalf("legacy restart code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
	if code := runServe([]string{"--handoff=invalid"}); code != 2 {
		t.Fatalf("invalid target returned %d", code)
	}
}

func serveStatusResponseFixture(t *testing.T, body string) string {
	t.Helper()
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	state := filepath.Join(cache, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected service request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/api/perf" {
			fmt.Fprint(w, `{"priority":"low","live":{"system_cpu":41,"margo_cpu":3,"subprocs_active":0,"workers":1,"worker_limit":2,"memory_mb":57}}`)
			return
		}
		if r.URL.Path != "/api/status" {
			t.Errorf("unexpected service request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	data := fmt.Appendf(nil, `{"addr":%q,"token":"test-token"}`, strings.TrimPrefix(server.URL, "http://"))
	if err := os.WriteFile(filepath.Join(state, "serve.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestServeStatusDaemonHealth(t *testing.T) {
	serveStatusResponseFixture(t, fmt.Sprintf(`{"version":"test","schema_version":%d,"health":{
		"readiness":"recovery_failed","discovery_paused":true,"last_successful_poll_at":"2026-01-01T00:00:00Z",
		"poll_summary":{"failure_kind":"open_pulls","failed_owners":1,"failed_repos":2,"skipped_repos":3,"rate_limited":true,"rate_limit_reset_at":"2026-01-01T01:00:00Z"}
	}}`, 13))
	var stdout, stderr bytes.Buffer
	if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
		t.Fatalf("serve status exit = %d: %s", code, stderr.String())
	}
	lastPoll, err := time.Parse(time.RFC3339, "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	rateReset, err := time.Parse(time.RFC3339, "2026-01-01T01:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Service readiness: job recovery failed", "Discovery: paused (queued jobs can still run)",
		"Last successful poll: " + lastPoll.Local().Format(time.RFC3339),
		"Poll summary: could not read open pull requests;",
		"failed owners: 1, failed repos: 2, skipped repos: 3; GitHub rate limit (reset " + rateReset.Local().Format(time.RFC3339) + ")",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("serve status output %q missing %q", stdout.String(), want)
		}
	}
}

func TestServeStatusExplainsScanTimeoutBeforeEnumeration(t *testing.T) {
	serveStatusResponseFixture(t, `{"version":"test","api_version":3,"health":{"poll_summary":{"failure_kind":"timeout"}}}`)
	var stdout, stderr bytes.Buffer
	if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "Poll summary: scan timed out;") {
		t.Fatalf("status=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestServeStatusReportsRunningBuildWithoutOpeningDatabase(t *testing.T) {
	state := serveStatusFixture(t, "0.1.0", 4)
	var stdout, stderr bytes.Buffer
	if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
		t.Fatalf("serve status exit = %d: %s", code, stderr.String())
	}
	want := fmt.Sprintf("Log file: %s\n", filepath.Join(state, "serve.log")) +
		"CLI build: " + api.BuildVersion() + "\n" +
		"Service build: 0.1.0\n" +
		"Load: system 41%, margo 3%, subprocesses 0 active, workers 1/2, memory 57 MB, priority low\n" +
		"Readiness: \nPaused: no\nRunning: 0/0, ready: 0\n" +
		"Watch quota: 0/0 this hour, 0/0 today\n" +
		"Last full coverage: unknown\n" +
		"Scan buckets: unknown; pending probes: unknown\n"
	if got := stdout.String(); got != want {
		t.Fatalf("serve status output = %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "margo.db")); !os.IsNotExist(err) {
		t.Fatalf("serve status should not open the database; stat err = %v", err)
	}
}

func TestServeStatusDistinguishesLegacyAndUnreportedBuilds(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"legacy", fmt.Sprintf(`{"version":"0.1.0","api_version":%d,"format_version":%d}`, api.APIVersion, state.FormatVersion), "The running service build (0.1.0) predates this release. Restart the service with the updated binary.\n"},
		{"unreported", fmt.Sprintf(`{"version":"","api_version":%d,"format_version":%d}`, api.APIVersion, state.FormatVersion), "The running service does not report its build. Restart the service with the updated binary.\n"},
		{"pre-v2 master", `{"version":"git-0123456789ab","schema_version":13}`, "The running service uses an older API or state format. Back up the Margo state directory before restarting with the updated binary.\n"},
		{"newer api", fmt.Sprintf(`{"version":"v3.0.0","api_version":%d,"format_version":%d}`, api.APIVersion+1, state.FormatVersion), "The running service uses a newer API or state format than this CLI supports. Update the CLI and restart the service with a matching build.\n"},
		{"current v2", fmt.Sprintf(`{"version":"v2.0.0","api_version":%d,"format_version":%d}`, api.APIVersion, state.FormatVersion), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveStatusResponseFixture(t, tc.body)
			var stdout, stderr bytes.Buffer
			if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
				t.Fatalf("serve status exit = %d: %s", code, stderr.String())
			}
			if got := stderr.String(); got != tc.want {
				t.Fatalf("serve status warning = %q, want %q", got, tc.want)
			}
			if tc.name == "current v2" {
				if !strings.Contains(stdout.String(), fmt.Sprintf("API version: %d\n", api.APIVersion)) ||
					!strings.Contains(stdout.String(), fmt.Sprintf("State format: %d\n", state.FormatVersion)) {
					t.Fatalf("current v2 stdout missing api/format versions: %q", stdout.String())
				}
			}
		})
	}
}

func TestServeStatusPrintsDailyTokenBudgetAndRepoBreakdown(t *testing.T) {
	t.Run("with budget and per-repo breakdown", func(t *testing.T) {
		serveStatusResponseFixture(t, fmt.Sprintf(`{
			"version":"v2.0.0","api_version":%d,"format_version":%d,
			"watch":{
				"hour":1,"hour_limit":3,"day":4,"day_limit":20,
				"day_tokens":1500000,"day_token_limit":5000000,
				"owner_day_tokens":{"a":500000},
				"owner_day_token_limits":{"z":2000000,"a":750000},
				"repo_day_tokens":{"z/repo":1000000,"a/repo":500000}
			}
		}`, api.APIVersion, state.FormatVersion))
		var stdout, stderr bytes.Buffer
		if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
			t.Fatalf("serve status exit = %d: %s", code, stderr.String())
		}
		wantBlock := "Watch quota: 1/3 this hour, 4/20 today\n" +
			"Token budget (today): 1.5M / 5M\n" +
			"  a/repo: 500K\n" +
			"  z/repo: 1M\n" +
			"Owner budget (today) a: 500K / 750K\n" +
			"Owner budget (today) z: 0 / 2M\n"
		if !strings.Contains(stdout.String(), wantBlock) {
			t.Fatalf("serve status output = %q, want block %q", stdout.String(), wantBlock)
		}
	})

	t.Run("unlimited with usage", func(t *testing.T) {
		serveStatusResponseFixture(t, fmt.Sprintf(`{
			"version":"v2.0.0","api_version":%d,"format_version":%d,
			"watch":{
				"hour":0,"hour_limit":3,"day":1,"day_limit":20,
				"day_tokens":250000,"day_token_limit":0
			}
		}`, api.APIVersion, state.FormatVersion))
		var stdout, stderr bytes.Buffer
		if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
			t.Fatalf("serve status exit = %d: %s", code, stderr.String())
		}
		wantBlock := "Watch quota: 0/3 this hour, 1/20 today\n" +
			"Token usage (today): 250K (unlimited)\n"
		if !strings.Contains(stdout.String(), wantBlock) {
			t.Fatalf("serve status output = %q, want block %q", stdout.String(), wantBlock)
		}
	})
}

func TestServeStatusPrintsLivePRsAndWorkers(t *testing.T) {
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	stateDir := filepath.Join(cache, "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-30 * time.Second).UTC().Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/perf":
			fmt.Fprint(w, `{"priority":"low","live":{"system_cpu":20,"margo_cpu":4,"subprocs_active":1,"workers":3,"worker_limit":8,"memory_mb":60}}`)
		case "/api/status":
			fmt.Fprintf(w, `{"version":"dev","api_version":%d,"format_version":%d,"readiness":"ready","concurrency":2,"running":1,"ready":2,"workers":{"active":3,"waiting":1,"limit":8,"buckets":[{"model":"p/m1","active":3,"waiting":1,"limit":8}]}}`, api.APIVersion, state.FormatVersion)
		case "/api/live":
			fmt.Fprintf(w, `{"pr_concurrency":2,"pr_running":1,"pr_ready":2,"pool":{"active":3,"waiting":1,"limit":8,"buckets":[{"model":"p/m1","active":3,"waiting":1,"limit":8}]},"prs":[{"pr":"o/r#42","attempt_id":"a1","stage":"directions 1/4","started_at":%q,"active_workers":3,"waiting_workers":1,"total_workers":4}],"workers":[{"id":"a1:reviewer-d1","attempt_id":"a1","pr":"o/r#42","name":"reviewer-d1","kind":"reviewer","label":"1. Safety","state":"tool","model":"p/m1","turn":2,"last_activity":"read_files main.go","started_at":%q,"updated_at":%q}]}`, started, started, started)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	data := fmt.Appendf(nil, `{"addr":%q,"token":"test-token"}`, strings.TrimPrefix(server.URL, "http://"))
	if err := os.WriteFile(filepath.Join(stateDir, "serve.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
		t.Fatalf("serve status exit = %d: %s", code, stderr.String())
	}
	got := stdout.String()
	for _, want := range []string{
		"Running: 1/2, ready: 2",
		"Worker slots: 3/8 active, 1 waiting (p/m1 3/8 (+1 waiting))",
		"Active PRs (1/2):",
		"o/r#42 [directions 1/4]",
		"[workers: 3 active, 1 waiting]",
		"Active workers (1):",
		"o/r#42 reviewer-d1 (1. Safety) [p/m1] tool turn 2 - read_files main.go",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("serve status output missing %q:\n%s", want, got)
		}
	}
}
