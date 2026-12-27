package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	CheckpointTTL          = 48 * time.Hour
	checkpointEvictionLock = ".eviction.lock"
	// Logical size of independent checkpoint namespaces. During migration
	// a v7 and v8 payload each count, whether copied or hard-linked.
	checkpointCacheBytes   = 200 << 20
	orphanCheckpointTmpAge = time.Hour
	orphanOutputTmpAge     = 4 * time.Hour
)

var ErrCheckpointBusy = errors.New("checkpoint already in use")

// Lock path -> completion of local maintenance, or nil for an active review.
// The entry covers opening and removing the OS lock as well as holding it.
var checkpointLeases sync.Map

func ValidateCheckpointKey(key string) error {
	if len(key) != 64 || strings.Trim(key, "0123456789abcdef") != "" {
		return fmt.Errorf("invalid checkpoint key %q", key)
	}
	return nil
}

// AcquireCheckpoint protects the complete lifetime of one review, including
// outputs created before the first save. A competing review can run without
// persistence. Maintenance must skip busy keys, even across processes.
func AcquireCheckpoint(dir, key string) (func(), error) {
	return acquireCheckpoint(dir, key, false)
}

func acquireCheckpoint(dir, key string, maintenance bool) (func(), error) {
	if err := ValidateCheckpointKey(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "."+key+".lock")
	// Avoid racing a local Unlock/Remove on Windows, where opening a
	// delete-pending file can fail with a sharing violation or access denied.
	var done chan struct{}
	if maintenance {
		done = make(chan struct{})
	}
	for {
		existing, busy := checkpointLeases.LoadOrStore(path, done)
		if !busy {
			break
		}
		// Never wait for a review. A local sweep only holds this key for
		// filesystem operations, so let it finish before retrying the lock.
		ready := existing.(chan struct{})
		if ready == nil {
			return nil, ErrCheckpointBusy
		}
		<-ready
	}
	release := func() {
		checkpointLeases.Delete(path)
		if done != nil {
			close(done)
		}
	}
	unlock, err := lockCheckpointFile(path)
	if err != nil {
		release()
		return nil, err
	}
	return sync.OnceFunc(func() {
		unlock()
		release()
	}), nil
}

func lockCheckpointFile(path string) (func(), error) {
	lock := flock.New(path)
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrCheckpointBusy
	}
	// On Unix a contender may have opened the previous inode immediately
	// before its owner detached it. Never proceed with a detached lock.
	held, err := lock.Stat()
	current, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !current.Mode().IsRegular() || !os.SameFile(held, current) {
		_ = lock.Unlock()
		return nil, ErrCheckpointBusy
	}
	return func() {
		if runtime.GOOS == "windows" {
			// A new open handle prevents Remove on Windows.
			_ = lock.Unlock()
			_ = os.Remove(path)
		} else {
			_ = os.Remove(path)
			_ = lock.Unlock()
		}
	}, nil
}

type checkpointFiles struct {
	key      string
	record   os.FileInfo
	retired  os.FileInfo
	temps    []os.FileInfo
	size     int64
	modified time.Time
}

func checkpointInventory(dir string) (map[string]*checkpointFiles, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	groups := make(map[string]*checkpointFiles)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") && (strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".finished")) {
			key, _, _ := strings.Cut(name[1:], ".")
			if ValidateCheckpointKey(key) == nil && (name == "."+key+".lock" || name == CheckpointFinishMarker(key)) {
				expireCheckpointMetadata(dir, key, entry)
			}
			continue
		}
		key, record := strings.CutSuffix(name, ".json")
		if !record {
			var rest string
			key, rest, _ = strings.Cut(strings.TrimPrefix(name, "."), ".")
			if (!strings.HasSuffix(rest, ".tmp") && name != CheckpointImportMarker(key) && name != retirementMarker(key)) || ValidateCheckpointKey(key) != nil {
				continue
			}
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		group := groups[key]
		if group == nil {
			group = &checkpointFiles{key: key}
			groups[key] = group
		}
		if record {
			group.record = info
			group.modified = info.ModTime()
		} else {
			if name == retirementMarker(key) {
				group.retired = info
			}
			group.temps = append(group.temps, info)
			if group.record == nil && info.ModTime().After(group.modified) {
				group.modified = info.ModTime()
			}
		}
		group.size += info.Size()
	}
	return groups, nil
}

