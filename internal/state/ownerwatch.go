package state

import (
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

// LoadOwnerWatchSnapshot returns the visibility snapshot of one lowercase
// owner, or nil when none was saved. It satisfies watch.OwnerSnapshots.
func (s *Store) LoadOwnerWatchSnapshot(owner string) (*store.OwnerWatchSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cache, err := s.loadWatchCacheLocked()
	if err != nil {
		return nil, err
	}
	snapshot, ok := cache.OwnerWatch[strings.ToLower(owner)]
	if !ok {
		return nil, nil
	}
	return &snapshot, nil
}

// SaveOwnerWatchSnapshot persists the visibility snapshot of one owner under
// its lowercase key.
func (s *Store) SaveOwnerWatchSnapshot(owner string, snapshot store.OwnerWatchSnapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cache, err := s.loadWatchCacheLocked()
	if err != nil {
		return err
	}
	if cache.OwnerWatch == nil {
		cache.OwnerWatch = map[string]store.OwnerWatchSnapshot{}
	}
	cache.OwnerWatch[strings.ToLower(owner)] = snapshot
	return s.saveWatchCacheLocked(cache)
}
