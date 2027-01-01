package source

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Each slot has a permanent lock file outside its checkout. A process crash
// releases the OS lock. Never unlink a lock file while another process may
// still hold its descriptor. Keep this root separate from legacy PID pruning.
const poolSlots = 16
const poolBudget int64 = 5 << 30
const poolTTL = 24 * time.Hour

type poolSlot struct {
	Admin string
	Repo  string
	Slot  int
	SHA   string
	PR    int
	Used  time.Time
	Bytes int64
}

func (s poolSlot) path(root string) string {
	hash := sha256.Sum256([]byte(s.Repo))
	return filepath.Join(root, fmt.Sprintf("%x-%02d", hash[:8], s.Slot))
}

func poolRoot() (string, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return "", err
	}
	root := filepath.Join(cache, "checkout-pool")
	return root, ensurePrivateDir(root)
}

func poolInfo(root, path string) (s poolSlot, ok bool) {
	data, err := os.ReadFile(path + ".json")
	if err != nil || json.Unmarshal(data, &s) != nil || !filepath.IsAbs(s.Repo) || s.Slot < 0 || s.Slot >= poolSlots || s.path(root) != path {
		return poolSlot{}, false
	}
	return s, true
}

func (s poolSlot) save(path string) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "pool-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(b)
	if err = f.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	return state.RenameFile(f.Name(), path+".json")
}

// Validate both directions of the linked-worktree registration before
// changing HEAD or asking Git to remove a checkout.
func registeredSlot(ctx context.Context, repo, path string) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.IsDir() || canonicalLockKey(path) != filepath.Join(canonicalLockKey(filepath.Dir(path)), filepath.Base(path)) {
		return false
	}
	marker := filepath.Join(path, ".git")
	st, err = os.Lstat(marker)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(marker)
	if err != nil || !strings.HasPrefix(string(data), "gitdir: ") {
		return false
	}
	admin := strings.TrimSpace(strings.TrimPrefix(string(data), "gitdir: "))
	common, err := gitRun(ctx, repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !filepath.IsAbs(admin) || filepath.Dir(canonicalLockKey(admin)) != filepath.Join(canonicalLockKey(strings.TrimSpace(common)), "worktrees") {
		return false
	}
	back, err := os.ReadFile(filepath.Join(admin, "gitdir"))
	return err == nil && canonicalLockKey(strings.TrimSpace(string(back))) == canonicalLockKey(marker)
}

func cleanSlot(ctx context.Context, path, sha string) bool {
	out, err := gitRun(ctx, path, "-c", "core.longpaths=true", "-c", "core.fsmonitor=false", "status", "--porcelain=v2", "--branch", "--ignored", "--untracked-files=all", "--ignore-submodules=none")
	if err != nil {
		return false
	}
	return strings.TrimSpace(out) == "# branch.oid "+sha+"\n# branch.head (detached)"
}

// Only remove an orphan if its Git marker still matches the registration
// captured under the lease. A foreign directory is never recursively deleted.
func slotAdmin(path string) string {
	marker := filepath.Join(path, ".git")
	st, err := os.Lstat(marker)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		return ""
	}
	admin, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
	if !ok || !filepath.IsAbs(admin) {
		return ""
	}
	return filepath.Clean(admin)
}
func discardSlot(ctx context.Context, repo, path string) (removed bool) {
	defer func() {
		if removed {
			_ = os.Remove(path + ".json")
		} else {
			logf("warning: could not reclaim checkout %s, will retry", filepath.Base(path))
		}
	}()
	if registeredSlot(ctx, repo, path) {
		_, err := gitRun(ctx, repo, "-c", "core.longpaths=true", "worktree", "remove", "--force", path)
		return err == nil
	}
	root := filepath.Dir(path)
	s, known := poolInfo(root, path)
	st, err := os.Lstat(path)
	if !known || s.Repo != repo || err != nil || !st.IsDir() || canonicalLockKey(path) != filepath.Join(canonicalLockKey(root), filepath.Base(path)) {
		return false
	}
	if s.Bytes == 0 && os.Remove(path) == nil {
		return true
	}
	if _, err = os.Stat(repo); !os.IsNotExist(err) || s.Admin == "" || slotAdmin(path) != s.Admin {
		return false
	}
	return os.RemoveAll(path) == nil
}

func poolSize(path string) int64 {
	var size int64
	err := filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
		if size > poolBudget {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return poolBudget + 1
	}
	return size
}