// A crash can leave a lock with no record. Completion cutoffs can also
// outlive every key they matched. Both use the same lease as their writer.
func expireCheckpointMetadata(dir, key string, entry os.DirEntry) {
	info, err := entry.Info()
	if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) <= CheckpointTTL {
		return
	}
	release, err := acquireCheckpoint(dir, key, true)
	if err != nil {
		return
	}
	defer release() // Unlock removes a stale lock.
	if entry.Name() == CheckpointFinishMarker(key) {
		path := filepath.Join(dir, entry.Name())
		if current, err := os.Lstat(path); err == nil && os.SameFile(info, current) {
			_ = os.Remove(path)
		}
	}
}

// Recheck the record under the lease. A save between the directory scan and
// acquisition may have replaced an old record or adopted an orphaned output.
func (g *checkpointFiles) acquire(dir string) func() {
	if ValidateCheckpointKey(g.key) != nil {
		// Legacy unkeyed JSON files have no live writer or output namespace.
		return func() {}
	}
	release, err := acquireCheckpoint(dir, g.key, true)
	if err != nil {
		return nil
	}
	// A concurrent sweep may have created a grace marker and removed
	// the record between ReadDir and the record's stat. A stale orphan
	// inventory must not bypass that new grace period.
	if g.currentRecord(dir) {
		if g.record != nil {
			return release
		}
		current, err := os.Lstat(filepath.Join(dir, retirementMarker(g.key)))
		if errors.Is(err, os.ErrNotExist) || err == nil && g.retired != nil && os.SameFile(g.retired, current) {
			return release
		}
	}
	release()
	return nil
}

func unchangedCheckpointFile(dir string, saved os.FileInfo) bool {
	info, err := os.Lstat(filepath.Join(dir, saved.Name()))
	return err == nil && info.ModTime().Equal(saved.ModTime()) &&
		info.Size() == saved.Size() && os.SameFile(info, saved)
}

func (g *checkpointFiles) currentRecord(dir string) bool {
	if g.record != nil {
		return unchangedCheckpointFile(dir, g.record)
	}
	_, err := os.Lstat(filepath.Join(dir, g.key+".json"))
	return errors.Is(err, os.ErrNotExist)
}

func retirementMarker(key string) string { return "." + key + ".retired" }

