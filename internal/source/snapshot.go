package source

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

type snapshotClient interface {
	layerfs.Caller
	Probe(context.Context) error
	ProbeStrict(context.Context) error
	InitProject(context.Context, string) error
	Root() string
	IsRemote() bool
}

var nonStrictLockTimeout = 5 * time.Second

var newSnapshotClient = func(cfg layerfs.Config) (snapshotClient, error) { return layerfs.New(cfg, "") }

type snapshotEntry struct {
	Branch string    `json:"branch"`
	Synced time.Time `json:"synced_at"`
	Used   time.Time `json:"last_used"`
}

type snapshotIndex struct {
	Entries        map[string]snapshotEntry `json:"entries"`
	Ephemeral      map[string]time.Time     `json:"ephemeral,omitempty"`
	PendingCompact int                      `json:"pending_compact,omitempty"`
}

type snapshotCache struct {
	preferGitForAssets bool
	snapshotClient
	dir, project, indexPath string
	sensitive               []string
	entries                 map[string]snapshotEntry
	ephemeral               map[string]time.Time
	pendingCompact          int
}

// Resolve the nearest existing parent before the probe can create cache files.
func checkSnapshotCache(repo, cache string) error {
	for {
		if _, err := os.Lstat(cache); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(cache)
		if parent == cache {
			return errors.New("invalid cache path")
		}
		cache = parent
	}
	rel, err := filepath.Rel(canonicalLockKey(repo), canonicalLockKey(cache))
	if err == nil && (rel == "." || filepath.IsLocal(rel)) {
		return errors.New("LayerFS cache inside reviewed repository")
	}
	return nil
}

func wrapSnapshotOpError(parent, syncCtx context.Context, op string, syncTimeout, elapsed time.Duration, err error) error {
	if err == nil {
		return nil
	}
	var opErr *layerfs.OpError
	if errors.As(err, &opErr) {
		if opErr.Source == layerfs.TimeoutCaller && syncCtx.Err() != nil && parent.Err() == nil {
			opName := opErr.Op
			if opName == "" || opName == "call" {
				opName = op
			}
			upgraded := &layerfs.OpError{
				Op:      opName,
				Source:  layerfs.TimeoutSync,
				Limit:   syncTimeout,
				Elapsed: elapsed,
				Err:     syncCtx.Err(),
			}
			if op != "" && op != opName {
				return fmt.Errorf("layerfs %s: %w", op, upgraded)
			}
			return upgraded
		}
		if op == "" || opErr.Op == op {
			return err
		}
		return fmt.Errorf("layerfs %s: %w", op, err)
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		if parent.Err() != nil {
			var src layerfs.TimeoutSource
			if errors.Is(parent.Err(), context.DeadlineExceeded) {
				src = layerfs.TimeoutCaller
			}
			return &layerfs.OpError{Op: op, Source: src, Elapsed: elapsed, Err: parent.Err()}
		}
		if syncCtx.Err() != nil {
			return &layerfs.OpError{Op: op, Source: layerfs.TimeoutSync, Limit: syncTimeout, Elapsed: elapsed, Err: syncCtx.Err()}
		}
		return &layerfs.OpError{Op: op, Elapsed: elapsed, Err: err}
	}
	if op == "" {
		return err
	}
	return fmt.Errorf("layerfs %s: %w", op, err)
}

