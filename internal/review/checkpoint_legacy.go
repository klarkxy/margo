package review

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/store"
)

// The caller owns the new key. Never infer an old record's identity from
// prompt text. Only the exact v7 fingerprint can claim its files.
func (s *CheckpointStore) upgradeLegacy(opts Options, common CommonPrompts, key string) error {
	if s.fresh != nil && !opts.Fresh {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(s.dir, key+".json")); !opts.Fresh && !errors.Is(err, os.ErrNotExist) {
		return err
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
	marker := filepath.Join(s.dir, store.CheckpointImportMarker(old))
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The v7 client still owns the old paths. A separate, empty marker
	// prevents repeated imports after a fresh run or a completed v8 review.
	mark := func() error {
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		return f.Close()
	}
	if opts.Fresh {
		return mark()
	}
	cp, err := s.Load(old)
	if err != nil || cp == nil {
		return err
	}
	// An exact v7 match already includes this request's rendered issues.
	cp.updateRequirements(opts.Input.PR, false)
	cp.Key = key
	cp.UpdatedAt = time.Now().UTC()
	cp.setOwner(opts.Input)
	cp.refreshMessages(common, opts)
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
	for id, source := range cp.Outputs {
		src := filepath.Join(s.dir, old+"."+id+".tmp")
		dst := filepath.Join(s.dir, key+"."+id+".tmp")
		info, err := os.Lstat(src)
		if source.Unavailable || errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
			// Missing data may still contribute delivered read evidence. Never
			// let a pre-existing destination impersonate the missing payload.
			if _, statErr := os.Lstat(dst); !errors.Is(statErr, os.ErrNotExist) {
				if statErr != nil {
					return statErr
				}
				return os.ErrExist
			}
			source.Unavailable = true
			cp.Outputs[id] = source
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
	// Old clients do not acquire our leases. Leave their original record,
	// linked payloads and not-yet-checkpointed output paths intact.
	return mark()
}
