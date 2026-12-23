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
	InitProject(context.Context, string) error
	Root() string
	IsRemote() bool
}

var newSnapshotClient = func(cfg layerfs.Config) (snapshotClient, error) { return layerfs.New(cfg, "") }

type snapshotEntry struct {
	Branch string    `json:"branch"`
	Synced time.Time `json:"synced_at"`
	Used   time.Time `json:"last_used"`
}

type snapshotCache struct {
	snapshotClient
	dir, project, indexPath string
	sensitive               []string
	entries                 map[string]snapshotEntry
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

func openSnapshotCache(ctx context.Context, input *ReviewInput, cfg layerfs.Config) (snapshotCache, func(), error) {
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
	if err := client.Probe(ctx); err != nil {
		return snapshotCache{}, nil, err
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
	ok, err := writer.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return snapshotCache{}, nil, err
	}
	if !ok {
		return snapshotCache{}, nil, errors.New("snapshot cache busy")
	}
	unlock := func() { _ = writer.Unlock() }
	if err := c.load(); err != nil {
		unlock()
		return snapshotCache{}, nil, err
	}
	initialized, err := c.exists(ctx, "main")
	if err != nil {
		unlock()
		return snapshotCache{}, nil, err
	}
	if !initialized {
		clear(c.entries)
		if err := client.InitProject(ctx, c.project); err != nil && !layerfs.IsCode(err, "Exists") {
			unlock()
			return snapshotCache{}, nil, err
		}
	}
	return c, unlock, nil
}

func syncSnapshot(parent context.Context, input *ReviewInput, opts PROptions) (*layerfs.Snapshot, func(), error) {
	ctx, cancel := context.WithTimeout(parent, opts.LayerFS.SyncDuration())
	defer cancel()
	c, unlock, err := openSnapshotCache(ctx, input, opts.LayerFS)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	base, err := c.syncCommit(ctx, input.Base, "")
	if err != nil {
		return nil, nil, err
	}
	head, err := c.syncCommit(ctx, input.Head, input.Base)
	if err != nil {
		return nil, nil, err
	}
	if err := c.save(); err != nil {
		return nil, nil, err
	}
	// Multiple reviews can read concurrently. An exclusive lease is needed only for GC.
	readers := flock.New(c.indexPath + ".readers")
	if ok, err := readers.TryRLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, errors.New("snapshot reader lease busy")
	}
	release := func() {
		_ = readers.Unlock()
		if len(c.entries) > snapshotLimit {
			go c.collect(opts.LayerFS.SyncDuration())
		}
	}
	return &layerfs.Snapshot{Client: c.snapshotClient, Project: c.project, Base: base, Head: head, GitDir: c.dir, BaseSHA: input.Base, HeadSHA: input.Head, Root: c.Root(), Backend: opts.FSBackend}, release, nil
}

func syncWorktreeSnapshot(parent context.Context, input *ReviewInput, head string, hasHead bool, opts Options) (*layerfs.Snapshot, func(), error) {
	ctx, cancel := context.WithTimeout(parent, opts.LayerFS.SyncDuration())
	defer cancel()
	c, unlock, err := openSnapshotCache(ctx, input, opts.LayerFS)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()

	baseBranch := "main"
	fromBranch := "main"
	if hasHead {
		if input.Base != "" && input.Base != emptyTree {
			baseBranch, err = c.syncCommit(ctx, input.Base, "")
			if err != nil {
				return nil, nil, err
			}
			if input.Base != head {
				fromBranch, err = c.syncCommit(ctx, head, input.Base)
				if err != nil {
					return nil, nil, err
				}
			} else {
				fromBranch = baseBranch
			}
		} else {
			fromBranch, err = c.syncCommit(ctx, head, "")
			if err != nil {
				return nil, nil, err
			}
		}
		if err := c.save(); err != nil {
			return nil, nil, err
		}
	}

	wtBranch := "wt_" + rand.Text()
	if err := c.Call(ctx, nil, nil, "branch", "fork", c.project, wtBranch, fromBranch); err != nil {
		return nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = c.Call(rmCtx, nil, nil, "branch", "remove", c.project, wtBranch)
			rmCancel()
		}
	}()

	if err := c.applyWorktreeDelta(ctx, wtBranch, head, hasHead); err != nil {
		return nil, nil, err
	}

	readers := flock.New(c.indexPath + ".readers")
	if ok, err := readers.TryRLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, errors.New("snapshot reader lease busy")
	}
	committed = true

	var once sync.Once
	release := func() {
		once.Do(func() {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = c.Call(rmCtx, nil, nil, "branch", "remove", c.project, wtBranch)
			rmCancel()
			_ = readers.Unlock()
			if len(c.entries) > snapshotLimit {
				go c.collect(opts.LayerFS.SyncDuration())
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
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &c.entries); err != nil {
		return err
	}
	if c.entries == nil {
		return errors.New("invalid snapshot index")
	}
	for sha, e := range c.entries {
		if len(sha) < 16 || e.Branch != "c_"+sha[:16] {
			return errors.New("invalid snapshot branch")
		}
	}
	return nil
}

func (c *snapshotCache) save() error {
	data, err := json.Marshal(c.entries)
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
	staging := "tmp_" + rand.Text()
	if err := c.Call(ctx, nil, nil, "branch", "fork", c.project, staging, from); err != nil {
		return err
	}
	defer c.Call(ctx, nil, nil, "branch", "remove", c.project, staging)
	if err := c.importTree(ctx, ancestor, sha, staging); err != nil {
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

const snapshotLimit = 64

func (c snapshotCache) collect(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	writer := flock.New(c.indexPath + ".lock")
	if ok, err := writer.TryLock(); err != nil || !ok {
		return
	}
	defer writer.Unlock()
	readers := flock.New(c.indexPath + ".readers")
	if ok, err := readers.TryLock(); err != nil || !ok {
		return
	}
	defer readers.Unlock()
	if c.load() != nil || len(c.entries) <= snapshotLimit {
		return
	}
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
	}
	if len(c.entries) < len(keys) {
		_ = c.save()
		_ = c.Call(ctx, nil, nil, "store", "compact", "margo")
	}
}