func openSnapshotCache(parent, ctx context.Context, input *ReviewInput, cfg layerfs.Config, strict bool, syncTimeout time.Duration) (snapshotCache, func(), error) {
	client, err := newSnapshotClient(cfg)
	if err != nil {
		return snapshotCache{}, nil, err
	}
	cache, err := store.CacheDir()
	if err != nil {
		return snapshotCache{}, nil, err
	}
	if err := checkSnapshotCache(input.MainDir, cache); err != nil {
		return snapshotCache{}, nil, err
	}
	if !client.IsRemote() {
		if root := client.Root(); filepath.IsAbs(root) {
			if err := checkSnapshotCache(input.MainDir, root); err != nil {
				return snapshotCache{}, nil, err
			}
			if err := ensurePrivateDir(root); err != nil {
				return snapshotCache{}, nil, err
			}
		}
	}
	probeStart := time.Now()
	if strict {
		err = client.ProbeStrict(ctx)
	} else {
		err = client.Probe(ctx)
	}
	if err != nil {
		return snapshotCache{}, nil, wrapSnapshotOpError(parent, ctx, "probe", syncTimeout, time.Since(probeStart), err)
	}
	indexDir := filepath.Join(cache, "layerfs-index")
	if err := ensurePrivateDir(indexDir); err != nil {
		return snapshotCache{}, nil, err
	}
	// A rename can make an otherwise ordinary path sensitive for one review.
	// Never derive that review's tree from a less restrictive projection.
	sensitive := input.SensitivePaths()
	key := sha256.Sum256([]byte(canonicalLockKey(input.MainDir) + "\x00" + client.Root() + "\x00" + cfg.WSLDistro + "\x00" + strings.Join(sensitive, "\x00")))
	slug := fmt.Sprintf("repo_%x", key[:16])
	c := snapshotCache{snapshotClient: client, dir: input.MainDir, project: "margo/" + slug, indexPath: filepath.Join(indexDir, slug+".json"), sensitive: sensitive}
	writer := flock.New(c.indexPath + ".lock")
	lockCtx := ctx
	var lockCancel context.CancelFunc
	var lockLimit time.Duration
	if !strict {
		lockLimit = nonStrictLockTimeout
		lockCtx, lockCancel = context.WithTimeout(ctx, lockLimit)
	}
	lockStart := time.Now()
	ok, err := writer.TryLockContext(lockCtx, 25*time.Millisecond)
	lockElapsed := time.Since(lockStart)
	lockCtxErr := lockCtx.Err()
	if lockCancel != nil {
		lockCancel()
	}
	if err != nil {
		if !strict && ctx.Err() == nil && errors.Is(lockCtxErr, context.DeadlineExceeded) {
			return snapshotCache{}, nil, &layerfs.OpError{
				Op:      "writer_lock",
				Source:  layerfs.TimeoutLockWait,
				Limit:   lockLimit,
				Elapsed: lockElapsed,
				Err:     lockCtxErr,
			}
		}
		return snapshotCache{}, nil, wrapSnapshotOpError(parent, ctx, "writer_lock", syncTimeout, lockElapsed, err)
	}
	if !ok {
		return snapshotCache{}, nil, errors.New("layerfs writer_lock: snapshot cache busy")
	}
	unlock := func() { _ = writer.Unlock() }
	if err := c.load(); err != nil {
		unlock()
		return snapshotCache{}, nil, fmt.Errorf("layerfs snapshot_load: %w", err)
	}
	initStart := time.Now()
	initialized, err := c.exists(ctx, "main")
	if err != nil {
		unlock()
		return snapshotCache{}, nil, wrapSnapshotOpError(parent, ctx, "project_init", syncTimeout, time.Since(initStart), err)
	}
	if !initialized {
		clear(c.entries)
		clear(c.ephemeral)
		c.pendingCompact = 0
		if err := client.InitProject(ctx, c.project); err != nil && !layerfs.IsCode(err, "Exists") {
			unlock()
			return snapshotCache{}, nil, wrapSnapshotOpError(parent, ctx, "project_init", syncTimeout, time.Since(initStart), err)
		}
	}
	return c, unlock, nil
}

func syncSnapshot(parent context.Context, input *ReviewInput, opts PROptions) (_ *layerfs.Snapshot, _ func(), retErr error) {
	syncTimeout := opts.LayerFS.SyncDuration()
	strict := opts.FSBackend == "layerfs-strict"
	ctx, cancel := context.WithTimeout(parent, syncTimeout)
	defer cancel()
	c, unlock, err := openSnapshotCache(parent, ctx, input, opts.LayerFS, strict, syncTimeout)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	if !strict {
		path := c.backoffPath(opts.LayerFS)
		if cooling(path) {
			return nil, nil, errCooling
		}
		defer func() { recordSyncResult(parent, path, retErr) }()
		c.preferGitForAssets = true
	}
	baseStart := time.Now()
	base, err := c.syncCommit(ctx, input.Base, "")
	if err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "base_sync", syncTimeout, time.Since(baseStart), err)
	}
	headStart := time.Now()
	head, err := c.syncCommit(ctx, input.Head, input.Base)
	if err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "head_sync", syncTimeout, time.Since(headStart), err)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "head_sync", syncTimeout, time.Since(headStart), err)
	}
	if err := c.save(); err != nil {
		return nil, nil, fmt.Errorf("layerfs snapshot_save: %w", err)
	}
	// Multiple reviews can read concurrently. An exclusive lease is needed only for GC.
	readers := flock.New(c.indexPath + ".readers")
	readerStart := time.Now()
	if ok, err := readers.TryRLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "reader_lock", syncTimeout, time.Since(readerStart), err)
	} else if !ok {
		return nil, nil, errors.New("layerfs reader_lock: snapshot reader lease busy")
	}
	shouldCollect := c.needsCollect()
	release := func() {
		_ = readers.Unlock()
		if shouldCollect {
			go c.collect(syncTimeout)
		}
	}
	return &layerfs.Snapshot{Client: c.snapshotClient, Project: c.project, Base: base, Head: head, GitDir: c.dir, BaseSHA: input.Base, HeadSHA: input.Head, Root: c.Root(), Backend: opts.FSBackend}, release, nil
}

