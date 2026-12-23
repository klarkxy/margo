package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/structured"
)

var errReadOverrun = fmt.Errorf("%w: read backend exceeded its output limit", ptcworker.ErrBudget)
var ErrReadBudget = errors.New("read budget too small for required metadata; increase budget before retrying")

type structuredReadTool interface {
	Tool
	ReadJSON(context.Context, json.RawMessage, int) (json.RawMessage, error)
}

type safeReadError interface {
	error
	SafeReadMessage() string
}

// StructuredRead forwards a wrapped tool without invoking its native evidence tracker.
func StructuredRead(ctx context.Context, tool Tool, raw json.RawMessage, limit int) (json.RawMessage, error) {
	t, ok := tool.(structuredReadTool)
	if !ok {
		return nil, errors.New("read tool unavailable")
	}
	return t.ReadJSON(ctx, raw, limit)
}

// PTCHost binds only the read capabilities of this invocation. Call also
// validates independently so a caller cannot skip the worker's preflight.
func (cfg RunConfig) PTCHost() ptcworker.Host {
	return cfg.ptcHost(func() int { return cfg.ToolOutputCap })
}

func (cfg RunConfig) ptcHost(readLimit func() int) ptcworker.Host {
	tools := slices.Clone(cfg.Tools)
	resolve := func(name string, args json.RawMessage) (structuredReadTool, json.RawMessage, error) {
		t, ok := findTool(tools, name).(structuredReadTool)
		if !ok || !ptc.IsReadTool(name) {
			return nil, nil, errors.New("read tool unavailable")
		}
		normalized, err := structured.NormalizeToolArgs(args, t.Schema())
		if err != nil {
			return nil, nil, errors.New("invalid read arguments")
		}
		return t, normalized, nil
	}
	return ptcworker.Host{
		Validate: func(ctx context.Context, name string, args json.RawMessage) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			_, _, err := resolve(name, args)
			return err
		},
		Call: func(ctx context.Context, name string, args json.RawMessage) (data json.RawMessage, err error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			defer func() {
				if recover() != nil {
					data, err = nil, errors.New("read failed")
				}
			}()
			t, normalized, err := resolve(name, args)
			if err != nil {
				return nil, err
			}
			limit := readLimit()
			data, err = t.ReadJSON(ctx, normalized, limit)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if limit > 0 && len(data) > limit {
				return nil, errReadOverrun
			}
			if errors.Is(err, ErrReadBudget) {
				return nil, ErrReadBudget
			}
			var safeErr safeReadError
			if errors.As(err, &safeErr) {
				payload, marshalErr := json.Marshal(struct {
					OK    bool       `json:"ok"`
					Items []struct{} `json:"items"`
					Error string     `json:"error"`
				}{
					OK:    false,
					Items: []struct{}{},
					Error: safeErr.SafeReadMessage(),
				})
				if marshalErr != nil {
					return nil, errors.New("read failed")
				}
				if limit > 0 && len(payload) > limit {
					return nil, ErrReadBudget
				}
				return payload, nil
			}
			if err != nil {
				return nil, errors.New("read failed")
			}
			return data, nil
		},
	}
}
