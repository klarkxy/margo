package api

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

const keyCleanupPath = configSavePath + "/retry-key-cleanup"

// Failed contains provider names only. In particular, a credential backend
// may include sensitive arguments in errors and must not be echoed here.
type KeyCleanupResult struct {
	Failed  []string `json:"failed"`
	Check   []string `json:"check,omitempty"`
	RetryID string   `json:"retry_id,omitempty"`
}

type keyCleanupState struct {
	mu      sync.Mutex
	id      string
	pending *store.ProviderKeyCleanup
}

// A subsequent save replaces the file and expires the old cleanup. There is
// no endpoint that accepts a client-supplied list of unconfigured key names.
func (s *keyCleanupState) save(file *ConfigFile, cfg store.Config, revision string) (string, *KeyCleanupResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if file.SaveWithProviderCleanup == nil {
		// Older injected backends cannot provide an atomic cleanup receipt.
		rev, err := file.Save(cfg, revision)
		if err == nil {
			s.pending, s.id = nil, ""
		}
		return rev, nil, err
	}
	rev, pending, err := file.SaveWithProviderCleanup(cfg, revision, secret.Delete)
	if err != nil {
		return "", nil, err
	}
	s.pending = pending
	s.id = ""
	if pending != nil && len(pending.Failed()) != 0 {
		s.id = rand.Text()
	}
	return rev, s.result(), nil
}

func (s *keyCleanupState) result() *KeyCleanupResult {
	if s.pending == nil {
		return &KeyCleanupResult{Failed: []string{}}
	}
	return &KeyCleanupResult{Failed: s.pending.Failed(), Check: s.pending.Check(), RetryID: s.id}
}

type cleanupRequest struct {
	RetryID string `json:"retry_id"`
}

func (s *keyCleanupState) retry(w http.ResponseWriter, r *http.Request) {
	var req cleanupRequest
	if !decode(w, r, &req) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.RetryID == "" || s.pending == nil || s.id != req.RetryID {
		writeError(w, store.ErrConfigConflict)
		return
	}
	if err := s.pending.Retry(); err != nil {
		if errors.Is(err, store.ErrConfigConflict) {
			s.pending, s.id = nil, ""
		}
		writeError(w, err)
		return
	}
	llm.ResetMagpieCache()
	if len(s.pending.Failed()) == 0 {
		s.pending = nil
		s.id = ""
	}
	writeJSON(w, http.StatusOK, s.result())
}

// RetryProviderKeyCleanup never repeats the config PUT. An absent response
// cannot count as successful deletion (for example after a service restart).
func (c *Client) RetryProviderKeyCleanup(ctx context.Context, id string) (KeyCleanupResult, error) {
	var result KeyCleanupResult
	if err := c.do(ctx, http.MethodPost, keyCleanupPath, cleanupRequest{RetryID: id}, &result); err != nil {
		return KeyCleanupResult{}, err
	}
	if result.Failed == nil {
		return KeyCleanupResult{}, store.ErrConfigConflict
	}
	return result, nil
}
