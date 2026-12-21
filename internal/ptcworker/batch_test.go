package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/readlimit"
)

func pipeBatch(t *testing.T, r *Review, input json.RawMessage, h Host, l limits) (json.RawMessage, error) {
	t.Helper()
	in, w := io.Pipe()
	rd, out := io.Pipe()
	defer rd.Close()
	defer w.Close()
	go func() { defer in.Close(); defer out.Close(); serve(in, out) }()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	clock := &phaseClock{cancel: cancel, script: l.script, io: l.io}
	clock.start(false)
	defer func() { clock.timer.Stop() }()
	return exchange(ctx, w, rd, frame{Kind: "run", Version: version, Request: 1, Data: input}, h, &meter{review: r, limits: l}, clock)
}

func TestBatchWorkerOrderAndBudget(t *testing.T) {
	req, _ := json.Marshal(ptc.Request{Code: `emit(batch([1,2,3,1].map(n=>({tool:"read_file",args:{n}}))))`})
	var r Review
	second, third := make(chan struct{}), make(chan struct{})
	h := Host{Validate: func(context.Context, string, json.RawMessage) error { return nil }, Call: func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		switch string(args) {
		case `{"n":1}`:
			select {
			case <-second:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []byte(`[]`), nil
		case `{"n":2}`:
			select {
			case <-third:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			close(second)
			return nil, errors.New("failed")
		case `{"n":3}`:
			close(third)
			return []byte(`3`), nil
		}
		return nil, errors.New("unexpected")
	}}
	l := defaults
	l.call.Calls = 3
	if _, err := pipeBatch(t, &r, req, h, l); !errors.Is(err, ErrBudget) || r.Stats().HostReads != 0 {
		t.Fatalf("budget: %v %+v", err, r.Stats())
	}
	raw, err := pipeBatch(t, &r, req, h, defaults)
	var got ptc.Result
	if err != nil || json.Unmarshal(raw, &got) != nil || !got.Partial || len(got.Failed) != 1 || len(got.Emits) != 1 || string(got.Emits[0]) != `[[],{"ok":false,"items":[]},3,[]]` {
		t.Fatalf("%s %v %+v", raw, err, r.Stats())
	}
	if s := r.Stats(); s.Calls != 4 || s.HostReads != 3 || s.Coalesced != 1 {
		t.Fatal(s)
	}
}

func TestBatchSharedCapacity(t *testing.T) {
	testSharedCapacity(t, false)
}
func TestBatchSharedCancellation(t *testing.T) { testSharedCapacity(t, true) }
func testSharedCapacity(t *testing.T, timeout bool) {
	for _, limit := range []int{1, 3} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(readlimit.WithLimit(t.Context(), limit), time.Second)
			defer cancel()
			gate := make(chan struct{})
			var active, peak, starts atomic.Int32
			leaf := func(ctx context.Context) error {
				starts.Add(1)
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); old < n && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-gate:
					return nil
				}
			}
			h := Host{Validate: func(context.Context, string, json.RawMessage) error { return nil }, Call: func(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
				if name == "read_files" {
					release, err := readlimit.Acquire(ctx)
					if err != nil {
						return nil, err
					}
					defer release()
				}
				return []byte(`null`), leaf(ctx)
			}}
			var r Review
			f := frame{Tool: "batch", Data: []byte(`[{"tool":"read_files","args":{"files":[{"path":"a"}]}},{"tool":"read_files","args":{"files":[{"path":"b"}]}},{"tool":"grep","args":{}}]`)}
			done := make(chan error, 3)
			for range 2 {
				go func() { _, err := r.dispatch(ctx, h, f); done <- err }()
			}
			go func() {
				release, err := readlimit.Acquire(ctx)
				if err == nil {
					defer release()
					err = leaf(ctx)
				}
				done <- err
			}()
			synctest.Wait()
			if active.Load() != int32(limit) || peak.Load() != int32(limit) {
				t.Errorf("before release: active=%d peak=%d limit=%d", active.Load(), peak.Load(), limit)
			}
			var want error
			if timeout {
				want = context.DeadlineExceeded
				time.Sleep(time.Second)
			} else {
				close(gate)
			}
			for range 3 {
				if err := <-done; !errors.Is(err, want) {
					t.Fatal(err)
				}
			}
			if peak.Load() != int32(limit) || (!timeout && starts.Load() != 7) || active.Load() != 0 {
				t.Fatalf("peak %d starts %d active %d", peak.Load(), starts.Load(), active.Load())
			}
		})
	}
}

func TestDirectReadPipe(t *testing.T) {
	req, _ := json.Marshal(ptc.Request{Code: `emit([read_file({}),read_file({path:'a'})])`})
	ordinary := errors.New("ordinary read failure")
	for _, failure := range []error{ordinary, ErrBudget, context.Canceled, context.DeadlineExceeded, errProtocol, ErrHostPanic} {
		t.Run(failure.Error(), func(t *testing.T) {
			h := Host{Validate: func(context.Context, string, json.RawMessage) error { return nil }, Call: func(_ context.Context, _ string, args json.RawMessage) (json.RawMessage, error) {
				if string(args) == "{}" {
					return nil, failure
				}
				return []byte(`null`), nil
			}}
			var r Review
			data, err := pipeBatch(t, &r, req, h, defaults)
			if failure != ordinary {
				if !errors.Is(err, failure) || data != nil || r.Stats().Calls != 1 {
					t.Fatalf("%s %v %+v", data, err, r.Stats())
				}
				return
			}
			var got ptc.Result
			if err != nil || json.Unmarshal(data, &got) != nil || !got.Partial || len(got.Failed) != 1 || got.Failed[0] != "read_file" || len(got.Emits) != 1 || string(got.Emits[0]) != `[{"ok":false,"items":[]},null]` {
				t.Fatalf("%s %v", data, err)
			}
		})
	}
}

func TestBatchInvalidSuccess(t *testing.T) {
	for _, raw := range []string{"", "{"} {
		h := Host{Validate: func(context.Context, string, json.RawMessage) error { return nil }, Call: func(context.Context, string, json.RawMessage) (json.RawMessage, error) { return []byte(raw), nil }}
		req, _ := json.Marshal(ptc.Request{Code: `emit(batch([{tool:'grep',args:{}}]))`})
		if data, err := pipeBatch(t, new(Review), req, h, defaults); !errors.Is(err, errProtocol) || data != nil {
			t.Fatalf("%q: %s %v", raw, data, err)
		}
	}
}
