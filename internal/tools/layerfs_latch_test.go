package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
)

type ctxLayerStub func(context.Context, []string) (string, error)

func (s ctxLayerStub) Call(ctx context.Context, _ []byte, out any, args ...string) error {
	reply, err := s(ctx, args)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal([]byte(reply), out)
}

func initLatchRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	writeFile(t, dir, "a.go", "package p\nfunc Base() {}\n")
	writeFile(t, dir, "private.go", "package p\nconst secret = \"base\"\n")
	writeFile(t, dir, ".env", "TOKEN=base\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base = strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	writeFile(t, dir, "a.go", "package p\nfunc Head() {}\n")
	writeFile(t, dir, "private.go", "package p\nconst secret = \"head\"\n")
	writeFile(t, dir, ".env", "TOKEN=head\n")
	gitRun(t, dir, "commit", "-am", "head")
	head = strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	return dir, base, head
}

func callTimeoutErr(op string) error {
	return &layerfs.OpError{
		Op:      op,
		Source:  layerfs.TimeoutCall,
		Limit:   15 * time.Second,
		Elapsed: 15 * time.Second,
		Err:     context.DeadlineExceeded,
	}
}

func TestLayerFSFallbackLatchThresholdResetAndCoverage(t *testing.T) {
	dir, base, head := initLatchRepo(t)
	var calls atomic.Int32
	var failMode atomic.Bool
	failMode.Store(true)

	snap := &layerfs.Snapshot{
		Backend: "layerfs",
		Project: "margo/repo_1",
		Base:    "c_base",
		Head:    "c_head",
		GitDir:  dir,
		BaseSHA: base,
		HeadSHA: head,
		Client: ctxLayerStub(func(_ context.Context, a []string) (string, error) {
			calls.Add(1)
			if failMode.Load() {
				return "", callTimeoutErr("tool_read")
			}
			const content = "package p\nfunc Head() {}\n"
			return fmt.Sprintf(`{"text":%q,"size":%d}`, content, len(content)), nil
		}),
	}
	fb := NewGitTreeBackend(dir, base, head, nil)
	b := NewLayerFSBackend(snap, fb, dir, nil)

	// Timeout #1: falls back, does NOT latch yet.
	blob, err := b.ReadHead(t.Context(), "a.go")
	if err != nil || !strings.Contains(blob.Content, "func Head()") {
		t.Fatalf("timeout #1 ReadHead = (%+v, %v)", blob, err)
	}
	if snap.FallbackLatched() {
		t.Fatal("snapshot latched prematurely after 1 timeout")
	}

	// Intervening success resets consecutive timeout counter.
	failMode.Store(false)
	blob, err = b.ReadHead(t.Context(), "a.go")
	if err != nil || !strings.Contains(blob.Content, "func Head()") {
		t.Fatalf("success ReadHead = (%+v, %v)", blob, err)
	}
	if snap.FallbackLatched() {
		t.Fatal("snapshot unexpectedly latched on success")
	}

	// Timeout #2 (first after reset): still NOT latched.
	failMode.Store(true)
	if _, err := b.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("timeout #2 ReadHead = %v", err)
	}
	if snap.FallbackLatched() {
		t.Fatal("snapshot latched after only 1 consecutive timeout post-reset")
	}

	// Timeout #3 (second consecutive): trips the latch!
	if _, err := b.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("timeout #3 ReadHead = %v", err)
	}
	if !snap.FallbackLatched() {
		t.Fatal("expected snapshot to latch after 2 consecutive dependency timeouts")
	}

	callsAtLatch := calls.Load()
	if callsAtLatch != 4 {
		t.Fatalf("expected 4 LayerFS calls before latch, got %d", callsAtLatch)
	}

	// Once latched, ALL tool paths must bypass LayerFS (0 new calls) and serve from fallback.
	if got, err := b.ReadHead(t.Context(), "a.go"); err != nil || !strings.Contains(got.Content, "func Head()") {
		t.Fatalf("latched ReadHead = (%+v, %v)", got, err)
	}
	if got, err := b.ReadBase(t.Context(), "a.go"); err != nil || !strings.Contains(got.Content, "func Base()") {
		t.Fatalf("latched ReadBase = (%+v, %v)", got, err)
	}
	if files, err := b.FindFiles(t.Context(), "*.go"); err != nil || !slices.Contains(files, "a.go") {
		t.Fatalf("latched FindFiles = (%v, %v)", files, err)
	}
	if files, err := b.FindBaseFiles(t.Context(), "*.go"); err != nil || !slices.Contains(files, "a.go") {
		t.Fatalf("latched FindBaseFiles = (%v, %v)", files, err)
	}
	if matches, err := b.(codefs.Searcher).Grep(t.Context(), GrepRequest{Pattern: "Head"}); err != nil || len(matches) == 0 {
		t.Fatalf("latched Grep = (%v, %v)", matches, err)
	}
	if matches, err := b.(codefs.Searcher).GrepBase(t.Context(), GrepRequest{Pattern: "Base"}); err != nil || len(matches) == 0 {
		t.Fatalf("latched GrepBase = (%v, %v)", matches, err)
	}
	if line, ok := b.(codefs.QuickPeeker).PeekFirstNonBlankLine(t.Context(), "a.go", false); !ok || line != "package p" {
		t.Fatalf("latched PeekFirstNonBlankLine = (%q, %v)", line, ok)
	}
	if line, ok := b.(codefs.QuickPeeker).PeekFirstNonBlankLine(t.Context(), "a.go", true); !ok || line != "package p" {
		t.Fatalf("latched base PeekFirstNonBlankLine = (%q, %v)", line, ok)
	}

	if got := calls.Load(); got != callsAtLatch {
		t.Fatalf("latched operations invoked LayerFS %d additional times (total %d vs %d)", got-callsAtLatch, got, callsAtLatch)
	}
}

