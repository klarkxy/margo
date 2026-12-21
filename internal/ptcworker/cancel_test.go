package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestCancellationAtValidationReturn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	host := Host{
		Validate: func(context.Context, string, json.RawMessage) error { cancel(); return nil },
		Call: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
			t.Fatal("called host after canceled validation")
			return nil, nil
		},
	}
	if _, err := host.invoke(ctx, frame{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestBlockedHost(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"cancel-validation", "deadline-validation", "blocked-call", "completion-race"} {
		t.Run(mode, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "cwd")
			cmd := []string{exe, "-test.run=^TestProcessReexecPeer$", "--", "success", marker}
			timeout := 5 * time.Second
			want := context.Canceled
			if mode == "deadline-validation" {
				timeout = time.Second
				want = context.DeadlineExceeded
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			entered := make(chan struct{})
			release := make(chan struct{})
			finished := make(chan struct{})
			var calls atomic.Int32
			host := Host{
				Validate: func(validationCtx context.Context, tool string, data json.RawMessage) error {
					if mode == "blocked-call" || mode == "completion-race" {
						return nil
					}
					close(entered)
					defer close(finished)
					if mode == "deadline-validation" {
						<-validationCtx.Done()
					} else {
						<-release
					}
					return nil
				},
				Call: func(callCtx context.Context, tool string, data json.RawMessage) (json.RawMessage, error) {
					calls.Add(1)
					if mode == "blocked-call" || mode == "completion-race" {
						close(entered)
						defer close(finished)
						<-release
					}
					return data, nil
				},
			}
			result := make(chan error, 1)
			go func() { _, err := new(Review).run(ctx, cmd, json.RawMessage(`{}`), host, defaults); result <- err }()
			select {
			case <-entered:
			case err := <-result:
				close(release)
				requireIsolation(t, err)
				t.Fatalf("worker returned before callback: %v", err)
			case <-ctx.Done():
				close(release)
				t.Fatal("callback never started")
			}
			if mode == "completion-race" {
				go cancel()
				close(release)
			} else if mode != "deadline-validation" {
				cancel()
			}
			<-ctx.Done()
			select {
			case err := <-result:
				if !errors.Is(err, want) && !(mode == "completion-race" && err == nil) {
					t.Errorf("got %v, want %v", err, want)
				}
			case <-time.After(time.Second):
				t.Error("worker still waiting for callback after cancellation")
			}
			dir, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(string(dir)); !os.IsNotExist(err) {
				t.Error("worker directory still exists")
			}
			if mode != "completion-race" {
				close(release)
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("callback still running")
			}
			if mode != "blocked-call" && mode != "completion-race" && calls.Load() != 0 {
				t.Error("called host after canceled validation")
			}
		})
	}
}

func TestCallbackPermit(t *testing.T) {
	// Keep all but one permit occupied by canceled calls that have not returned.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{}, cap(callbacks))
	release := make(chan struct{})
	done := make(chan error, cap(callbacks))
	blocked := echo()
	blocked.Call = func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		entered <- struct{}{}
		<-release
		return nil, ctx.Err()
	}
	var running int
	defer func() {
		close(release)
		for range running {
			<-done
		}
	}()
	for range cap(callbacks) - 1 {
		go func() { _, err := blocked.invoke(ctx, frame{}); done <- err }()
		select {
		case <-entered:
			running++
		case err := <-done:
			t.Fatalf("blocked call returned early: %v", err)
		case <-time.After(time.Second):
			t.Fatal("callback did not start")
		}
	}
	cancel()
	healthy := echo()
	healthy.Call = func(ctx context.Context, _ string, data json.RawMessage) (json.RawMessage, error) {
		if _, err := echo().invoke(ctx, frame{}); !errors.Is(err, ErrBusy) {
			return nil, errors.New("full pool admitted another callback")
		}
		return data, nil
	}
	results := make(chan error, 1)
	for i := range 100 {
		go func() { _, err := healthy.invoke(t.Context(), frame{Data: json.RawMessage(`{}`)}); results <- err }()
		if err := <-results; err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

func TestHostPanic(t *testing.T) {
	for _, phase := range []string{"validate", "call"} {
		t.Run(phase, func(t *testing.T) {
			h := echo()
			if phase == "validate" {
				h.Validate = func(context.Context, string, json.RawMessage) error { panic("private") }
			} else {
				h.Call = func(context.Context, string, json.RawMessage) (json.RawMessage, error) { panic("private") }
			}
			r := new(Review)
			out, err := r.run(t.Context(), peer(t, "success"), json.RawMessage(`{}`), h, defaults)
			requireIsolation(t, err)
			if out != nil || !errors.Is(err, ErrHostPanic) || err.Error() != ErrHostPanic.Error() {
				t.Fatalf("panic result %s, %v", out, err)
			}
			if s := r.Stats(); s.HostErrors != 1 || s.LastError != ErrHostPanic.Error() {
				t.Fatal(s)
			}
			if len(callbacks) != 0 || len(workers) != 0 {
				t.Fatal("permit leak")
			}
			if _, err := new(Review).run(t.Context(), peer(t, "success"), json.RawMessage(`{}`), echo(), defaults); err != nil {
				t.Fatal(err)
			}
		})
	}
}
