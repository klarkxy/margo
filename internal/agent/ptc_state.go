package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"maps"
	"sync"

	"github.com/klarkxy/margo/internal/ptc"
)

const (
	maxAgentKeys   = 64
	maxAgentBytes  = 256 << 10
	MaxReviewKeys  = 256
	MaxReviewBytes = 1 << 20
	PTCRequery     = "Stored data unavailable. Re-run the original read query."
)

var (
	ErrPTCQuota = errors.New("PTC storage limit exceeded")
	ErrPTCTurn  = errors.New("PTC turn unavailable or out of order")
)

// Version 1 keeps the last accepted value per opaque key. Older or unknown
// snapshots behave like an empty store and a load miss requests a new query.
// PTCSnapshot is embedded only in an accepted turn. Scope binds the host's
// input, branch, endpoint and effective permissions without storing their text.
type PTCSnapshot struct {
	Version int                        `json:"version"`
	Turn    int                        `json:"turn"`
	Scope   [32]byte                   `json:"scope"`
	Values  map[string]json.RawMessage `json:"values"`
}

func (s *PTCSnapshot) Size() (int, int) {
	if s == nil {
		return 0, 0
	}
	n := 0
	for k, v := range s.Values {
		n += len(k) + len(v)
	}
	return len(s.Values), n
}

func (s *PTCSnapshot) valid() bool {
	keys, n := s.Size()
	if keys > maxAgentKeys || n > maxAgentBytes {
		return false
	}
	for k, v := range s.Values {
		if ptc.ValidateStore(k, v) != nil {
			return false
		}
	}
	return true
}

func cloneValues(values map[string]json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(values))
	for k, v := range values {
		out[k] = bytes.Clone(v)
	}
	return out
}

// PTCTurn owns one attempt. Call numbers are one-based in model order.
// Discard the turn on rejection. A failed call seals the whole attempt.
type PTCTurn struct {
	mu    sync.Mutex
	next  int
	state PTCSnapshot
}

func BeginPTCTurn(input, branch, endpoint, permissions string, turn int, resume *TurnCheckpoint) (*PTCTurn, error) {
	if input == "" || branch == "" || endpoint == "" || permissions == "" || turn < 1 {
		return nil, ErrPTCTurn
	}
	id, _ := json.Marshal([4]string{input, branch, endpoint, permissions})
	t := &PTCTurn{next: 1, state: PTCSnapshot{Version: 1, Turn: turn, Scope: sha256.Sum256(id), Values: make(map[string]json.RawMessage)}}
	if resume != nil && resume.Model == endpoint && resume.CompletedTurns > 0 && resume.CompletedTurns < turn {
		s := resume.PTC
		if s != nil && s.Version == 1 && s.Turn == resume.CompletedTurns && s.Scope == t.state.Scope && s.valid() {
			t.state.Values = cloneValues(s.Values)
		}
	}
	return t, nil
}

// StageCall consumes a call number even on failure. The candidate shares the
// immutable input snapshot and replaces it only after successful delivery.
func (t *PTCTurn) StageCall(ctx context.Context, call int, reserve func(int, int) (func(bool), error), run func(context.Context, map[string]json.RawMessage) (ptc.Result, error)) (func(bool), string, error) {
	t.mu.Lock()
	if t.next == 0 || t.next != call {
		t.mu.Unlock()
		return nil, "", ErrPTCTurn
	}
	candidate := PTCTurn{next: call, state: t.state}
	t.next++
	t.mu.Unlock()
	_, hint, err := candidate.Invoke(ctx, call, run)
	if err != nil {
		return nil, hint, err
	}
	finish, err := reserve(candidate.state.Size())
	if err != nil {
		return nil, hint, err
	}
	return func(accepted bool) {
		t.mu.Lock()
		defer t.mu.Unlock()
		accepted = accepted && t.next == call+1 && ctx.Err() == nil
		finish(accepted)
		if accepted {
			t.state = candidate.state
		}
	}, hint, nil
}

// Invoke passes a detached snapshot to the worker adapter. Only emitted data
// and the recovery hint may enter model history. Loads are not tool reads.
func (t *PTCTurn) Invoke(ctx context.Context, call int, run func(context.Context, map[string]json.RawMessage) (ptc.Result, error)) ([]json.RawMessage, string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.next == 0 || call != t.next {
		t.next = 0
		return nil, "", ErrPTCTurn
	}
	t.next = 0
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	result, err := run(ctx, cloneValues(t.state.Values))
	if err != nil {
		var failure *ptc.Error
		if errors.As(err, &failure) && failure == nil {
			return nil, "", ErrPTCTurn
		}
		if failure != nil && failure.Missing {
			return nil, PTCRequery, err
		}
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if len(result.Stores) > maxAgentKeys {
		return nil, "", ErrPTCQuota
	}
	if len(result.Emits) == 0 {
		return nil, "", ErrPTCTurn
	}
	candidate := t.state
	candidate.Values = maps.Clone(t.state.Values)
	for k, v := range result.Stores {
		if err := ptc.ValidateStore(k, v); err != nil {
			return nil, "", err
		}
		candidate.Values[k] = v
		if len(candidate.Values) > maxAgentKeys {
			return nil, "", ErrPTCQuota
		}
	}
	if _, n := candidate.Size(); n > maxAgentBytes {
		return nil, "", ErrPTCQuota
	}
	candidate.Values = cloneValues(candidate.Values)
	t.state = candidate
	t.next = call + 1
	hint := ""
	if result.Missing {
		hint = PTCRequery
	}
	return result.Emits, hint, nil
}

// Seal consumes the attempt. The coordinator publishes this candidate only
// together with the corresponding messages after checking the review budget.
func (t *PTCTurn) Seal(ctx context.Context, turn int) (*PTCSnapshot, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := t.next
	t.next = 0
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if next == 0 || turn != t.state.Turn {
		return nil, ErrPTCTurn
	}
	s := t.state
	t.state = PTCSnapshot{}
	return &s, nil
}