func TestLayerFSFallbackLatchExcludesNonTimeoutErrors(t *testing.T) {
	dir, base, head := initLatchRepo(t)
	var errMu sync.Mutex
	var nextErr error
	setErr := func(err error) {
		errMu.Lock()
		nextErr = err
		errMu.Unlock()
	}
	getErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return nextErr
	}
	var skippedBinary atomic.Bool

	snap := &layerfs.Snapshot{
		Backend: "layerfs",
		Project: "margo/repo_1",
		Base:    "c_base",
		Head:    "c_head",
		GitDir:  dir,
		BaseSHA: base,
		HeadSHA: head,
		Client: ctxLayerStub(func(ctx context.Context, a []string) (string, error) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if skippedBinary.Load() && a[1] == "grep" {
				return `{"items":[],"skipped_binary":1}`, nil
			}
			if err := getErr(); err != nil {
				return "", err
			}
			return "", errors.New("unexpected")
		}),
	}
	fb := NewGitTreeBackend(dir, base, head, nil)
	b := NewLayerFSBackend(snap, fb, dir, nil)

	for _, errVal := range []error{
		&layerfs.Error{Code: "NotFound"},
		&layerfs.Error{Code: "NotFound"},
		&layerfs.Error{Code: "InvalidInput"},
		&layerfs.Error{Code: "InvalidInput"},
		&layerfs.Error{Code: "Busy"},
		&layerfs.Error{Code: "Busy"},
	} {
		setErr(errVal)
		_, _ = b.ReadHead(t.Context(), "a.go")
		if snap.FallbackLatched() {
			t.Fatalf("non-timeout error %v tripped fallback latch", errVal)
		}
	}

	// Binary grep fallback must not trip latch.
	skippedBinary.Store(true)
	for range 3 {
		if _, err := b.(codefs.Searcher).Grep(t.Context(), GrepRequest{Pattern: "Head"}); err != nil {
			t.Fatalf("binary grep fallback failed: %v", err)
		}
	}
	skippedBinary.Store(false)
	if snap.FallbackLatched() {
		t.Fatal("skipped_binary grep fallback tripped latch")
	}

	// Sub-context caller_deadline (e.g. QuickPeeker 5s budget shorter than 15s
	// call_timeout) must fall back for that peek without latching the snapshot.
	setErr(&layerfs.OpError{
		Op:      "tool_read",
		Source:  layerfs.TimeoutCaller,
		Elapsed: 5 * time.Second,
		Err:     context.DeadlineExceeded,
	})
	for range 3 {
		if line, ok := b.(codefs.QuickPeeker).PeekFirstNonBlankLine(t.Context(), "a.go", false); !ok || line != "package p" {
			t.Fatalf("peek fallback failed: (%q, %v)", line, ok)
		}
	}
	if snap.FallbackLatched() {
		t.Fatal("sub-context TimeoutCaller peek timeout tripped fallback latch")
	}

	// Caller cancellation and caller deadline must never trip latch.
	for range 3 {
		cctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := b.ReadHead(cctx, "a.go"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected Canceled, got %v", err)
		}
		dctx, dcancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		if _, err := b.ReadHead(dctx, "a.go"); !errors.Is(err, context.DeadlineExceeded) {
			dcancel()
			t.Fatalf("expected caller DeadlineExceeded, got %v", err)
		}
		dcancel()
	}
	if snap.FallbackLatched() {
		t.Fatal("caller cancellation/deadline tripped fallback latch")
	}
}

