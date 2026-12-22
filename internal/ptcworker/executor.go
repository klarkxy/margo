package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sync/atomic"

	"github.com/klarkxy/margo/internal/ptc"
)

// ExecutionVersion covers the read API and state semantics, the wire protocol
// and the linked JavaScript runtime. A dependency upgrade invalidates resumes.
var ExecutionVersion = executionVersion()

func executionVersion() string {
	id := fmt.Sprintf("ptc-v1/wire-%d", version)
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/dop251/goja" {
				if dep.Replace != nil {
					dep = dep.Replace
				}
				return id + "/" + dep.Path + "@" + dep.Version
			}
		}
	}
	return id
}

type scriptRequest struct {
	Code   *string                    `json:"code"`
	Inputs json.RawMessage            `json:"inputs,omitempty"`
	State  map[string]json.RawMessage `json:"state,omitempty"`
}

type hostError struct{ error }

func (e hostError) Unwrap() error { return e.error }

// Executor owns a single review's quotas and isolation availability.
type Executor struct {
	review   Review
	disabled atomic.Bool
}

func NewExecutor() *Executor { return &Executor{} }

func (e *Executor) Reason() string {
	if e.disabled.Load() {
		return ErrIsolation.Error()
	}
	return ""
}

func (e *Executor) Probe(ctx context.Context) error {
	deny := Host{
		Validate: func(context.Context, string, json.RawMessage) error { return errProtocol },
		Call:     func(context.Context, string, json.RawMessage) (json.RawMessage, error) { return nil, errProtocol },
	}
	result, err := e.Execute(ctx, json.RawMessage(`{"code":"emit(true)"}`), deny, nil)
	if err != nil {
		return err
	}
	if len(result.Emits) != 1 || string(result.Emits[0]) != "true" {
		e.disabled.Store(true)
		return ErrIsolation
	}
	return nil
}

func (e *Executor) Execute(ctx context.Context, args json.RawMessage, host Host, state map[string]json.RawMessage) (ptc.Result, error) {
	if e.disabled.Load() {
		return ptc.Result{}, ErrIsolation
	}
	var req scriptRequest
	if json.Unmarshal(args, &req) != nil || req.Code == nil {
		return ptc.Result{}, ErrScript
	}
	// Only the host may supply state, even if the model sends a state field.
	req.State = state
	input, err := json.Marshal(req)
	if err != nil {
		return ptc.Result{}, ErrScript
	}
	if len(input) > maxFrame-header {
		return ptc.Result{}, ErrBudget
	}
	data, err := e.review.Run(ctx, input, host)
	if err != nil {
		var hostErr hostError
		if errors.As(err, &hostErr) || errors.Is(err, ErrScript) ||
			errors.Is(err, ErrBudget) || errors.Is(err, ErrBusy) ||
			errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ptc.Result{}, err
		}
		e.disabled.Store(true)
		return ptc.Result{}, ErrIsolation
	}
	return e.decodeResult(data)
}

var ErrNoEmit = fmt.Errorf("%w: explicit emit required", ErrScript)

func (e *Executor) decodeResult(data []byte) (ptc.Result, error) {
	var result *ptc.Result
	if json.Unmarshal(data, &result) != nil || result == nil {
		e.disabled.Store(true)
		return ptc.Result{}, ErrIsolation
	}
	if len(result.Emits) == 0 {
		return ptc.Result{}, ErrNoEmit
	}
	return *result, nil
}
