package store

import (
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/gofrs/flock"
)

// ProviderNamesToCheck returns removed spellings that still have a
// case-insensitive match. Deleting them could erase a retained credential.
// A case-sensitive store may instead have left the old key behind.
func ProviderNamesToCheck(previous, next Config) []string {
	var check []string
	for _, p := range previous.Providers {
		if slices.ContainsFunc(next.Providers, func(q ProviderConfig) bool { return p.Name == q.Name }) ||
			slices.Contains(check, p.Name) {
			continue
		}
		if slices.ContainsFunc(next.Providers, func(q ProviderConfig) bool { return strings.EqualFold(p.Name, q.Name) }) {
			check = append(check, p.Name)
		}
	}
	return check
}

// RemovedProviderNames compares saved configurations. A case-only change
// must not delete the key on a case-insensitive credential store.
func RemovedProviderNames(previous, next Config) []string {
	var removed []string
	for _, p := range previous.Providers {
		if !slices.ContainsFunc(next.Providers, func(q ProviderConfig) bool { return strings.EqualFold(p.Name, q.Name) }) &&
			!slices.Contains(removed, p.Name) {
			removed = append(removed, p.Name)
		}
	}
	return removed
}

// ProviderKeyCleanup is an in-memory receipt. It never holds a key or raw
// credential-store errors. Only names whose deletion failed remain retryable.
type ProviderKeyCleanup struct {
	names    []string
	check    []string
	remove   func(string) error
	revision string
	file     os.FileInfo
}

// SaveConfigWithProviderCleanup reports only config write failures as errors.
// A non-nil receipt means the save committed but cleanup was incomplete.
// A nil remove function preserves all keys, including for CLI --keep-key.
func SaveConfigWithProviderCleanup(cfg Config, revision string, remove func(string) error) (string, *ProviderKeyCleanup, error) {
	if remove == nil {
		rev, err := SaveConfigAtRevision(cfg, revision)
		return rev, nil, err
	}
	keys := &ProviderKeyCleanup{remove: remove}
	rev, err := saveConfigAtRevision(cfg, revision, keys)
	if err != nil || len(keys.names) == 0 && len(keys.check) == 0 {
		return rev, nil, err
	}
	return rev, keys, nil
}

func (k *ProviderKeyCleanup) Failed() []string {
	return append([]string{}, k.names...)
}

// Check lists ambiguous names that are never authorized for retry.
func (k *ProviderKeyCleanup) Check() []string {
	return slices.Clone(k.check)
}

func (k *ProviderKeyCleanup) deleteKeys() {
	failed := k.names[:0]
	for _, name := range k.names {
		if err := k.remove(name); err != nil {
			failed = append(failed, name)
		}
	}
	k.names = failed
}

func (k *ProviderKeyCleanup) afterSave(path, revision string) {
	k.deleteKeys()
	if len(k.names) != 0 {
		k.revision = revision
		k.file, _ = configFileIdentity(path)
	}
}

// Stat the open file so the Windows file ID refers to this replacement,
// even when a later save happens to restore byte-identical JSON.
func configFileIdentity(path string) (os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// Retry only touches the original failed subset and only while the very
// same saved file is current. Callers serialize access to this receipt.
func (k *ProviderKeyCleanup) Retry() error {
	if len(k.names) == 0 {
		return nil
	}
	if k.file == nil {
		return ErrConfigConflict
	}
	path, err := ConfigPath()
	if err != nil {
		return err
	}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	current, err := configFileIdentity(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrConfigConflict
	}
	if err != nil {
		return err
	}
	if !os.SameFile(k.file, current) || !k.file.ModTime().Equal(current.ModTime()) {
		return ErrConfigConflict
	}
	_, rev, err := readConfigData(path)
	if err != nil {
		return err
	}
	if rev != k.revision {
		return ErrConfigConflict
	}
	k.deleteKeys()
	return nil
}