// A v7 reader may resume an old record without updating any timestamps.
// Leave its payloads in place for a full grace period after eviction. A
// separate empty file avoids touching payload mtimes shared by hard links.
func (g *checkpointFiles) retireOutputs(dir string) (bool, error) {
	if g.record == nil || !slices.ContainsFunc(g.temps, func(tmp os.FileInfo) bool {
		return !strings.HasPrefix(tmp.Name(), ".")
	}) || checkpointOwner(filepath.Join(dir, g.record.Name()), g.key).pr != "" {
		return false, nil
	}
	path := filepath.Join(dir, retirementMarker(g.key))
	if g.retired != nil && unchangedCheckpointFile(dir, g.retired) {
		if err := os.Remove(path); err != nil {
			return false, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return false, err
	}
	return true, f.Close()
}

func (g *checkpointFiles) remove(dir string) error {
	// A v7 writer can publish a replacement without acquiring our lock,
	// e.g. while the eviction pass is counting the other groups.
	if !g.currentRecord(dir) {
		return ErrCheckpointBusy
	}
	deferOutputs, err := g.retireOutputs(dir)
	if err != nil {
		return err
	}
	if deferOutputs && !g.currentRecord(dir) {
		return ErrCheckpointBusy
	}
	var errs []error
	if g.record != nil {
		if err := os.Remove(filepath.Join(dir, g.record.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	absent := checkpointFiles{key: g.key}
	for _, tmp := range g.temps {
		if deferOutputs && (!strings.HasPrefix(tmp.Name(), ".") || tmp.Name() == retirementMarker(g.key)) {
			continue
		}
		if !absent.currentRecord(dir) {
			return ErrCheckpointBusy
		}
		if !unchangedCheckpointFile(dir, tmp) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, tmp.Name())); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// DeleteCheckpointFiles requires the caller to hold this key's lease. Use
// filenames only, even for legacy, absent or unreadable checkpoint records.
func DeleteCheckpointFiles(dir, key string) error {
	if err := ValidateCheckpointKey(key); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(dir, key+".json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		name := entry.Name()
		temp := strings.HasPrefix(strings.TrimPrefix(name, "."), key+".") && strings.HasSuffix(name, ".tmp")
		if !entry.IsDir() && (name == CheckpointImportMarker(key) || name == retirementMarker(key) || temp) {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func checkpointTempInGrace(tmp os.FileInfo, now time.Time) bool {
	age := orphanOutputTmpAge
	if strings.HasPrefix(tmp.Name(), ".") && !strings.HasSuffix(tmp.Name(), ".retired") {
		age = orphanCheckpointTmpAge
	}
	return !tmp.ModTime().Before(now.Add(-age))
}

// A running v7 writer does not take a lease. Protect recently written old
// records, atomic writes and outputs, including a result saved before the
// first JSON. PR metadata identifies lease-aware writers.
func (g *checkpointFiles) legacyWriterPossible(dir string, now time.Time) bool {
	if g.record != nil && checkpointOwner(filepath.Join(dir, g.record.Name()), g.key).pr != "" {
		return false
	}
	if g.record != nil && !g.record.ModTime().Before(now.Add(-orphanOutputTmpAge)) {
		return true
	}
	for _, tmp := range g.temps {
		if tmp.Name() != CheckpointImportMarker(g.key) && checkpointTempInGrace(tmp, now) {
			return true
		}
	}
	return false
}

func cleanupCheckpoints(dir string, now time.Time, limit int64) {
	groups, err := checkpointInventory(dir)
	if err != nil {
		return
	}
	var total int64
	for _, group := range groups {
		// These bytes were already selected for eviction. Do not evict
		// additional live groups while waiting to recheck their ownership.
		if group.record == nil && group.retired != nil && checkpointTempInGrace(group.retired, now) {
			delete(groups, group.key)
			continue
		}
		expired := group.record != nil && group.modified.Before(now.Add(-CheckpointTTL))
		needSweep := false
		for _, tmp := range group.temps {
			if !checkpointTempInGrace(tmp, now) {
				needSweep = true
				break
			}
		}
		if expired || needSweep {
			if release := group.acquire(dir); release != nil {
				if expired && !group.legacyWriterPossible(dir, now) {
					err := group.remove(dir)
					release()
					if err == nil {
						delete(groups, group.key)
						continue
					}
				} else {
					group.pruneOrphans(dir, now)
					release()
				}
			}
		}
		total += group.size
	}
	if total <= limit {
		return
	}
	evictCheckpoints(dir, groups, now, limit)
}

func evictCheckpoints(dir string, groups map[string]*checkpointFiles, now time.Time, limit int64) {
	var total int64
	var retained []*checkpointFiles
	for _, group := range groups {
		total += group.size
		if group.size > 0 {
			retained = append(retained, group)
		}
	}
	if total <= limit {
		return
	}
	// Per-key leases alone allow two processes to choose different
	// victims against the same excess. Only one capacity sweep is needed.
	unlock, err := lockCheckpointFile(filepath.Join(dir, checkpointEvictionLock))
	if err != nil {
		return
	}
	defer unlock()
	sort.Slice(retained, func(i, j int) bool {
		a, b := retained[i], retained[j]
		if a.modified.Equal(b.modified) {
			return a.key < b.key
		}
		return a.modified.Before(b.modified)
	})
	for _, group := range retained {
		if total <= limit {
			break
		}
		if release := group.acquire(dir); release != nil {
			if group.legacyWriterPossible(dir, now) {
				release()
				continue
			}
			// The concurrent PR sweep may already have removed a newer
			// record. Confirm enough bytes still exist before evicting
			// anything, even the first and oldest candidate.
			if !checkpointLimitExceeded(dir, retained, limit) {
				release()
				break
			}
			err := group.remove(dir)
			release()
			if err == nil {
				total -= group.size
			}
		}
	}
}

// Only count bytes confirmed on disk, up to the original snapshot sizes.
// Stop as soon as the limit is exceeded. Newer groups are least likely to
// have been removed by our own previous LRU passes.
func checkpointLimitExceeded(dir string, groups []*checkpointFiles, limit int64) bool {
	count := func(file os.FileInfo) {
		current, err := os.Lstat(filepath.Join(dir, file.Name()))
		if err == nil && current.Mode().IsRegular() {
			limit -= min(file.Size(), current.Size())
		}
	}
	for i := len(groups) - 1; i >= 0; i-- {
		group := groups[i]
		if group.record != nil {
			count(group.record)
		}
		for _, tmp := range group.temps {
			count(tmp)
		}
		if limit < 0 {
			return true
		}
	}
	return false
}

// Do not use .tmp: an older client would discard the marker after an hour.
// Reclaim it with the source, or as an orphan if an older client deletes it.
func CheckpointImportMarker(key string) string { return "." + key + ".imported" }

// Cutoffs cover one PR revision or all legacy renderings of one stable
// input key. They expire with the records they invalidate.
func CheckpointFinishMarker(key string) string { return "." + key + ".finished" }

// A saved result can predate the latest checkpoint that still refers to it.
// Keep the orphan grace periods for older writers without leases.
func (g *checkpointFiles) pruneOrphans(dir string, now time.Time) {
	var record struct {
		Outputs map[string]struct {
			CopyID string `json:"copy_id"`
		} `json:"outputs"`
	}
	read := false
	var readErr error
	var copied map[string]bool
	for _, tmp := range g.temps {
		name := tmp.Name()
		if g.record != nil && name == CheckpointImportMarker(g.key) {
			continue
		}
		if checkpointTempInGrace(tmp, now) {
			continue
		}
		if !strings.HasPrefix(name, ".") {
			if !read && g.record != nil {
				read = true
				var data []byte
				data, readErr = os.ReadFile(filepath.Join(dir, g.record.Name()))
				if readErr == nil {
					readErr = json.Unmarshal(data, &record)
					// A fallback copy has a private ID distinct from the
					// read_result handle in the original conversation.
					for _, src := range record.Outputs {
						if src.CopyID != "" {
							if copied == nil {
								copied = make(map[string]bool)
							}
							copied[src.CopyID] = true
						}
					}
				}
			}
			id := strings.TrimSuffix(strings.TrimPrefix(name, g.key+"."), ".tmp")
			if _, ok := record.Outputs[id]; ok || copied[id] || readErr != nil {
				continue
			}
		}
		if !g.currentRecord(dir) {
			return
		}
		if unchangedCheckpointFile(dir, tmp) && os.Remove(filepath.Join(dir, name)) == nil {
			g.size -= tmp.Size()
		}
	}
}

// Only inspect the small leading identity fields. Older JSON without a PR
// identity is eligible for TTL/size eviction, never guessed from its contents.
type checkpointIdentity struct {
	pr, head string
	updated  time.Time
}

func checkpointOwner(path, key string) checkpointIdentity {
	f, err := os.Open(path)
	if err != nil {
		return checkpointIdentity{}
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 4096))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return checkpointIdentity{}
	}
	var owner checkpointIdentity
	var savedKey string
	for dec.More() {
		field, err := dec.Token()
		if err != nil {
			break
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			break
		}
		switch field {
		case "pr":
			_ = json.Unmarshal(value, &owner.pr)
		case "head":
			_ = json.Unmarshal(value, &owner.head)
		case "updated_at":
			_ = json.Unmarshal(value, &owner.updated)
		case "key":
			_ = json.Unmarshal(value, &savedKey)
		}
		if owner.pr != "" && owner.head != "" && !owner.updated.IsZero() && savedKey == key {
			return owner
		}
	}
	return checkpointIdentity{}
}

// PruneCheckpoints removes whole inactive records matched by an engine event.
func PruneCheckpoints(dir string, remove func(pr, head string, modified time.Time) bool) error {
	groups, err := checkpointInventory(dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, group := range groups {
		if group.record == nil || ValidateCheckpointKey(group.key) != nil {
			continue
		}
		path := filepath.Join(dir, group.record.Name())
		owner := checkpointOwner(path, group.key)
		if owner.pr == "" || !remove(owner.pr, owner.head, owner.updated) {
			continue
		}
		if release := group.acquire(dir); release != nil {
			// Coarse mtimes cannot distinguish a newer save within the same tick.
			if checkpointOwner(path, group.key) == owner {
				errs = append(errs, group.remove(dir))
			}
			release()
		}
	}
	return errors.Join(errs...)
}