func leaseWorktree(ctx context.Context, dir, sha string, pr int) (string, func(), bool, error) {
	sha = strings.ToLower(sha)
	if (len(sha) != 40 && len(sha) != 64) || !isLowerHex(sha) {
		return "", nil, false, errors.New("worktree requires a full commit ID")
	}
	root, err := poolRoot()
	if err != nil {
		return "", nil, false, err
	}
	repo := canonicalLockKey(dir)
	for {
		if err := ctx.Err(); err != nil {
			return "", nil, false, err
		}
		candidates := make([]poolSlot, 0, poolSlots)
		for i := 0; i < poolSlots; i++ {
			s := poolSlot{Repo: repo, Slot: i}
			if old, ok := poolInfo(root, s.path(root)); ok {
				s = old
			}
			candidates = append(candidates, s)
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if (a.SHA == sha) != (b.SHA == sha) {
				return a.SHA == sha
			}
			if pr > 0 && (a.PR == pr) != (b.PR == pr) {
				return a.PR == pr
			}
			return a.Used.After(b.Used)
		})
		busy := false
		for _, s := range candidates {
			path := s.path(root)
			lock := flock.New(path + ".lock")
			ok, err := lock.TryLock()
			if err != nil {
				return "", nil, false, err
			}
			if !ok {
				busy = true
				continue
			}
			s = poolSlot{Repo: repo, Slot: s.Slot, PR: pr, SHA: sha}
			reused, err := s.prepare(ctx, root, path)
			if err != nil {
				_ = lock.Unlock()
				if errors.Is(err, errUnsafeSlot) {
					continue
				}
				return "", nil, false, err
			}
			return path, sync.OnceFunc(func() {
				s.Used = time.Now()
				_ = s.save(path)
				_ = lock.Unlock()
				scheduleTrimWorktrees(root)
			}), reused, nil
		}
		if !busy {
			return overflowCheckout(ctx, repo, sha)
		}
		select {
		case <-ctx.Done():
			return "", nil, false, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

var errUnsafeSlot = errors.New("unverified worktree slot")

func (s *poolSlot) prepare(ctx context.Context, root, path string) (bool, error) {
	old, known := poolInfo(root, path)
	if known && old.Repo != s.Repo {
		return false, errUnsafeSlot
	}
	_, statErr := os.Lstat(path)
	exists := statErr == nil
	if exists && !known {
		return false, errUnsafeSlot
	}
	if exists && !registeredSlot(ctx, s.Repo, path) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if old.Bytes != 0 || !discardSlot(ctx, s.Repo, path) {
			return false, errUnsafeSlot
		}
		exists = false
	}
	if statErr != nil && !os.IsNotExist(statErr) {
		return false, statErr
	}
	if exists && (old.Bytes == 0 || !cleanSlot(ctx, path, old.SHA)) {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !discardSlot(ctx, s.Repo, path) {
			return false, errUnsafeSlot
		}
		exists = false
	}
	if exists && old.Bytes > 0 && old.SHA == s.SHA {
		s.Admin = old.Admin
		s.Bytes = old.Bytes
		return true, nil
	}
	if exists {
		s.Admin = old.Admin
	}
	// Mark an interrupted transition so it cannot be mistaken for a valid checkout.
	s.Used = time.Now()
	if err := s.save(path); err != nil {
		return false, err
	}
	unlock, err := lockRepo(ctx, s.Repo)
	if err != nil {
		return false, err
	}
	defer unlock()
	if exists {
		_, err = gitRun(ctx, path, "-c", "core.longpaths=true", "checkout", "--detach", s.SHA, "--")
	} else {
		_, err = gitRun(ctx, s.Repo, "-c", "core.longpaths=true", "worktree", "add", "--detach", path, s.SHA)
	}
	unlock()
	if err == nil && (!registeredSlot(ctx, s.Repo, path) || !cleanSlot(ctx, path, s.SHA)) {
		err = fmt.Errorf("checkout failed verification for %s", s.SHA)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, statErr := os.Lstat(path); os.IsNotExist(statErr) {
			_ = os.Remove(path + ".json")
		} else {
			discardSlot(cleanup, s.Repo, path)
		}
		return false, err
	}
	s.Admin = slotAdmin(path)
	s.Bytes = poolSize(path)
	return exists, s.save(path)
}

type worktreeTrimState struct {
	running bool
	pending bool
	done    chan struct{}
}

var (
	worktreeTrimsMu sync.Mutex
	worktreeTrims   = make(map[string]*worktreeTrimState)
	trimWorktreesFn = trimWorktrees
)

func init() {
	store.RegisterCacheCleanupForTest(waitWorktreeTrims)
}

func scheduleTrimWorktrees(root string) {
	key := canonicalLockKey(root)
	worktreeTrimsMu.Lock()
	st := worktreeTrims[key]
	if st != nil && st.running {
		st.pending = true
		worktreeTrimsMu.Unlock()
		return
	}
	st = &worktreeTrimState{
		running: true,
		done:    make(chan struct{}),
	}
	worktreeTrims[key] = st
	worktreeTrimsMu.Unlock()

	go func() {
		finished := false
		defer func() {
			if finished {
				return
			}
			worktreeTrimsMu.Lock()
			st.running = false
			if worktreeTrims[key] == st {
				delete(worktreeTrims, key)
			}
			close(st.done)
			worktreeTrimsMu.Unlock()
		}()
		for {
			trimWorktreesFn(root)
			worktreeTrimsMu.Lock()
			if !st.pending {
				st.running = false
				if worktreeTrims[key] == st {
					delete(worktreeTrims, key)
				}
				close(st.done)
				finished = true
				worktreeTrimsMu.Unlock()
				return
			}
			st.pending = false
			worktreeTrimsMu.Unlock()
		}
	}()
}

// WaitWorktreeTrims waits for any active background worktree trim sweeps to finish.
func WaitWorktreeTrims() {
	waitWorktreeTrims()
}

func waitWorktreeTrims() {
	for {
		worktreeTrimsMu.Lock()
		var waits []<-chan struct{}
		for _, st := range worktreeTrims {
			waits = append(waits, st.done)
		}
		worktreeTrimsMu.Unlock()
		if len(waits) == 0 {
			return
		}
		for _, ch := range waits {
			<-ch
		}
	}
}

// Sweep idle metadata only. Re-read it under the lease before eviction.
func trimWorktrees(root string) {
	guard := flock.New(filepath.Join(root, "sweep.lock"))
	if ok, _ := guard.TryLock(); !ok {
		return
	}
	defer guard.Unlock()
	entries, _ := os.ReadDir(root)
	var slots []poolSlot
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		if s, ok := poolInfo(root, filepath.Join(root, strings.TrimSuffix(e.Name(), ".json"))); ok {
			slots = append(slots, s)
		}
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Used.After(slots[j].Used) })
	kept := map[string]bool{}
	var size int64
	ctx, cancel := context.WithTimeout(context.Background(), cleanupLockTimeout)
	defer cancel()
	for _, s := range slots {
		if ctx.Err() != nil {
			return
		}
		path := s.path(root)
		lock := flock.New(path + ".lock")
		if ok, _ := lock.TryLock(); !ok {
			continue
		}
		if cur, ok := poolInfo(root, path); ok && cur.Used.Equal(s.Used) {
			if kept[s.Repo] || len(kept) >= 16 || s.Bytes > poolBudget-size || time.Since(s.Used) > poolTTL {
				if _, err := os.Lstat(path); os.IsNotExist(err) {
					_ = os.Remove(path + ".json")
				} else {
					if !discardSlot(ctx, s.Repo, path) {
						size += s.Bytes
						kept[s.Repo] = true
					}
				}
			} else {
				kept[s.Repo] = true
				size += s.Bytes
			}
		}
		_ = lock.Unlock()
	}
}