func TestLayerFSFallbackLatchSurvivesWithSensitiveShallowCopy(t *testing.T) {
	dir, base, head := initLatchRepo(t)
	var calls atomic.Int32

	snap := &layerfs.Snapshot{
		Backend: "layerfs",
		Project: "margo/repo_1",
		Base:    "c_base",
		Head:    "c_head",
		GitDir:  dir,
		BaseSHA: base,
		HeadSHA: head,
		Client: ctxLayerStub(func(_ context.Context, _ []string) (string, error) {
			calls.Add(1)
			return "", callTimeoutErr("tool_read")
		}),
	}
	fb := NewGitTreeBackend(dir, base, head, nil)
	b1 := NewLayerFSBackend(snap, fb, dir, nil)
	b2 := b1.(sensitiveRebinder).withSensitive([]string{"private.go"})
	if b2 == b1 {
		t.Fatal("expected withSensitive to return a shallow copy")
	}

	// Timeout #1 on b1, timeout #2 on shallow copy b2 -> latches shared *Snapshot!
	if _, err := b1.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("b1 timeout #1: %v", err)
	}
	if snap.FallbackLatched() {
		t.Fatal("latched after only 1 timeout")
	}
	if _, err := b2.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("b2 timeout #2: %v", err)
	}
	if !snap.FallbackLatched() {
		t.Fatal("expected shared snapshot latch after 1 timeout on b1 + 1 on b2")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 LayerFS calls, got %d", calls.Load())
	}

	// Both original b1 and shallow copy b2 must now bypass LayerFS.
	if blob, err := b1.ReadHead(t.Context(), "a.go"); err != nil || !strings.Contains(blob.Content, "func Head()") {
		t.Fatalf("latched b1 ReadHead = (%+v, %v)", blob, err)
	}
	if blob, err := b2.ReadHead(t.Context(), "a.go"); err != nil || !strings.Contains(blob.Content, "func Head()") {
		t.Fatalf("latched b2 ReadHead = (%+v, %v)", blob, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 0 LayerFS calls after latch across copies, got %d", calls.Load())
	}

	// Sensitive-path enforcement must hold on latched b2 BEFORE fallback runs.
	if _, err := b2.ReadHead(t.Context(), "private.go"); !isPolicyError(err) {
		t.Fatalf("expected policy error for private.go on latched b2 ReadHead, got %v", err)
	}
	if _, err := b2.ReadBase(t.Context(), "private.go"); !isPolicyError(err) {
		t.Fatalf("expected policy error for private.go on latched b2 ReadBase, got %v", err)
	}
	if _, ok := b2.(codefs.QuickPeeker).PeekFirstNonBlankLine(t.Context(), "private.go", false); ok {
		t.Fatal("expected QuickPeeker to reject sensitive private.go on latched b2")
	}
	if files, err := b2.FindFiles(t.Context(), "**"); err != nil || slices.Contains(files, "private.go") || slices.Contains(files, ".env") {
		t.Fatalf("latched b2 FindFiles leaked sensitive path: %v (err=%v)", files, err)
	}
	if _, err := b1.ReadHead(t.Context(), ".env"); !isPolicyError(err) {
		t.Fatalf("expected policy error for .env on latched b1, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("sensitive checks triggered unexpected LayerFS calls: %d", calls.Load())
	}
}

func TestLayerFSFallbackLatchNeverReopensOnLateConcurrentSuccess(t *testing.T) {
	dir, base, head := initLatchRepo(t)
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var calls atomic.Int32

	snap := &layerfs.Snapshot{
		Backend: "layerfs",
		Project: "margo/repo_1",
		Base:    "c_base",
		Head:    "c_head",
		GitDir:  dir,
		BaseSHA: base,
		HeadSHA: head,
		Client: ctxLayerStub(func(_ context.Context, _ []string) (string, error) {
			n := calls.Add(1)
			if n == 1 {
				close(slowStarted)
				<-releaseSlow
				const content = "package p\nfunc Head() {}\n"
				return fmt.Sprintf(`{"text":%q,"size":%d}`, content, len(content)), nil
			}
			return "", callTimeoutErr("tool_read")
		}),
	}
	fb := NewGitTreeBackend(dir, base, head, nil)
	b := NewLayerFSBackend(snap, fb, dir, nil)

	var wg sync.WaitGroup
	var slowErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, slowErr = b.ReadHead(t.Context(), "a.go")
	}()

	<-slowStarted

	// Two concurrent timeouts trip the latch while call #1 is still in flight.
	if _, err := b.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("concurrent timeout #1: %v", err)
	}
	if _, err := b.ReadHead(t.Context(), "a.go"); err != nil {
		t.Fatalf("concurrent timeout #2: %v", err)
	}
	if !snap.FallbackLatched() {
		t.Fatal("expected snapshot to be latched")
	}

	// Now unblock the slow in-flight call so it succeeds and calls RecordOpSuccess().
	close(releaseSlow)
	wg.Wait()
	if slowErr != nil {
		t.Fatalf("slow in-flight ReadHead failed: %v", slowErr)
	}

	// Latch must remain closed; late success must NEVER reopen it.
	if !snap.FallbackLatched() {
		t.Fatal("late concurrent success reopened latched fallback")
	}
	callsAfter := calls.Load()
	if blob, err := b.ReadHead(t.Context(), "a.go"); err != nil || !strings.Contains(blob.Content, "func Head()") {
		t.Fatalf("post-latch ReadHead = (%+v, %v)", blob, err)
	}
	if calls.Load() != callsAfter {
		t.Fatalf("post-latch ReadHead called LayerFS after late success (calls %d -> %d)", callsAfter, calls.Load())
	}
}

