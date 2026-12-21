package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func requireIsolation(t *testing.T, err error) {
	t.Helper()
	if errors.Is(err, ErrIsolation) {
		if runtime.GOOS != "windows" && os.Getenv("MARGO_PTC_CGROUP") == "" {
			t.Skip(err)
		}
		t.Fatal(err)
	}
}

func peer(t *testing.T, mode string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{exe, "-test.run=^TestProcessReexecPeer$", "--", mode, filepath.Join(t.TempDir(), "cwd")}
}

func echo() Host {
	return Host{Validate: func(context.Context, string, json.RawMessage) error { return nil }, Call: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}}
}

func TestLimits(t *testing.T) {
	r := new(Review)
	l := defaults
	l.call.State = 1
	l.script = 3 * time.Second
	for _, tc := range []struct {
		mode   string
		want   error
		reason string
	}{{"success", nil, ""}, {"memory", ErrBudget, "memory"}, {"script_error", ErrScript, ""}, {"state", ErrBudget, "state"}, {"hang", ErrBudget, "script"}, {"crash", nil, "EOF"}, {"success", nil, ""}} {
		t.Run(tc.mode, func(t *testing.T) {
			_, err := r.run(t.Context(), peer(t, tc.mode), json.RawMessage(`{}`), echo(), l)
			requireIsolation(t, err)
			if tc.mode == "crash" {
				if err == nil {
					t.Fatal("accepted crash")
				}
				return
			}
			if !errors.Is(err, tc.want) || err != nil && !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("got %v want %v %s", err, tc.want, tc.reason)
			}
		})
	}
	if runtime.GOOS == "windows" || os.Getenv("MARGO_PTC_CGROUP") != "" {
		if s := r.Stats(); s.Exhausted != 3 || s.ScriptErrors != 1 || s.HostErrors != 1 || s.Success != 2 {
			t.Fatal(s)
		}
	}
}

func TestHostDeadlines(t *testing.T) {
	for _, phase := range []string{"host I/O", "total", "cancel"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			release := make(chan struct{})
			defer close(release)
			stopped := make(chan struct{})
			host := echo()
			host.Call = func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
				if phase == "cancel" {
					cancel()
				}
				<-ctx.Done()
				close(stopped)
				<-release
				return nil, ctx.Err()
			}
			l := defaults
			if phase == "host I/O" {
				l.io = 100 * time.Millisecond
			}
			if phase == "total" {
				l.total = time.Second
			}
			r := new(Review)
			cmd := peer(t, "cooperate")
			_, err := r.run(ctx, cmd, json.RawMessage(`{}`), host, l)
			requireIsolation(t, err)
			if phase == "cancel" {
				if !errors.Is(err, context.Canceled) || r.Stats().Canceled != 1 {
					t.Fatal(err, r.Stats())
				}
			} else if !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), phase) {
				t.Fatal(err)
			}
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("host still waiting")
			}
			if _, e := os.Stat(cmd[4] + ".cancel"); e != nil {
				t.Fatal(e)
			}
			if len(workers) != 0 {
				t.Fatal("worker slot retained")
			}
		})
	}
}

func TestConcurrentReviews(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	host := echo()
	host.Call = func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return json.RawMessage(`{}`), nil
		}
	}
	var results [2]chan error
	for i := range results {
		cmd := peer(t, "success")
		results[i] = make(chan error, 1)
		parent := t.Context()
		if i == 0 {
			parent = ctx
		}
		go func() {
			_, err := new(Review).run(parent, cmd, json.RawMessage(`{}`), host, defaults)
			results[i] <- err
		}()
		select {
		case <-started:
		case err := <-results[i]:
			requireIsolation(t, err)
			t.Fatal(err)
		case <-time.After(5 * time.Second):
			t.Fatal("start timeout")
		}
	}
	r := new(Review)
	run := func() error {
		_, err := r.run(t.Context(), peer(t, "success"), json.RawMessage(`{}`), echo(), defaults)
		return err
	}
	if err := run(); !errors.Is(err, ErrBusy) || r.Stats().Busy != 1 {
		t.Fatal(err)
	}
	cancel()
	if err := <-results[0]; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-results[1]; err != nil {
		t.Fatal(err)
	}
	if len(workers) != 0 {
		t.Fatal("slots leaked")
	}
}

