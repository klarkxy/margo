package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestToolsSharedHeadReadCache(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(file, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	toolset := All(Env{RepoDir: dir})
	var readTool = toolset[0]
	args := json.RawMessage(`{"path":"hello.txt"}`)
	out1, err := readTool.Call(context.Background(), args)
	if err != nil || !strings.Contains(out1, "line1") {
		t.Fatalf("unexpected first read: %q, err=%v", out1, err)
	}
	// Remove file from disk; shared read-only cache serves repeated reads without touching disk.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	out2, err := readTool.Call(context.Background(), args)
	if err != nil || out2 != out1 {
		t.Fatalf("expected cached read to match first read, got %q, err=%v", out2, err)
	}
}

func TestFileReadCacheCoalescesConcurrentLoadsAndIsolatesCancel(t *testing.T) {
	c := newFileReadCache()
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	loader := func(ctx context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return "base-content\n", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	ctxCancel, cancelOne := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	var canceledErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, canceledErr = c.loadBase(ctxCancel, "a.go", loader)
	}()

	<-started

	const survivors = 5
	results := make([]string, survivors)
	errs := make([]error, survivors)
	for i := 0; i < survivors; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = c.loadBase(context.Background(), "a.go", loader)
		}()
	}

	// Give surviving waiters a moment to join the in-flight entry before canceling the first caller.
	time.Sleep(15 * time.Millisecond)
	cancelOne()
	close(release)
	wg.Wait()

	if !errors.Is(canceledErr, context.Canceled) {
		t.Fatalf("expected canceled waiter to return context.Canceled, got %v", canceledErr)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced loader call, got %d", got)
	}
	for i := 0; i < survivors; i++ {
		if errs[i] != nil || results[i] != "base-content\n" {
			t.Fatalf("survivor %d: got %q, err=%v", i, results[i], errs[i])
		}
	}
	if cached, ok := c.getBase("a.go"); !ok || cached != "base-content\n" {
		t.Fatalf("expected base cache to store coalesced result, got %q ok=%v", cached, ok)
	}
}

func TestFileReadCacheCancelsUnderlyingLoaderWhenAllWaitersCancel(t *testing.T) {
	c := newFileReadCache()
	started := make(chan struct{})
	loaderCanceled := make(chan struct{})

	loader := func(ctx context.Context) (cachedHeadFile, error) {
		close(started)
		<-ctx.Done()
		close(loaderCanceled)
		return cachedHeadFile{}, ctx.Err()
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = c.loadHead(ctx1, "slow.go", loader)
	}()
	<-started
	go func() {
		defer wg.Done()
		_, _ = c.loadHead(ctx2, "slow.go", loader)
	}()
	time.Sleep(15 * time.Millisecond)
	cancel1()
	select {
	case <-loaderCanceled:
		t.Fatal("loader canceled while one waiter was still active")
	case <-time.After(15 * time.Millisecond):
	}
	cancel2()
	select {
	case <-loaderCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("loader was not canceled after all waiters canceled")
	}
	wg.Wait()

	if _, ok := c.getHead("slow.go"); ok {
		t.Fatal("canceled flight must not populate cache")
	}
}

func TestFileReadCacheRecoversLoaderPanicWithoutHangingWaiters(t *testing.T) {
	c := newFileReadCache()
	_, err := c.loadBase(context.Background(), "panic.go", func(context.Context) (string, error) {
		panic("boom")
	})
	if err == nil || !strings.Contains(err.Error(), "panic: boom") {
		t.Fatalf("expected recovered panic error, got %v", err)
	}
	// Subsequent load for the same key must succeed cleanly after inflight cleanup.
	got, err := c.loadBase(context.Background(), "panic.go", func(context.Context) (string, error) {
		return "recovered\n", nil
	})
	if err != nil || got != "recovered\n" {
		t.Fatalf("expected retry after panic to succeed, got %q err=%v", got, err)
	}
}