// randomBranchName generates a LayerFS v2 HistoryName-compliant branch name
// (1-63 ASCII bytes, lowercase letters, digits, '.', '_', '-', alphanumeric ends).
func randomBranchName(prefix string) string {
	return prefix + strings.ToLower(rand.Text())
}

func syncWorktreeSnapshot(parent context.Context, input *ReviewInput, head string, hasHead bool, opts Options) (*layerfs.Snapshot, func(), error) {
	syncTimeout := opts.LayerFS.SyncDuration()
	strict := opts.FSBackend == "layerfs-strict"
	ctx, cancel := context.WithTimeout(parent, syncTimeout)
	defer cancel()
	c, unlock, err := openSnapshotCache(parent, ctx, input, opts.LayerFS, strict, syncTimeout)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	baseBranch := "main"
	fromBranch := "main"
	if hasHead {
		if input.Base != "" && input.Base != emptyTree {
			baseStart := time.Now()
			baseBranch, err = c.syncCommit(ctx, input.Base, "")
			if err != nil {
				return nil, nil, wrapSnapshotOpError(parent, ctx, "base_sync", syncTimeout, time.Since(baseStart), err)
			}
			if input.Base != head {
				headStart := time.Now()
				fromBranch, err = c.syncCommit(ctx, head, input.Base)
				if err != nil {
					return nil, nil, wrapSnapshotOpError(parent, ctx, "head_sync", syncTimeout, time.Since(headStart), err)
				}
			} else {
				fromBranch = baseBranch
			}
		} else {
			headStart := time.Now()
			fromBranch, err = c.syncCommit(ctx, head, "")
			if err != nil {
				return nil, nil, wrapSnapshotOpError(parent, ctx, "head_sync", syncTimeout, time.Since(headStart), err)
			}
		}
		if err := c.save(); err != nil {
			return nil, nil, fmt.Errorf("layerfs snapshot_save: %w", err)
		}
	}

	wtBranch := randomBranchName("wt_")
	// Record the ephemeral branch before forking so a crash or kill -9 after
	// fork is always visible to collect once no live readers remain.
	c.ephemeral[wtBranch] = time.Now().UTC()
	if err := c.save(); err != nil {
		delete(c.ephemeral, wtBranch)
		return nil, nil, fmt.Errorf("layerfs snapshot_save: %w", err)
	}
	forkStart := time.Now()
	if err := c.Call(ctx, nil, nil, "branch", "fork", c.project, wtBranch, fromBranch); err != nil {
		// Keep c.ephemeral[wtBranch] on failure: a timeout, cancellation, or
		// transport error can occur after the remote store created wtBranch,
		// and collect treats NotFound on branch remove as success.
		return nil, nil, wrapSnapshotOpError(parent, ctx, "worktree_sync", syncTimeout, time.Since(forkStart), err)
	}
	committed := false
	defer func() {
		if !committed {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
			rmErr := c.Call(rmCtx, nil, nil, "branch", "remove", c.project, wtBranch)
			rmCancel()
			if rmErr == nil || layerfs.IsCode(rmErr, "NotFound") || layerfs.IsCode(rmErr, "InvalidInput") {
				delete(c.ephemeral, wtBranch)
				c.pendingCompact++
				_ = c.save()
			}
		}
	}()

	wtStart := time.Now()
	if err := c.applyWorktreeDelta(ctx, wtBranch, head, hasHead); err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "worktree_sync", syncTimeout, time.Since(wtStart), err)
	}

	readers := flock.New(c.indexPath + ".readers")
	readerStart := time.Now()
	if ok, err := readers.TryRLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, nil, wrapSnapshotOpError(parent, ctx, "reader_lock", syncTimeout, time.Since(readerStart), err)
	} else if !ok {
		return nil, nil, errors.New("layerfs reader_lock: snapshot reader lease busy")
	}
	committed = true

	var once sync.Once
	release := func() {
		once.Do(func() {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
			rmErr := c.Call(rmCtx, nil, nil, "branch", "remove", c.project, wtBranch)
			rmCancel()
			removed := rmErr == nil || layerfs.IsCode(rmErr, "NotFound") || layerfs.IsCode(rmErr, "InvalidInput")
			_ = readers.Unlock()
			if c.recordEphemeralRelease(wtBranch, removed) {
				go c.collect(syncTimeout)
			}
		})
	}
	return &layerfs.Snapshot{
		Client:  c.snapshotClient,
		Project: c.project,
		Base:    baseBranch,
		Head:    wtBranch,
		GitDir:  c.dir,
		BaseSHA: input.Base,
		HeadSHA: "",
		Root:    c.Root(),
		Backend: opts.FSBackend,
	}, release, nil
}

