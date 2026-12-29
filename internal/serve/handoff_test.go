package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/engine/enginetest"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Block the interrupted attempt after cancellation. A successor must not
// enter its journal (or drop the old owner's queue) before it returns.
type switchingExecutor struct {
	started  chan engine.Attempt
	canceled chan struct{}
	release  chan struct{}
}

func (x *switchingExecutor) Run(ctx context.Context, _ store.Config, a engine.Attempt, progress func(engine.Progress)) engine.ExecResult {
	progress(engine.Progress{Stage: "directions 1/2"})
	x.started <- a
	<-ctx.Done()
	close(x.canceled)
	<-x.release
	return engine.ExecResult{Err: ctx.Err()}
}

func TestCheckpointHandoffKeepsQueueAndWaitsForPriorOwner(t *testing.T) {
	exerciseServiceTransition(t, true)
}

func TestStopKeepsActiveAndQueuedRequestsUntilNextStart(t *testing.T) {
	exerciseServiceTransition(t, false)
}

func exerciseServiceTransition(t *testing.T, restart bool) {
	t.Helper()
	store.IsolateUserDirsForTest(t)
	cfg, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg), 0700); err != nil {
		t.Fatal(err)
	}
	config := []byte(`{"concurrency":1,"model":"m","watch":{"who":"all"}}`)
	if err := os.WriteFile(cfg, config, 0600); err != nil {
		t.Fatal(err)
	}
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"smoke-bot","id":123}`)
		case "/repos/o/r/pulls/1", "/repos/o/r/pulls/2":
			fmt.Fprintf(w, `{"number":%s,"state":"open","head":{"sha":"abc"},"base":{"repo":{"full_name":"o/r"}}}`, filepath.Base(r.URL.Path))
		default:
			http.NotFound(w, r)
		}
	}))
	defer github.Close()
	newGitHub := func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: github.URL, Token: "fake", HTTP: github.Client()}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	old := &switchingExecutor{make(chan engine.Attempt, 4), make(chan struct{}), make(chan struct{})}
	next := enginetest.NewExecutor()
	runOne := func(id string, executor engine.Executor) <-chan error {
		done := make(chan error, 1)
		go func() { done <- runService(ctx, io.Discard, id, newGitHub, executor) }()
		return done
	}
	oldDone := runOne("", old)
	var newDone <-chan error
	defer func() {
		select {
		case <-old.release:
		default:
			close(old.release)
		}
		cancel()
		for _, done := range []<-chan error{oldDone, newDone} {
			if done == nil {
				continue
			}
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("service exited: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("service did not exit")
			}
		}
	}()
	ready := func(exclude string) (*api.Client, api.Status) {
		t.Helper()
		for {
			if c, err := api.DiscoverContext(ctx); err == nil {
				s, err := c.Status(ctx)
				if err == nil && s.HandoffID != "" && s.HandoffID != exclude && s.Readiness == api.DaemonReady {
					return c, s
				}
			}
			select {
			case <-ctx.Done():
				t.Fatal("service never reached ready")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	client, status := ready("")
	if err := client.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if err := client.RequestHandoff(ctx, api.HandoffRequest{ID: status.HandoffID, Revision: "old-config"}); err == nil {
		t.Fatal("retired the service after its configuration changed")
	}
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"login":"other-user","id":999}`) }))
	defer other.Close()
	if _, err := claimService(ctx, mustStateDir(t), status.HandoffID, func(context.Context, string) (*gh.Client, error) {
		return &gh.Client{BaseURL: other.URL, Token: "fake", HTTP: other.Client()}, nil
	}); err == nil || !strings.Contains(err.Error(), "account differs") {
		t.Fatalf("accepted changed default identity: %v", err)
	}
	if _, err := claimService(ctx, mustStateDir(t), "stale", newGitHub); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("stale replacement: %v", err)
	}
	if _, _, err := client.RequestReview(ctx, "o/r#1", state.ReviewParams{Fresh: true}, "cli"); err != nil {
		t.Fatal(err)
	}
	var initial engine.Attempt
	select {
	case initial = <-old.started:
	case <-ctx.Done():
		t.Fatal("initial attempt never started")
	}
	if !initial.Params.Fresh || initial.RequestID == "" {
		t.Fatal("fresh request was not pinned")
	}
	if _, _, err := client.RequestReview(ctx, "o/r#2", state.ReviewParams{}, "cli"); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	wantReadiness := api.DaemonRestarting
	if restart {
		newDone = runOne(status.HandoffID, next)
	} else {
		wantReadiness = api.DaemonStopping
		go func() { stopped <- Stop(ctx) }()
	}
	select {
	case <-old.canceled:
	case <-ctx.Done():
		t.Fatal("candidate did not initiate handoff")
	}
	if _, err := claimService(ctx, mustStateDir(t), "", newGitHub); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("opportunistic start bypassed handoff: %v", err)
	}
	if restart {
		if _, err := claimService(ctx, mustStateDir(t), status.HandoffID, newGitHub); !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("second handoff: %v", err)
		}
	}
	if err := client.Resume(ctx); err == nil {
		t.Fatal("write accepted during handoff")
	}
	draining, err := client.Status(ctx)
	if err != nil || draining.Readiness != wantReadiness || draining.Health == nil || draining.Health.Readiness != wantReadiness {
		t.Fatalf("expected %s service while worker drains, got %q, %v", wantReadiness, draining.Readiness, err)
	}
	// A concurrent editor may make config.json temporarily unreadable
	// after acceptance. Startup must keep the agreed configuration.
	if err := os.WriteFile(cfg, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	close(old.release)
	if !restart {
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("stop did not complete")
		}
		if _, err := os.Stat(filepath.Join(mustStateDir(t), "serve.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stop left a service record: %v", err)
		}
		if err := os.WriteFile(cfg, config, 0600); err != nil {
			t.Fatal(err)
		}
		newDone = runOne("", next)
	}
	replacement, s := ready(status.HandoffID)
	if s.Concurrency != 1 {
		t.Fatalf("lost agreed configuration during handoff: concurrency %d", s.Concurrency)
	}
	if err := os.WriteFile(cfg, config, 0600); err != nil {
		t.Fatal(err)
	}
	if !s.Paused {
		t.Fatal("restart changed discovery state")
	}
	at, err := replacement.Attempt(ctx, initial.ID)
	if err != nil || at.Outcome != state.OutcomeInterrupted {
		t.Fatalf("interrupted attempt: %+v %v", at, err)
	}
	seen := map[int]bool{}
	for len(seen) < 2 {
		select {
		case a := <-next.Started:
			// This executor only reported progress. It never wrote a new
			// checkpoint, so the first request must still ignore old data.
			if seen[a.PR.Number] || a.ID == initial.ID || a.Params.Fresh != (a.PR.Number == 1) || a.Retry != 0 || a.Head != "abc" {
				t.Fatalf("unexpected replay: %+v", a)
			}
			seen[a.PR.Number] = true
			if a.PR.Number == 1 && a.RequestID != initial.RequestID {
				t.Fatal("resumed a different request")
			}
			next.Finish(a.ID, engine.ExecResult{SkippedNoOp: true})
		case <-ctx.Done():
			t.Fatalf("missing resumed attempts, saw %v", seen)
		}
	}
	if !seen[1] || !seen[2] {
		t.Fatalf("unexpected attempts %v", seen)
	}
	if !s.CanStop {
		t.Fatal("service did not advertise stop support")
	}
	if err := Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := api.DiscoverContext(ctx); !errors.Is(err, api.ErrNotRunning) {
		t.Fatalf("service still discoverable after stop: %v", err)
	}
	if err := Stop(ctx); err != nil {
		t.Fatalf("repeated stop: %v", err)
	}
}

func mustStateDir(t *testing.T) string {
	t.Helper()
	dir, err := store.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}
