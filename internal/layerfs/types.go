// Package layerfs connects optional review snapshots to the LayerFS v2 CLI.
package layerfs

import (
	"context"
	"sync"
	"time"
)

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