func (c *snapshotCache) load() error {
	data, err := os.ReadFile(c.indexPath)
	c.entries = make(map[string]snapshotEntry)
	c.ephemeral = make(map[string]time.Time)
	c.pendingCompact = 0
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		return errors.New("invalid snapshot index")
	}
	_, hasEntries := raw["entries"]
	_, hasEphemeral := raw["ephemeral"]
	_, hasPending := raw["pending_compact"]
	if hasEntries || hasEphemeral || hasPending {
		var idx snapshotIndex
		if err := json.Unmarshal(data, &idx); err != nil {
			return err
		}
		if hasEntries && idx.Entries == nil {
			return errors.New("invalid snapshot index")
		}
		if idx.Entries != nil {
			c.entries = idx.Entries
		}
		if idx.Ephemeral != nil {
			c.ephemeral = idx.Ephemeral
		}
		c.pendingCompact = max(0, idx.PendingCompact)
	} else {
		if err := json.Unmarshal(data, &c.entries); err != nil {
			return err
		}
		if c.entries == nil {
			return errors.New("invalid snapshot index")
		}
	}
	for sha, e := range c.entries {
		if len(sha) < 16 || e.Branch != "c_"+sha[:16] {
			return errors.New("invalid snapshot branch")
		}
	}
	for branch := range c.ephemeral {
		if !strings.HasPrefix(branch, "wt_") {
			return errors.New("invalid ephemeral snapshot branch")
		}
	}
	return nil
}

