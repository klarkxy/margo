package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

const (
	CheckpointTTL          = 48 * time.Hour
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
		if strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".lock") {
			key := strings.TrimSuffix(name[1:], ".lock")
			// A crash may leave a lock file with no associated checkpoint.
			if ValidateCheckpointKey(key) == nil {
				if info, err := entry.Info(); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > CheckpointTTL {
					if release, err := acquireCheckpoint(dir, key, true); err == nil {
						release()
					}
				}
			}
			continue
		}
		key, record := strings.CutSuffix(name, ".json")
		if !record {
			var rest string
			key, rest, _ = strings.Cut(strings.TrimPrefix(name, "."), ".")
			if !strings.HasSuffix(rest, ".tmp") || ValidateCheckpointKey(key) != nil {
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
			group.temps = append(group.temps, info)
			if group.record == nil && info.ModTime().After(group.modified) {
				group.modified = info.ModTime()
			}
		}
		group.size += info.Size()
	}
	return groups, nil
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
	info, err := os.Lstat(filepath.Join(dir, g.key+".json"))
	if (g.record == nil && errors.Is(err, os.ErrNotExist)) ||
		(g.record != nil && err == nil && info.ModTime().Equal(g.record.ModTime()) &&
			info.Size() == g.record.Size() && os.SameFile(info, g.record)) {
		return release
	}
	release()
	return nil
}

func (g *checkpointFiles) remove(dir string) error {
	var errs []error
	if g.record != nil {
		if err := os.Remove(filepath.Join(dir, g.record.Name())); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, tmp := range g.temps {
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
		if !entry.IsDir() && strings.HasPrefix(strings.TrimPrefix(name, "."), key+".") && strings.HasSuffix(name, ".tmp") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func cleanupCheckpoints(dir string, now time.Time, limit int64) {
	groups, err := checkpointInventory(dir)
	if err != nil {
		return
	}
	var total int64
	var retained []*checkpointFiles
	for _, group := range groups {
		expired := group.record != nil && group.modified.Before(now.Add(-CheckpointTTL))
		needSweep := false
		for _, tmp := range group.temps {
			if tmp.ModTime().Before(now.Add(-orphanOutputTmpAge)) ||
				strings.HasPrefix(tmp.Name(), ".") && tmp.ModTime().Before(now.Add(-orphanCheckpointTmpAge)) {
				needSweep = true
				break
			}
		}
		if expired || needSweep {
			if release := group.acquire(dir); release != nil {
				if expired {
					err := group.remove(dir)
					release()
					if err == nil {
						continue
					}
				} else {
					group.pruneOrphans(dir, now)
					release()
				}
			}
		}
		total += group.size
		if group.size > 0 {
			retained = append(retained, group)
		}
	}
	if total <= limit {
		return
	}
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
			if group.remove(dir) == nil {
				total -= group.size
			}
			release()
		}
	}
}

// A saved result can predate the latest checkpoint that still refers to it.
// Keep the orphan grace periods for older writers without leases.
func (g *checkpointFiles) pruneOrphans(dir string, now time.Time) {
	var record struct {
		Outputs map[string]struct{} `json:"outputs"`
	}
	read := false
	var readErr error
	for _, tmp := range g.temps {
		name := tmp.Name()
		if strings.HasPrefix(name, ".") {
			if !tmp.ModTime().Before(now.Add(-orphanCheckpointTmpAge)) {
				continue
			}
		} else {
			if !tmp.ModTime().Before(now.Add(-orphanOutputTmpAge)) {
				continue
			}
			if !read && g.record != nil {
				read = true
				var data []byte
				data, readErr = os.ReadFile(filepath.Join(dir, g.record.Name()))
				if readErr == nil {
					readErr = json.Unmarshal(data, &record)
				}
			}
			id := strings.TrimSuffix(strings.TrimPrefix(name, g.key+"."), ".tmp")
			if _, ok := record.Outputs[id]; ok || readErr != nil {
				continue
			}
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			g.size -= tmp.Size()
		}
	}
}

// Only inspect the small leading identity fields. Older JSON without a PR
// identity is eligible for TTL/size eviction, never guessed from its contents.
func checkpointOwner(path, key string) (pr, head string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 4096))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return "", ""
	}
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
			_ = json.Unmarshal(value, &pr)
		case "head":
			_ = json.Unmarshal(value, &head)
		case "key":
			_ = json.Unmarshal(value, &savedKey)
		}
		if pr != "" && head != "" && savedKey == key {
			return pr, head
		}
	}
	return "", ""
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
		pr, head := checkpointOwner(filepath.Join(dir, group.record.Name()), group.key)
		if pr == "" || !remove(pr, head, group.modified) {
			continue
		}
		if release := group.acquire(dir); release != nil {
			errs = append(errs, group.remove(dir))
			release()
		}
	}
	return errors.Join(errs...)
}
