// Package layerfs connects optional review snapshots to the LayerFS v2 CLI.
package layerfs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// TimeoutSource identifies which deadline caused a LayerFS operation to time out.
type TimeoutSource string

const (
	TimeoutCall     TimeoutSource = "call_timeout"
	TimeoutSync     TimeoutSource = "sync_timeout"
	TimeoutLockWait TimeoutSource = "lock_wait"
	TimeoutCaller   TimeoutSource = "caller_deadline"
)

// OpError attributes a LayerFS timeout or cancellation to its operation,
// controlling timeout source, and elapsed duration while preserving errors.Is
// compatibility with the underlying context error.
type OpError struct {
	Op      string
	Source  TimeoutSource
	Limit   time.Duration
	Elapsed time.Duration
	Err     error
}

func formatElapsed(d time.Duration) string {
	if d >= time.Millisecond {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Microsecond).String()
}

func (e *OpError) Error() string {
	if e == nil {
		return ""
	}
	op := e.Op
	if op == "" {
		op = "call"
	}
	var details []string
	if e.Source != "" {
		if e.Limit > 0 {
			details = append(details, fmt.Sprintf("%s %s", e.Limit, e.Source))
		} else {
			details = append(details, string(e.Source))
		}
	}
	if e.Elapsed > 0 {
		details = append(details, "elapsed "+formatElapsed(e.Elapsed))
	}
	if len(details) > 0 {
		return fmt.Sprintf("layerfs %s (%s): %v", op, strings.Join(details, ", "), e.Err)
	}
	return fmt.Sprintf("layerfs %s: %v", op, e.Err)
}

func (e *OpError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsCallTimeout reports whether err is a LayerFS CLI call_timeout expiration,
// distinct from caller cancellation or an outer deadline expiring.
func IsCallTimeout(err error) bool {
	var opErr *OpError
	return errors.As(err, &opErr) && opErr.Source == TimeoutCall && errors.Is(opErr.Err, context.DeadlineExceeded)
}

// FallbackTimeoutThreshold is the number of consecutive LayerFS dependency
// timeouts before a non-strict snapshot latches onto its fallback backend.
const FallbackTimeoutThreshold = 2

type Config struct {
	Command     string   `json:"command,omitempty"`
	Args        []string `json:"args,omitempty"`
	Root        string   `json:"root,omitempty"`
	WSLDistro   string   `json:"wsl_distro,omitempty"`
	SyncTimeout string   `json:"sync_timeout,omitempty"`
	CallTimeout string   `json:"call_timeout,omitempty"`
}

func (c Config) SyncDuration() time.Duration {
	d, err := time.ParseDuration(c.SyncTimeout)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

type Caller interface {
	Call(context.Context, []byte, any, ...string) error
}

type Snapshot struct {
	Client                   Caller
	Project, Base, Head      string
	GitDir, BaseSHA, HeadSHA string
	Root, Backend            string
	mu                       sync.Mutex
	failure                  error
	cancel                   context.CancelCauseFunc
	consecutiveTimeouts      int
	fallbackLatched          bool
}

// FallbackLatched reports whether non-strict fallback has been latched for this
// snapshot after repeated dependency timeouts. Strict snapshots never latch.
func (s *Snapshot) FallbackLatched() bool {
	if s == nil || s.Backend == "layerfs-strict" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fallbackLatched
}

// RecordOpSuccess resets the consecutive dependency-timeout streak unless the
// fallback latch has already tripped. Once latched, a late concurrent success
// never reopens the latch.
func (s *Snapshot) RecordOpSuccess() {
	if s == nil || s.Backend == "layerfs-strict" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fallbackLatched {
		s.consecutiveTimeouts = 0
	}
}

// RecordOpTimeout records a genuine LayerFS dependency timeout on a non-strict
// snapshot and latches fallback once FallbackTimeoutThreshold is reached. It
// returns latchedNow=true only on the transition that latches the snapshot.
func (s *Snapshot) RecordOpTimeout() (latchedNow bool, latched bool) {
	if s == nil || s.Backend == "layerfs-strict" {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fallbackLatched {
		return false, true
	}
	s.consecutiveTimeouts++
	if s.consecutiveTimeouts >= FallbackTimeoutThreshold {
		s.fallbackLatched = true
		return true, true
	}
	return false, false
}

// Bind limits cancellation to the current review, including parallel tool calls.
func (s *Snapshot) Bind(cancel context.CancelCauseFunc) func() {
	if s == nil {
		return func() {}
	}
	s.mu.Lock()
	s.cancel = cancel
	s.mu.Unlock()
	return func() { s.mu.Lock(); s.cancel = nil; s.mu.Unlock() }
}

// Fail preserves the first strict backend failure even if the model retries.
func (s *Snapshot) Fail(err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure == nil {
		s.failure = err
		if s.cancel != nil {
			s.cancel(err)
		}
	}
}

func (s *Snapshot) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failure
}

// CloneIsolated returns a copy of the snapshot metadata with fresh
// synchronization state and no failure or cancellation binding.
func (s *Snapshot) CloneIsolated() *Snapshot {
	if s == nil {
		return nil
	}
	return &Snapshot{
		Client:  s.Client,
		Project: s.Project,
		Base:    s.Base,
		Head:    s.Head,
		GitDir:  s.GitDir,
		BaseSHA: s.BaseSHA,
		HeadSHA: s.HeadSHA,
		Root:    s.Root,
		Backend: s.Backend,
	}
}
