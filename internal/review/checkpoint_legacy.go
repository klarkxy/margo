package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/store"
)

// The caller owns the new key. Never infer an old record's identity from
// prompt text. Only the exact v7 fingerprint can claim its files.
func (s *CheckpointStore) upgradeLegacy(opts Options, common CommonPrompts, key string) error {
	if !opts.Fresh {
		if _, err := os.Lstat(filepath.Join(s.dir, key+".json")); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	snap := opts.checklists
	if snap == nil {
		snap = newChecklistSnapshot(context.Background(), opts.Input, opts.DisableBuiltInChecklists, opts.ChecklistByteCap)
	}
	old := checkpointFingerprint(common, opts, snap, true)
	if _, err := os.Lstat(filepath.Join(s.dir, old+".json")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	release, err := store.AcquireCheckpoint(s.dir, old)
	if err != nil {
		return err
	}
	defer release()
	if opts.Fresh {
		return store.DeleteCheckpointFiles(s.dir, old)
	}
	cp, err := s.Load(old)
	if err != nil || cp == nil || !cp.refreshRequirements(opts.Input.PR) {
		return err
	}
	cp.Key = key
	cp.setOwner(opts.Input)
	// Link payloads before publishing the new record. A crash leaves either
	// the original intact or both records readable. Only host-issued IDs for
	// this head can become paths. Missing files still carry read evidence.
	outputs := agent.ResumeOutputs(s.dir, old, opts.Input.Head, cp.Outputs)
	cp.Outputs = outputs.Sources()
	var linked []string
	defer func() {
		for _, path := range linked {
			_ = os.Remove(path)
		}
	}()
	for id := range cp.Outputs {
		src := filepath.Join(s.dir, old+"."+id+".tmp")
		dst := filepath.Join(s.dir, key+"."+id+".tmp")
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			continue
		}
		if err != nil {
			return err
		}
		if err := os.Link(src, dst); err != nil {
			if other, statErr := os.Lstat(dst); statErr == nil && os.SameFile(info, other) {
				continue
			}
			return err
		}
		linked = append(linked, dst)
	}
	if err := s.save(context.Background(), cp); err != nil {
		return err
	}
	linked = nil
	return store.DeleteCheckpointFiles(s.dir, old)
}
