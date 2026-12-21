package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/readlimit"
)

var errReadFailed = errors.New("PTC read failed")

func (r *Review) countRead(hit bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if hit {
		r.stats.Coalesced++
	} else {
		r.stats.HostReads++
	}
}

func (r *Review) invoke(ctx context.Context, h Host, name string, args json.RawMessage) (data json.RawMessage, err error) {
	original := h.Call
	h.Call = func(ctx context.Context, tool string, raw json.RawMessage) (json.RawMessage, error) {
		r.countRead(false)
		return original(ctx, tool, raw)
	}
	if name == "read_file" || name == "read_base_file" {
		ctx = readlimit.WithSinglePermit(ctx)
	}
	data, err = h.read(ctx, frame{Tool: name, Data: args})
	if err == nil || !ptc.IsReadTool(name) ||
		errors.Is(err, ErrBudget) || errors.Is(err, ErrBusy) || errors.Is(err, ErrHostPanic) ||
		errors.Is(err, errProtocol) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return data, err
	}
	return nil, errReadFailed
}

// A read_files coordinator takes permits at the leaves, including base preload.
func permit(ctx context.Context, name string) (func(), error) {
	if name == "read_files" {
		return func() {}, ctx.Err()
	}
	return readlimit.Acquire(ctx)
}

func (r *Review) dispatch(ctx context.Context, h Host, f frame) (json.RawMessage, error) {
	// Reserve one P03 callback slot per worker request, never per nested read.
	return withCallback(ctx, func() (json.RawMessage, error) { return r.execute(ctx, h, f) })
}
func (r *Review) execute(ctx context.Context, h Host, f frame) (json.RawMessage, error) {
	ctx = readlimit.WithLimit(ctx, readlimit.RoundLimit)
	ctx = readlimit.Observe(ctx, func(hit bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if hit {
			r.stats.CacheHits++
		} else {
			r.stats.FileReads++
		}
	})
	if f.Tool != "batch" {
		release, err := permit(ctx, f.Tool)
		if err != nil {
			return nil, err
		}
		ctx, release := readlimit.Bind(ctx, release)
		defer release()
		return r.invoke(ctx, h, f.Tool, f.Data)
	}
	items, err := ptc.ParseBatch(f.Data)
	if err != nil {
		return nil, errProtocol
	}
	// Only this batch shares a host, snapshot and permission scope. Exact argument
	// bytes keep every path, revision and read option in the identity.
	type key struct{ tool, args string }
	first := make(map[key]int)
	indices := make([]int, len(items))
	out := make([]ptc.BatchResult, len(items))
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	for i, item := range items {
		if ctx.Err() != nil {
			break
		}
		k := key{item.Tool, string(item.Args)}
		if j, ok := first[k]; ok {
			indices[i] = j
			r.countRead(true)
			continue
		}
		first[k], indices[i] = i, i
		release, e := permit(ctx, item.Tool)
		if e != nil {
			cancel(e)
			break
		}
		wg.Go(func() {
			ctx, release := readlimit.Bind(ctx, release)
			defer release()
			data, e := r.invoke(ctx, h, item.Tool, item.Args)
			if e != nil {
				if e != errReadFailed {
					cancel(e)
				}
				return
			}
			if len(data) > maxFrame-header {
				cancel(ErrBudget)
				return
			}
			if !json.Valid(data) {
				cancel(errProtocol)
				return
			}
			out[i].Data = data
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	// Bound the envelope as it grows. Reuse validated JSON verbatim, including null.
	buf := []byte{'['}
	for i, j := range indices {
		if i > 0 {
			buf = append(buf, ',')
		}
		data := out[j].Data
		if data == nil {
			buf = append(buf, '{', '}')
		} else {
			buf = append(buf, `{"data":`...)
			if len(buf)+len(data)+2 > maxFrame-header {
				return nil, ErrBudget
			}
			buf = append(buf, data...)
			buf = append(buf, '}')
		}
	}
	if len(buf)+1 > maxFrame-header {
		return nil, ErrBudget
	}
	return append(buf, ']'), nil
}