func TestSharedBudget(t *testing.T) {
	for _, d := range []Usage{{Calls: 1}, {State: 1}, {Data: 1}, {Results: 1}, {IPC: 1}} {
		r := new(Review)
		l := limits{call: d, review: d}
		ch := make(chan error, 8)
		for range cap(ch) {
			go func() { m := meter{review: r, limits: l}; ch <- m.charge(d) }()
		}
		accepted := 0
		for range cap(ch) {
			if err := <-ch; err == nil {
				accepted++
			} else if !errors.Is(err, ErrBudget) {
				t.Fatal(err)
			}
		}
		if accepted != 1 || r.Stats().Usage != d {
			t.Fatal(accepted, r.Stats())
		}
		m := meter{review: new(Review), limits: limits{review: d}}
		if err := m.charge(d); !errors.Is(err, ErrBudget) || m.review.Stats().Usage != (Usage{}) {
			t.Fatal(err)
		}
	}
}

func TestUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses missing Linux delegation or unsupported platform")
	}
	for _, dir := range []string{"", t.TempDir()} {
		t.Setenv("MARGO_PTC_CGROUP", dir)
		r := new(Review)
		cmd := peer(t, "success")
		_, err := r.run(t.Context(), cmd, json.RawMessage(`{}`), echo(), defaults)
		if !errors.Is(err, ErrIsolation) || r.Stats().Unavailable != 1 {
			t.Fatal(err)
		}
		if _, err := os.Stat(cmd[4]); !os.IsNotExist(err) {
			t.Fatal("unconfined launch")
		}
	}
}

func TestCancelAfterDone(t *testing.T) {
	cmd := peer(t, "late")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		out, err := new(Review).run(ctx, cmd, json.RawMessage(`{}`), echo(), defaults)
		if out != nil {
			err = errors.New("published canceled result")
		}
		finished <- err
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if _, err := os.Stat(cmd[4] + ".done"); err == nil {
				cancel()
			}
		case err := <-finished:
			requireIsolation(t, err)
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			return
		}
	}
}

func TestCancelWithExhaustedIPC(t *testing.T) {
	// The run and probe consume the last ordinary byte. The reply must fail.
	const used = int64(2*(4+header+len(`{}`)) + len("probe"))
	for _, scope := range []string{"invocation", "review"} {
		t.Run(scope, func(t *testing.T) {
			l := defaults
			if scope == "invocation" {
				l.call.IPC = used
			} else {
				l.review.IPC = used
			}
			r := new(Review)
			cmd := peer(t, "cooperate")
			out, err := r.run(t.Context(), cmd, json.RawMessage(`{}`), echo(), l)
			requireIsolation(t, err)
			if out != nil || !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), scope+" IPC") {
				t.Fatalf("got %s, %v", out, err)
			}
			if s := r.Stats(); s.IPC != used || s.Exhausted != 1 || s.Calls != 1 {
				t.Fatal(s)
			}
			if _, err := os.Stat(cmd[4] + ".cancel"); err != nil {
				t.Fatalf("missing cooperative cancellation: %v", err)
			}
			if len(workers) != 0 || len(callbacks) != 0 {
				t.Fatal("permit leak")
			}
		})
	}
}

func TestRejectedCallCancellation(t *testing.T) {
	for _, scope := range []string{"invocation", "review"} {
		for _, field := range []string{"calls", "IPC"} {
			t.Run(scope+"/"+field, func(t *testing.T) {
				l := defaults
				limit := &l.call
				if scope == "review" {
					limit = &l.review
				}
				input := json.RawMessage(`{}`)
				runOnly := Usage{Data: int64(len(input)), IPC: int64(4 + header + len(input))}
				if field == "calls" {
					limit.Calls = 0
				} else {
					limit.IPC = runOnly.IPC
				}
				host := Host{
					Validate: func(context.Context, string, json.RawMessage) error { t.Error("validated rejected call"); return nil },
					Call: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
						t.Error("executed rejected call")
						return nil, nil
					},
				}
				r := new(Review)
				cmd := peer(t, "cooperate")
				out, err := r.run(t.Context(), cmd, input, host, l)
				requireIsolation(t, err)
				if out != nil || !errors.Is(err, ErrBudget) || !strings.Contains(err.Error(), scope+" "+field) {
					t.Fatalf("got %s, %v", out, err)
				}
				if s := r.Stats(); s.Usage != runOnly || s.Exhausted != 1 {
					t.Fatal(s)
				}
				if len(workers) != 0 || len(callbacks) != 0 {
					t.Fatal("permit leak")
				}
				if _, err := os.Stat(cmd[4] + ".cancel"); err != nil {
					t.Fatalf("peer did not receive cancellation for call 1: %v", err)
				}
			})
		}
	}
}