// A runtime recovery is scoped to a review. Never hold one slot while
// waiting for another slot for the same review.
type reviewCheckout struct {
	mu             sync.Mutex
	dir, sha, path string
	pr             int
	release        func()
	closed         bool
}

func (r *reviewCheckout) get(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return "", context.Canceled
	}
	if r.path == "" {
		var err error
		r.path, r.release, _, err = leaseWorktree(ctx, r.dir, r.sha, r.pr)
		if err != nil {
			return "", err
		}
	}
	return r.path, nil
}

func (r *reviewCheckout) close() {
	r.mu.Lock()
	r.closed = true
	release := r.release
	r.release = nil
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

// If every slot is quarantined, use the PID-aware one-shot cleanup path.
// Do not bypass the concurrency limit when slots are actively leased.
func overflowCheckout(ctx context.Context, repo, sha string) (string, func(), bool, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return "", nil, false, err
	}
	root := filepath.Join(cache, "worktrees")
	if err := ensurePrivateDir(root); err != nil {
		return "", nil, false, err
	}
	var tag [6]byte
	if _, err := rand.Read(tag[:]); err != nil {
		return "", nil, false, err
	}
	path := filepath.Join(root, formatWorktreeDirName(os.Getpid(), 1, fmt.Sprintf("%x", tag)))
	if err := os.Mkdir(path, 0700); err != nil {
		return "", nil, false, err
	}
	cleanup := sync.OnceFunc(func() {
		clean, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// A scanner can hold a file briefly on Windows. Recheck ownership
		// on every attempt, and never remove a nonempty unverified directory.
		for attempt := 0; attempt < 3 && registeredSlot(clean, repo, path); attempt++ {
			if _, e := gitRun(clean, repo, "-c", "core.longpaths=true", "worktree", "remove", "--force", path); e == nil {
				return
			}
			if attempt < 2 {
				select {
				case <-clean.Done():
				case <-time.After(time.Duration(attempt+1) * 150 * time.Millisecond):
				}
			}
		}
		if e := os.Remove(path); e != nil && !os.IsNotExist(e) {
			logf("warning: leaving temporary checkout for stale worktree cleanup: %v", e)
		}
	})
	unlock, err := lockRepo(ctx, repo)
	if err != nil {
		cleanup()
		return "", nil, false, err
	}
	_, err = gitRun(ctx, repo, "-c", "core.longpaths=true", "worktree", "add", "--detach", path, sha)
	unlock()
	if err == nil && (!registeredSlot(ctx, repo, path) || !cleanSlot(ctx, path, sha)) {
		err = errUnsafeSlot
	}
	if err != nil {
		cleanup()
		return "", nil, false, err
	}
	return path, cleanup, false, nil
}
