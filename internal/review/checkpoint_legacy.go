package review

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/store"
)

// Local reviews have no revision-wide identity. Only other records can
// hold a legacy rendering once the current key is cleared. Avoid leaving
// one marker per local diff in otherwise empty caches.
func (s *CheckpointStore) recordLocalFinishLocked(key string, now time.Time) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if other, ok := strings.CutSuffix(entry.Name(), ".json"); ok && other != key && store.ValidateCheckpointKey(other) == nil {
			return s.recordFinishLocked(key, now)
		}
	}
	return nil
}

// The caller owns the new key. Never infer an old record's identity from
// prompt text. Only the exact v7 fingerprint can claim its files.
func (s *CheckpointStore) upgradeLegacy(opts Options, common CommonPrompts, key string, cutoff time.Time) error {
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
	if opts.Fresh {
		return markImported(marker)
	}
	cp, err := s.Load(old)
	if err != nil || cp == nil {
		return err
	}
	cp.setOwner(opts.Input)
	if cp.UpdatedAt.Before(cutoff) || s.finishedBefore(cp.PR, cp.Head, cp.UpdatedAt) {
		return markImported(marker)
	}
	// An exact v7 match already includes this request's rendered issues.
	cp.updateRequirements(opts.Input.PR, false)
	cp.Key, cp.ImportedFrom = key, old
	cp.LegacySourcesChecked = false
	cp.UpdatedAt = time.Now().UTC()
	cp.refreshMessages(common, opts)
	// Link payloads before publishing the new record. A crash leaves either
	// the original intact or both records readable. Only host-issued IDs for
	// this head can become paths. v7 had no private copy mappings.
	for id, src := range cp.Outputs {
		src.CopyID = ""
		cp.Outputs[id] = src
	}
	outputs := agent.ResumeOutputs(s.dir, old, opts.Input.Head, cp.Outputs)
	cp.Outputs = outputs.Sources()
	var createdPaths []string
	defer func() {
		for _, path := range createdPaths {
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
		createdID, err := s.importPayload(src, key, id, info, os.Link)
		if err != nil {
			return err
		}
		if createdID != "" {
			createdPaths = append(createdPaths, filepath.Join(s.dir, key+"."+createdID+".tmp"))
			if createdID != id {
				source.CopyID = createdID
				cp.Outputs[id] = source
			}
		}
	}
	cp.verifyLegacySources(s.dir, opts.Input.Head)
	if err := s.save(context.Background(), cp); err != nil {
		return err
	}
	createdPaths = nil
	// Old clients do not acquire our leases. Leave their original record,
	// linked payloads and not-yet-checkpointed output paths intact.
	return markImported(marker)
}

// Also cover records imported by a previous v8 build. Subsequent native
// saves keep their own source metadata, including evidence-only results.
func (cp *Checkpoint) verifyLegacySources(dir, head string) {
	if cp.ImportedFrom == "" || cp.LegacySourcesChecked {
		return
	}
	outputs := agent.ResumeOutputs(dir, cp.Key, head, cp.Outputs)
	cp.Outputs = outputs.VerifiedLegacySources(cp.SurveyMessages, cp.InProgressAgents)
	cp.LegacySourcesChecked = true
}

// The source key travels with the atomic v8 save. The v7 fingerprint might
// already differ on the next attempt (for example, after a base push).
func (s *CheckpointStore) repairImportMarker(old, key string) error {
	if err := store.ValidateCheckpointKey(old); err != nil {
		return err
	}
	if old == key {
		return os.ErrInvalid
	}
	marker := filepath.Join(s.dir, store.CheckpointImportMarker(old))
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	release, err := store.AcquireCheckpoint(s.dir, old)
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Lstat(filepath.Join(s.dir, old+".json")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return markImported(marker)
}

func markImported(marker string) error {
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// A hard link can be verified by file identity after a crash. A copied
// file cannot. Give each copy a new host ID and publish the mapping only
// with the atomic checkpoint. An interrupted copy is an ordinary orphan.
func (s *CheckpointStore) importPayload(src, key, id string, info os.FileInfo, link func(string, string) error) (string, error) {
	dst := filepath.Join(s.dir, key+"."+id+".tmp")
	if err := link(src, dst); err == nil {
		return id, nil
	} else if other, statErr := os.Lstat(dst); !errors.Is(statErr, os.ErrNotExist) {
		if statErr == nil && os.SameFile(info, other) {
			return "", nil
		}
		return "", err
	}
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	current, err := in.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, current) || !current.Mode().IsRegular() || current.Size() != info.Size() {
		return "", os.ErrInvalid
	}
	copyID := rand.Text()
	dst = filepath.Join(s.dir, key+"."+copyID+".tmp")
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, copyErr := io.CopyN(out, in, info.Size())
	if err := errors.Join(copyErr, out.Close()); err != nil {
		_ = os.Remove(dst)
		return "", err
	}
	return copyID, nil
}