func (c *snapshotCache) save() error {
	entries := c.entries
	if entries == nil {
		entries = map[string]snapshotEntry{}
	}
	data, err := json.Marshal(snapshotIndex{
		Entries:        entries,
		Ephemeral:      c.ephemeral,
		PendingCompact: c.pendingCompact,
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(c.indexPath), ".index-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), c.indexPath)
}

func (c *snapshotCache) exists(ctx context.Context, name string) (bool, error) {
	err := c.Call(ctx, nil, nil, "branch", "get", c.project, name)
	if layerfs.IsCode(err, "NotFound") {
		return false, nil
	}
	return err == nil, err
}

func (c *snapshotCache) syncCommit(ctx context.Context, sha, ancestor string) (string, error) {
	if len(sha) < 16 {
		return "", errors.New("expected full Git commit ID")
	}
	name := "c_" + sha[:16]
	e := c.entries[sha]
	found, err := c.exists(ctx, name)
	if err != nil {
		return "", err
	}
	if found {
		for other, v := range c.entries {
			if v.Branch == name && other != sha {
				return "", errors.New("snapshot commit prefix collision")
			}
		}
	} else {
		if ancestor == "" && len(c.entries) > 0 {
			history, err := gitRun(ctx, c.dir, "rev-list", "--date-order", sha)
			if err != nil {
				return "", err
			}
			for rev := range strings.Lines(history) {
				rev = strings.TrimSpace(rev)
				entry, ok := c.entries[rev]
				if !ok {
					continue
				}
				live, err := c.exists(ctx, entry.Branch)
				if err != nil {
					return "", err
				}
				if live {
					ancestor = rev
					break
				}
				delete(c.entries, rev)
			}
		}
		if err := c.publish(ctx, ancestor, sha, name); err != nil {
			return "", err
		}
		e.Synced = time.Now()
	}
	e.Branch = name
	e.Used = time.Now()
	if e.Synced.IsZero() {
		e.Synced = e.Used
	}
	c.entries[sha] = e
	return name, nil
}

func (c *snapshotCache) publish(ctx context.Context, ancestor, sha, name string) error {
	from := "main"
	if ancestor != "" {
		from = c.entries[ancestor].Branch
	}
	// Only the final fork exposes a c_* name. A failed batch cannot poison retries.
	staging := randomBranchName("tmp_")
	if err := c.Call(ctx, nil, nil, "branch", "fork", c.project, staging, from); err != nil {
		return err
	}
	defer func() {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = c.Call(rmCtx, nil, nil, "branch", "remove", c.project, staging)
		rmCancel()
	}()
	if err := c.importTree(ctx, ancestor, sha, staging); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := c.Call(ctx, nil, nil, "branch", "fork", c.project, name, staging)
	if layerfs.IsCode(err, "Exists") {
		// A soft-deleted name remains reserved until compact succeeds.
		if compactErr := c.Call(ctx, nil, nil, "store", "compact", "margo"); compactErr != nil {
			return compactErr
		}
		return c.Call(ctx, nil, nil, "branch", "fork", c.project, name, staging)
	}
	return err
}

const (
	snapshotLimit             = 64
	ephemeralCompactThreshold = 8
)

func (c *snapshotCache) needsCollect() bool {
	return len(c.entries) > snapshotLimit || len(c.ephemeral) > 0 || c.pendingCompact >= ephemeralCompactThreshold
}

func (c snapshotCache) recordEphemeralRelease(branch string, removed bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	writer := flock.New(c.indexPath + ".lock")
	ok, err := writer.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil || !ok {
		return len(c.entries) > snapshotLimit || !removed
	}
	defer func() { _ = writer.Unlock() }()
	if c.load() != nil {
		return len(c.entries) > snapshotLimit || !removed
	}
	if removed {
		if _, exists := c.ephemeral[branch]; exists {
			delete(c.ephemeral, branch)
			c.pendingCompact++
			_ = c.save()
		}
	}
	return c.needsCollect()
}

func (c snapshotCache) collect(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	writer := flock.New(c.indexPath + ".lock")
	if ok, err := writer.TryLock(); err != nil || !ok {
		return
	}
	defer func() { _ = writer.Unlock() }()
	readers := flock.New(c.indexPath + ".readers")
	if ok, err := readers.TryLock(); err != nil || !ok {
		return
	}
	defer func() { _ = readers.Unlock() }()
	if c.load() != nil {
		return
	}
	removedEntries := 0
	if len(c.entries) > snapshotLimit {
		var keys []string
		for sha := range c.entries {
			keys = append(keys, sha)
		}
		sort.Slice(keys, func(i, j int) bool { return c.entries[keys[i]].Used.Before(c.entries[keys[j]].Used) })
		for _, sha := range keys[:len(keys)-snapshotLimit] {
			err := c.Call(ctx, nil, nil, "branch", "remove", c.project, c.entries[sha].Branch)
			if err != nil && !layerfs.IsCode(err, "NotFound") {
				break
			}
			delete(c.entries, sha)
			removedEntries++
		}
	}
	// Holding both exclusive .lock and exclusive .readers guarantees zero live
	// reviews are reading any wt_* branch, so every recorded ephemeral branch
	// is an orphan from a crashed process or failed release cleanup.
	removedEphemeral := 0
	if len(c.ephemeral) > 0 {
		var branches []string
		for branch := range c.ephemeral {
			branches = append(branches, branch)
		}
		sort.Strings(branches)
		for _, branch := range branches {
			err := c.Call(ctx, nil, nil, "branch", "remove", c.project, branch)
			if err != nil && !layerfs.IsCode(err, "NotFound") && !layerfs.IsCode(err, "InvalidInput") {
				break
			}
			delete(c.ephemeral, branch)
			removedEphemeral++
		}
	}
	c.pendingCompact += removedEntries + removedEphemeral
	needCompact := removedEntries > 0 || removedEphemeral > 0 || c.pendingCompact >= ephemeralCompactThreshold
	compacted := false
	if needCompact {
		if err := c.Call(ctx, nil, nil, "store", "compact", "margo"); err == nil {
			c.pendingCompact = 0
			compacted = true
		}
	}
	if removedEntries > 0 || removedEphemeral > 0 || compacted {
		_ = c.save()
	}
}