func TestLayerFSFallbackLatchStrictAndCloneIsolated(t *testing.T) {
	dir, base, head := initLatchRepo(t)

	t.Run("strict mode never latches and never falls back", func(t *testing.T) {
		snap := &layerfs.Snapshot{
			Backend: "layerfs-strict",
			Project: "margo/repo_1",
			Base:    "c_base",
			Head:    "c_head",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: head,
			Client: ctxLayerStub(func(_ context.Context, _ []string) (string, error) {
				return "", callTimeoutErr("tool_read")
			}),
		}
		b := NewLayerFSBackend(snap, nil, dir, nil)
		for range 3 {
			if _, err := b.ReadHead(t.Context(), "a.go"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("strict mode expected DeadlineExceeded, got %v", err)
			}
		}
		if snap.FallbackLatched() {
			t.Fatal("strict snapshot must never latch fallback")
		}
		if !errors.Is(snap.Err(), context.DeadlineExceeded) {
			t.Fatalf("expected strict snapshot Fail() recorded, got %v", snap.Err())
		}
	})

	t.Run("CloneIsolated starts with fresh unlatched state", func(t *testing.T) {
		var calls atomic.Int32
		snap := &layerfs.Snapshot{
			Backend: "layerfs",
			Project: "margo/repo_1",
			Base:    "c_base",
			Head:    "c_head",
			GitDir:  dir,
			BaseSHA: base,
			HeadSHA: head,
			Client: ctxLayerStub(func(_ context.Context, _ []string) (string, error) {
				n := calls.Add(1)
				if n <= 2 {
					return "", callTimeoutErr("tool_read")
				}
				const content = "package p\nfunc Head() {}\n"
				return fmt.Sprintf(`{"text":%q,"size":%d}`, content, len(content)), nil
			}),
		}
		fb := NewGitTreeBackend(dir, base, head, nil)
		orig := NewLayerFSBackend(snap, fb, dir, nil)
		_, _ = orig.ReadHead(t.Context(), "a.go")
		_, _ = orig.ReadHead(t.Context(), "a.go")
		if !snap.FallbackLatched() {
			t.Fatal("expected original snapshot latched")
		}

		cloned := orig.(codefs.StrictController).CloneIsolated()
		// Cloned backend has fresh unlatched Snapshot, so call #3 reaches LayerFS.
		if blob, err := cloned.ReadHead(t.Context(), "a.go"); err != nil || !strings.Contains(blob.Content, "func Head()") {
			t.Fatalf("cloned ReadHead = (%+v, %v)", blob, err)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected cloned backend to invoke LayerFS (call #3), got calls=%d", calls.Load())
		}
		if !snap.FallbackLatched() {
			t.Fatal("original snapshot should remain latched")
		}
	})
}
