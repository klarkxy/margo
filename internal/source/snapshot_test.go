package source

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

type fakeSnapshotStore struct {
	trees                            map[string]map[string]string
	root                             string
	remote                           bool
	probeErr                         error
	timeout                          bool
	writes, failAt, compacts, probes int
	strictProbes                     int
	projects                         []string
	onFork                           func(branch, from string) error
}

func fakeSnapshots(t *testing.T) *fakeSnapshotStore {
	t.Helper()
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	f := &fakeSnapshotStore{trees: map[string]map[string]string{}, root: "fake"}
	old := newSnapshotClient
	t.Cleanup(func() { newSnapshotClient = old })
	newSnapshotClient = func(layerfs.Config) (snapshotClient, error) { return f, nil }
	return f
}
func (f *fakeSnapshotStore) Root() string   { return f.root }
func (f *fakeSnapshotStore) IsRemote() bool { return f.remote }
func (f *fakeSnapshotStore) Probe(ctx context.Context) error {
	f.probes++
	if f.timeout {
		<-ctx.Done()
		return ctx.Err()
	}
	return f.probeErr
}
func (f *fakeSnapshotStore) ProbeStrict(ctx context.Context) error {
	f.strictProbes++
	return f.Probe(ctx)
}
func (f *fakeSnapshotStore) InitProject(_ context.Context, project string) error {
	f.projects = append(f.projects, project)
	if f.trees["main"] != nil {
		return &layerfs.Error{Code: "Exists"}
	}
	f.trees["main"] = map[string]string{}
	return nil
}
func validLayerFSName(name string) bool {
	if len(name) == 0 || len(name) > 63 {
		return false
	}
	edge := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	if !edge(name[0]) || !edge(name[len(name)-1]) {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if !edge(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func (f *fakeSnapshotStore) Call(ctx context.Context, data []byte, out any, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if args[0] == "store" && args[1] == "compact" {
		f.compacts++
		return nil
	}
	branch := args[3]
	if args[0] == "branch" && !validLayerFSName(branch) {
		return &layerfs.Error{Code: "InvalidInput", Message: fmt.Sprintf("`%s` is not a valid name", branch)}
	}
	tree := f.trees[branch]
	switch args[0] + " " + args[1] {
	case "branch get":
		if tree == nil {
			return &layerfs.Error{Code: "NotFound"}
		}
	case "branch fork":
		if f.onFork != nil {
			if err := f.onFork(branch, args[4]); err != nil {
				return err
			}
		}
		if tree != nil {
			return &layerfs.Error{Code: "Exists"}
		}
		if f.trees[args[4]] == nil {
			return &layerfs.Error{Code: "NotFound"}
		}
		f.trees[branch] = maps.Clone(f.trees[args[4]])
	case "branch remove":
		if tree == nil {
			return &layerfs.Error{Code: "NotFound"}
		}
		delete(f.trees, branch)
	case "file write":
		tree[args[4]] = string(data)
		f.writes++
	case "file apply":
		f.writes++
		if f.writes == f.failAt {
			return &layerfs.Error{Code: "Busy"}
		}
		var ops []struct{ Op, Path, Content string }
		if err := json.Unmarshal(data, &ops); err != nil {
			return err
		}
		if len(ops) > 256 || len(data) > 8<<20 || branch == "main" || strings.HasPrefix(branch, "c_") {
			return errors.New("unsafe apply")
		}
		for _, op := range ops {
			switch op.Op {
			case "rm":
				if _, ok := tree[op.Path]; !ok {
					return &layerfs.Error{Code: "NotFound", Message: "missing " + op.Path}
				}
				delete(tree, op.Path)
			case "write":
				tree[op.Path] = op.Content
			default:
				return fmt.Errorf("unexpected op %s", op.Op)
			}
		}
	default:
		return fmt.Errorf("unexpected command %v", args)
	}
	return nil
}

func snapshotRange(t *testing.T) Options {
	t.Helper()
	dir := initRepo(t)
	writeFile(t, dir, "before", "old")
	writeFile(t, dir, ".env.local", "secret")
	writeFile(t, dir, "nested/stable", "same")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	runGit(t, dir, "rm", "before")
	writeFile(t, dir, "after", "new")
	writeFile(t, dir, "binary", string([]byte{0, 255}))
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "head")
	return Options{RepoDir: dir, Base: "HEAD^", Head: "HEAD", FSBackend: "layerfs-strict"}
}

func TestSnapshotBranchNamesMatchLayerFSContract(t *testing.T) {
	for _, prefix := range []string{"tmp_", "wt_"} {
		for range 32 {
			name := randomBranchName(prefix)
			if !strings.HasPrefix(name, prefix) || !validLayerFSName(name) || name != strings.ToLower(name) {
				t.Fatalf("randomBranchName(%q) = %q, violates LayerFS v2 HistoryName contract", prefix, name)
			}
		}
	}
	f := fakeSnapshots(t)
	f.trees["main"] = map[string]string{}
	if err := f.Call(t.Context(), nil, nil, "branch", "fork", "margo/test", "tmp_UPPERCASE", "main"); !layerfs.IsCode(err, "InvalidInput") {
		t.Fatalf("expected InvalidInput for uppercase branch name, got %v", err)
	}

	// Legacy uppercase wt_* entries written by older versions must drain cleanly
	// in collect even if a LayerFS CLI rejects invalid names with InvalidInput.
	indexPath := filepath.Join(t.TempDir(), "legacy-upper.json")
	c := snapshotCache{
		snapshotClient: f,
		project:        "margo/test",
		indexPath:      indexPath,
		entries:        map[string]snapshotEntry{},
		ephemeral:      map[string]time.Time{"wt_LEGACYUPPERCASE1234567890": time.Now().Add(-time.Hour)},
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	c.collect(time.Second)
	if err := c.load(); err != nil {
		t.Fatal(err)
	}
	if len(c.ephemeral) != 0 {
		t.Fatalf("collect did not drain legacy uppercase ephemeral branch: %v", c.ephemeral)
	}
}

func TestSnapshotPublishAndReuse(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	ctx := context.Background()
	f.failAt = 2
	if _, _, err := Prepare(ctx, opts); !layerfs.IsCode(err, "Busy") {
		t.Fatalf("strict failure = %v", err)
	}
	headSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD")
	baseSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD^")
	head := "c_" + headSHA[:16]
	base := "c_" + baseSHA[:16]
	if f.trees[head] != nil {
		t.Fatal("published partial head")
	}
	f.failAt = 0
	input, cleanup, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.FS == nil || input.FS.Name() != "layerfs" || !input.IsFrozen() {
		t.Fatalf("expected frozen layerfs backend, got %v", input.FS)
	}
	id := input.FS.Identity()
	if id.Head != headSHA || id.Base != baseSHA || id.External || input.RepoDir != opts.RepoDir ||
		!maps.Equal(f.trees[base], map[string]string{"/before": "old", "/nested/stable": "same"}) ||
		!maps.Equal(f.trees[head], map[string]string{"/after": "new", "/nested/stable": "same", "/binary": string([]byte{0, 255})}) {
		t.Fatalf("incorrect snapshots: id=%+v trees=%v", id, f.trees)
	}
	writes := f.writes
	_, release, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if f.writes != writes {
		t.Fatal("warm snapshot rewritten")
	}
}

func TestSnapshotBatchFailureAndStoreRebuild(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	for i := 0; i < 257; i++ {
		writeFile(t, opts.RepoDir, fmt.Sprintf("many/%03d", i), "x")
	}
	runGit(t, opts.RepoDir, "add", ".")
	runGit(t, opts.RepoDir, "commit", "-m", "many")
	opts.Base = "HEAD"
	f.failAt = 3
	if _, _, err := Prepare(t.Context(), opts); !layerfs.IsCode(err, "Busy") {
		t.Fatalf("expected failed batch, got %v", err)
	}
	for name := range f.trees {
		if name != "main" {
			t.Fatalf("partial branch %s", name)
		}
	}
	headBranch := "c_" + gitOutput(t, opts.RepoDir, "rev-parse", "HEAD")[:16]
	for range 2 {
		input, release, err := Prepare(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		release()
		if input.FS == nil || len(f.trees[headBranch]) != 260 {
			t.Fatalf("incomplete snapshot: fs=%v len=%d", input.FS, len(f.trees[headBranch]))
		}
		clear(f.trees)
	}
}

func TestSnapshotFallback(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	for _, tc := range []struct {
		backend     string
		err         error
		timeout     bool
		wantBackend string
		wantSameDir bool
	}{
		{"", nil, false, "git-tree", true},
		{"local", nil, false, "local", false},
		{"layerfs", os.ErrNotExist, false, "git-tree", true},
		{"layerfs", errors.New("unsupported 1.x"), false, "git-tree", true},
		{"layerfs", &layerfs.Error{Code: "Busy"}, false, "git-tree", true},
		{"layerfs", &json.SyntaxError{}, false, "git-tree", true},
		{"layerfs", nil, true, "git-tree", true},
	} {
		f.probeErr = tc.err
		f.timeout = tc.timeout
		opts.FSBackend = tc.backend
		opts.LayerFS.SyncTimeout = "10ms"
		input, cleanup, err := Prepare(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if input.FS == nil || input.FS.Name() != tc.wantBackend || !input.IsFrozen() || (input.RepoDir == opts.RepoDir) != tc.wantSameDir {
			cleanup()
			t.Fatalf("fallback %v: repo=%q fs=%v frozen=%v", tc, input.RepoDir, input.FS, input.IsFrozen())
		}
		blob, err := input.FS.ReadHead(context.Background(), "after")
		cleanup()
		if err != nil || blob.Content != "new" {
			t.Fatalf("fallback %v ReadHead: err=%v blob=%+v", tc, err, blob)
		}
		if (tc.backend == "" || tc.backend == "local") && f.probes != 0 {
			t.Fatalf("default/local backend probed LayerFS: %d", f.probes)
		}
	}
}

func TestGitTreeZeroDiskAndFallbackToLocal(t *testing.T) {
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	opts := snapshotRange(t)
	opts.FSBackend = "git-tree"

	input, cleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if input.RepoDir != opts.RepoDir || input.FS == nil || input.FS.Name() != "git-tree" || !input.IsFrozen() {
		t.Fatalf("expected zero-disk git-tree backend: repo=%q fs=%v frozen=%v", input.RepoDir, input.FS, input.IsFrozen())
	}
	headSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD")
	baseSHA := gitOutput(t, opts.RepoDir, "rev-parse", "HEAD^")
	id := input.FS.Identity()
	if id.Backend != "git-tree" || id.Head != headSHA || id.Base != baseSHA || id.External {
		t.Fatalf("unexpected git-tree identity: %+v", id)
	}
	// Mutate working tree after Prepare; git-tree must remain pinned to headSHA.
	writeFile(t, opts.RepoDir, "after", "dirty")
	blob, err := input.FS.ReadHead(t.Context(), "after")
	if err != nil || blob.Content != "new" {
		t.Fatalf("git-tree ReadHead = %+v, %v", blob, err)
	}
	baseBlob, err := input.FS.ReadBase(t.Context(), "before")
	if err != nil || baseBlob.Content != "old" {
		t.Fatalf("git-tree ReadBase = %+v, %v", baseBlob, err)
	}

	// Verify git-tree failure falls back to local detached worktree with warning.
	oldVerify := verifyGitTree
	oldLog := logf
	var warnings []string
	verifyGitTree = func(context.Context, string, string, string) error {
		return errors.New("corrupt object")
	}
	logf = func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() {
		waitWorktreeTrims()
		verifyGitTree = oldVerify
		logf = oldLog
	})

	fbInput, fbCleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer fbCleanup()
	if fbInput.RepoDir == opts.RepoDir || fbInput.FS == nil || fbInput.FS.Name() != "local" || !fbInput.IsFrozen() {
		t.Fatalf("expected local worktree fallback: repo=%q fs=%v", fbInput.RepoDir, fbInput.FS)
	}
	if len(warnings) == 0 || !strings.Contains(warnings[0], "git-tree unavailable") {
		t.Fatalf("expected git-tree fallback warning, got %v", warnings)
	}
}

func TestWorktreeLayerFSProjectionAndCleanup(t *testing.T) {
	f := fakeSnapshots(t)
	dir := initRepo(t)
	writeFile(t, dir, "keep.txt", "same")
	writeFile(t, dir, "mod.txt", "v1")
	writeFile(t, dir, "del.txt", "gone")
	writeFile(t, dir, "big.txt", "small")
	writeFile(t, dir, "rename_old.txt", "moved")
	writeFile(t, dir, ".env.local", "secret")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")
	baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "keep.txt", "same-v2")
	runGit(t, dir, "commit", "-am", "head")
	headSHA := gitOutput(t, dir, "rev-parse", "HEAD")

	// Apply working-tree mutations: modify, delete, rename, untracked, binary,
	// sensitive, oversized (tracked -> removed from wt_*), and symlink (skipped).
	writeFile(t, dir, "mod.txt", "v2")
	if err := os.Remove(filepath.Join(dir, "del.txt")); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "mv", "rename_old.txt", "rename_new.txt")
	writeFile(t, dir, "untracked.txt", "hello")
	writeFile(t, dir, "bin.dat", string([]byte{0, 1, 2, 255}))
	writeFile(t, dir, ".env", "topsecret")
	writeFile(t, dir, "big.txt", strings.Repeat("x", maxApplyBytes+1))
	_ = os.Symlink("keep.txt", filepath.Join(dir, "link.txt"))

	opts := Options{RepoDir: dir, Base: baseSHA, FSBackend: "layerfs-strict"}
	input, cleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if input.Mode != ModeWorktree || input.FS == nil || input.FS.Name() != "layerfs" || !input.IsFrozen() {
		cleanup()
		t.Fatalf("expected frozen ModeWorktree layerfs backend: mode=%v fs=%v frozen=%v", input.Mode, input.FS, input.IsFrozen())
	}

	// Find ephemeral wt_* branch and verify cached c_<base16> + c_<head16>.
	baseBranch := "c_" + baseSHA[:16]
	headBranch := "c_" + headSHA[:16]
	var wtBranch string
	for name := range f.trees {
		if strings.HasPrefix(name, "wt_") {
			wtBranch = name
		}
	}
	if wtBranch == "" || f.trees[baseBranch] == nil || f.trees[headBranch] == nil {
		cleanup()
		t.Fatalf("missing expected branches: %v", maps.Keys(f.trees))
	}
	wantWT := map[string]string{
		"/keep.txt":       "same-v2",
		"/mod.txt":        "v2",
		"/rename_new.txt": "moved",
		"/untracked.txt":  "hello",
		"/bin.dat":        string([]byte{0, 1, 2, 255}),
	}
	if !maps.Equal(f.trees[wtBranch], wantWT) {
		cleanup()
		t.Fatalf("worktree projection mismatch:\ngot:  %v\nwant: %v", f.trees[wtBranch], wantWT)
	}

	// Cleanup must remove ephemeral wt_* branch while preserving cached c_* branches.
	cleanup()
	if f.trees[wtBranch] != nil {
		t.Fatalf("cleanup did not remove ephemeral branch %s", wtBranch)
	}
	if f.trees[headBranch] == nil || f.trees[baseBranch] == nil {
		t.Fatal("cleanup removed cached commit branches")
	}

	// Second Prepare reuses cached c_<head16> and only writes the worktree delta.
	writesBefore := f.writes
	_, cleanup2, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	cleanup2()
	// Expect only delta writes (1 text apply batch + 1 binary write = 2 writes).
	if f.writes-writesBefore != 2 {
		t.Fatalf("expected incremental worktree delta (2 writes), got %d", f.writes-writesBefore)
	}
}

func TestWorktreeLayerFSUnbornRepoAndFallback(t *testing.T) {
	f := fakeSnapshots(t)
	dir := initRepo(t)
	writeFile(t, dir, "first.go", "package p\n")
	writeFile(t, dir, ".env", "hidden")

	// Unborn repo (no commits): forks wt_* from main and imports untracked files.
	input, cleanup, err := Prepare(t.Context(), Options{RepoDir: dir, FSBackend: "layerfs-strict"})
	if err != nil {
		t.Fatal(err)
	}
	var wtBranch string
	for name := range f.trees {
		if strings.HasPrefix(name, "wt_") {
			wtBranch = name
		}
	}
	if wtBranch == "" || !maps.Equal(f.trees[wtBranch], map[string]string{"/first.go": "package p\n"}) || !input.IsFrozen() {
		cleanup()
		t.Fatalf("unborn worktree projection failed: branch=%q trees=%v", wtBranch, f.trees)
	}
	cleanup()
	if f.trees[wtBranch] != nil {
		t.Fatal("unborn cleanup did not remove wt_* branch")
	}

	// layerfs-strict fails on probe outage.
	f.probeErr = &layerfs.Error{Code: "Unavailable", Message: "offline"}
	if _, _, err := Prepare(t.Context(), Options{RepoDir: dir, FSBackend: "layerfs-strict"}); err == nil {
		t.Fatal("expected layerfs-strict worktree failure")
	}

	// Non-strict layerfs falls back to live local filesystem (IsFrozen == false).
	fbInput, fbCleanup, err := Prepare(t.Context(), Options{RepoDir: dir, FSBackend: "layerfs"})
	if err != nil {
		t.Fatal(err)
	}
	defer fbCleanup()
	if fbInput.FS == nil || fbInput.FS.Name() != "local" || fbInput.IsFrozen() {
		t.Fatalf("expected live local fallback: fs=%v frozen=%v", fbInput.FS, fbInput.IsFrozen())
	}
}

func TestSnapshotRemoteSkipsHostRootAndHashesRoot(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)

	// Remote client whose Root() looks like a path inside the repo must NOT fail
	// host checkSnapshotCache or create directories on the host filesystem.
	insideRepo := filepath.Join(opts.RepoDir, "remote-only-root-must-not-be-created")
	f.remote = true
	f.root = insideRepo
	input, cleanup, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatalf("remote snapshot failed: %v", err)
	}
	cleanup()
	if _, statErr := os.Stat(insideRepo); !os.IsNotExist(statErr) {
		t.Fatalf("remote snapshot created host directory %q", insideRepo)
	}
	proj1 := input.FS.Identity().Project

	// Changing client.Root() must produce a distinct project key to avoid index collisions.
	f.root = "exec:docker:exec -i ctr2 layerfs:/var/cache/layerfs"
	clear(f.trees)
	input2, cleanup2, err := Prepare(t.Context(), opts)
	if err != nil {
		t.Fatalf("second remote snapshot failed: %v", err)
	}
	cleanup2()
	proj2 := input2.FS.Identity().Project
	if proj1 == "" || proj2 == "" || proj1 == proj2 {
		t.Fatalf("expected distinct project keys for distinct remote roots: %q vs %q", proj1, proj2)
	}
}

func TestSnapshotIncrementalPR(t *testing.T) {
	clone, base, since := prFixture(t)
	fakeSnapshots(t)
	origin := strings.TrimSpace(gitOutput(t, clone, "config", "--get", "remote.origin.url"))
	runGit(t, origin, "checkout", since)
	writeFile(t, origin, "next", "added")
	runGit(t, origin, "add", ".")
	runGit(t, origin, "commit", "-m", "next")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)
	input, release, err := PreparePR(context.Background(), PROptions{RepoDir: clone, PR: &PRRef{Number: 1}, BaseSHA: base, HeadSHA: head, Since: since, FSBackend: "layerfs-strict"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if input.FS == nil || input.FS.Identity().Base != since || input.FS.Identity().Head != head || input.MergeBase != base || input.Anchor == nil || input.Mode != ModePR {
		t.Fatalf("bad incremental PR: %#v", input)
	}
}

func TestSnapshotGCRespectsReaders(t *testing.T) {
	f := fakeSnapshots(t)
	c := snapshotCache{snapshotClient: f, indexPath: filepath.Join(t.TempDir(), "cache.json"), entries: map[string]snapshotEntry{}}
	for i := 0; i < 65; i++ {
		sha := fmt.Sprintf("%016x%024x", i, i)
		branch := "c_" + sha[:16]
		c.entries[sha] = snapshotEntry{Branch: branch, Used: time.Unix(int64(i), 0)}
		f.trees[branch] = map[string]string{}
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	lease := flock.New(c.indexPath + ".readers")
	if err := lease.RLock(); err != nil {
		t.Fatal(err)
	}
	c.collect(time.Second)
	_ = lease.Unlock()
	if len(f.trees) != 65 {
		t.Fatal("collected during review")
	}
	c.collect(time.Second)
	if len(f.trees) != 64 || f.trees["c_0000000000000000"] != nil || f.compacts != 1 {
		t.Fatal("expected least recently used branch removed and compacted")
	}
}

func TestWorktreeLayerFSCaseOnlyRenameAndStatusParsing(t *testing.T) {
	t.Run("parseStatusPorcelainZ separates rename sources and deletions from writes", func(t *testing.T) {
		raw := strings.Join([]string{
			"R  foo.go", "Foo.go",
			"RM bar.go", "Bar.go",
			"RD gone.go", "Gone.go",
			"R  moved.go", "reused.go",
			"?? reused.go",
			"C  copied.go", "orig.go",
			"D  Old.go",
			"?? old.go",
			" M edited.go",
		}, "\x00") + "\x00"
		got := parseStatusPorcelainZ(raw)
		wantWrites := []string{"bar.go", "copied.go", "edited.go", "foo.go", "moved.go", "old.go", "reused.go"}
		wantRemoves := []string{"Bar.go", "Foo.go", "Gone.go", "Old.go", "gone.go"}
		if strings.Join(got.writes, ",") != strings.Join(wantWrites, ",") {
			t.Fatalf("writes = %v, want %v", got.writes, wantWrites)
		}
		if strings.Join(got.removes, ",") != strings.Join(wantRemoves, ",") {
			t.Fatalf("removes = %v, want %v", got.removes, wantRemoves)
		}
	})

	t.Run("case-only rename removes old path and writes only new path", func(t *testing.T) {
		f := fakeSnapshots(t)
		dir := initRepo(t)
		writeFile(t, dir, "Foo.go", "package p\nfunc Foo() {}\n")
		writeFile(t, dir, "keep.go", "package p\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "base")
		baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")

		runGit(t, dir, "mv", "Foo.go", "foo.go")

		input, cleanup, err := Prepare(t.Context(), Options{RepoDir: dir, Base: baseSHA, FSBackend: "layerfs-strict"})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()

		var wtBranch string
		for name := range f.trees {
			if strings.HasPrefix(name, "wt_") {
				wtBranch = name
			}
		}
		if wtBranch == "" || input.FS == nil {
			t.Fatalf("missing wt branch or FS: trees=%v fs=%v", f.trees, input.FS)
		}
		want := map[string]string{
			"/foo.go":  "package p\nfunc Foo() {}\n",
			"/keep.go": "package p\n",
		}
		if !maps.Equal(f.trees[wtBranch], want) {
			t.Fatalf("case-only rename projection mismatch:\ngot:  %v\nwant: %v", f.trees[wtBranch], want)
		}
		if _, leaked := f.trees[wtBranch]["/Foo.go"]; leaked {
			t.Fatalf("old case path /Foo.go leaked into worktree snapshot: %v", f.trees[wtBranch])
		}
	})
}

func TestSnapshotGCOrphanWorktreeAndPeriodicCompact(t *testing.T) {
	f := fakeSnapshots(t)
	indexPath := filepath.Join(t.TempDir(), "cache.json")
	sha := fmt.Sprintf("%016x%024x", 1, 1)
	commitBranch := "c_" + sha[:16]
	f.trees[commitBranch] = map[string]string{"/a.go": "package a\n"}
	f.trees["wt_orphan1"] = map[string]string{"/a.go": "dirty 1\n"}
	f.trees["wt_orphan2"] = map[string]string{"/a.go": "dirty 2\n"}

	c := snapshotCache{
		snapshotClient: f,
		project:        "margo/test",
		indexPath:      indexPath,
		entries: map[string]snapshotEntry{
			sha: {Branch: commitBranch, Used: time.Now()},
		},
		ephemeral: map[string]time.Time{
			"wt_orphan1": time.Now().Add(-time.Hour),
			"wt_orphan2": time.Now().Add(-time.Minute),
		},
	}
	if err := c.save(); err != nil {
		t.Fatal(err)
	}

	// While a live reader holds .readers RLock, collect must not remove wt_* branches.
	lease := flock.New(c.indexPath + ".readers")
	if err := lease.RLock(); err != nil {
		t.Fatal(err)
	}
	c.collect(time.Second)
	_ = lease.Unlock()
	if f.trees["wt_orphan1"] == nil || f.trees["wt_orphan2"] == nil || f.compacts != 0 {
		t.Fatalf("collect removed ephemeral branches during active reader lease: trees=%v compacts=%d", f.trees, f.compacts)
	}

	// Once zero readers remain, collect removes all orphan wt_* entries and compacts.
	c.collect(time.Second)
	if f.trees["wt_orphan1"] != nil || f.trees["wt_orphan2"] != nil {
		t.Fatalf("orphan wt_* branches not removed: %v", f.trees)
	}
	if f.trees[commitBranch] == nil {
		t.Fatal("collect unexpectedly removed active committed branch")
	}
	if f.compacts != 1 {
		t.Fatalf("expected 1 compact after orphan cleanup, got %d", f.compacts)
	}
	reloaded := snapshotCache{indexPath: indexPath}
	if err := reloaded.load(); err != nil {
		t.Fatal(err)
	}
	if len(reloaded.ephemeral) != 0 || reloaded.pendingCompact != 0 || len(reloaded.entries) != 1 {
		t.Fatalf("unexpected reloaded index after GC: entries=%v ephemeral=%v pending=%d", reloaded.entries, reloaded.ephemeral, reloaded.pendingCompact)
	}

	// Periodic compact triggers after ephemeralCompactThreshold normal releases.
	for i := 0; i < ephemeralCompactThreshold; i++ {
		if err := c.load(); err != nil {
			t.Fatal(err)
		}
		branch := fmt.Sprintf("wt_normal_%d", i)
		c.ephemeral[branch] = time.Now()
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		need := c.recordEphemeralRelease(branch, true)
		if i < ephemeralCompactThreshold-1 && need {
			t.Fatalf("unexpected early collect trigger at release %d", i)
		}
		if i == ephemeralCompactThreshold-1 && !need {
			t.Fatal("expected periodic collect trigger at threshold")
		}
	}
	c.collect(time.Second)
	if f.compacts != 2 {
		t.Fatalf("expected periodic compact to run store compact, got %d compacts", f.compacts)
	}

	// Legacy flat map index format remains readable on upgrade.
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	legacyData, err := json.Marshal(map[string]snapshotEntry{
		sha: {Branch: commitBranch, Used: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, legacyData, 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := snapshotCache{indexPath: legacyPath}
	if err := legacy.load(); err != nil {
		t.Fatalf("failed to load legacy index: %v", err)
	}
	if len(legacy.entries) != 1 || legacy.entries[sha].Branch != commitBranch || len(legacy.ephemeral) != 0 {
		t.Fatalf("unexpected legacy index load: entries=%v ephemeral=%v", legacy.entries, legacy.ephemeral)
	}
}

func TestWorktreeForkFailurePreservesEphemeralForGC(t *testing.T) {
	t.Run("timeout after server-side fork is reaped by collect", func(t *testing.T) {
		f := fakeSnapshots(t)
		dir := initRepo(t)
		writeFile(t, dir, "a.go", "package p\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "init")
		baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")
		writeFile(t, dir, "a.go", "package p\n// dirty\n")

		var leakedBranch string
		f.onFork = func(branch, from string) error {
			if strings.HasPrefix(branch, "wt_") {
				// Simulate remote server creating wtBranch right before CLI times out.
				f.trees[branch] = maps.Clone(f.trees[from])
				leakedBranch = branch
				return context.DeadlineExceeded
			}
			return nil
		}

		_, _, err := Prepare(t.Context(), Options{RepoDir: dir, Base: baseSHA, FSBackend: "layerfs-strict"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded, got %v", err)
		}
		if leakedBranch == "" || f.trees[leakedBranch] == nil {
			t.Fatalf("expected simulated leaked wt branch in store, got %q", leakedBranch)
		}

		cacheDir, err := store.CacheDir()
		if err != nil {
			t.Fatal(err)
		}
		matches, err := filepath.Glob(filepath.Join(cacheDir, "layerfs-index", "repo_*.json"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("expected 1 snapshot index file, got %v (err=%v)", matches, err)
		}
		c := snapshotCache{snapshotClient: f, project: f.projects[0], indexPath: matches[0]}
		if err := c.load(); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.ephemeral[leakedBranch]; !ok {
			t.Fatalf("expected %s to remain recorded in ephemeral index after ambiguous fork error: %v", leakedBranch, c.ephemeral)
		}

		c.collect(time.Second)
		if f.trees[leakedBranch] != nil {
			t.Fatalf("collect did not remove leaked branch %s", leakedBranch)
		}
		if err := c.load(); err != nil {
			t.Fatal(err)
		}
		if len(c.ephemeral) != 0 {
			t.Fatalf("expected ephemeral index cleared after collect, got %v", c.ephemeral)
		}
	})

	t.Run("failed fork without branch creation is cleared via NotFound in collect", func(t *testing.T) {
		f := fakeSnapshots(t)
		dir := initRepo(t)
		writeFile(t, dir, "a.go", "package p\n")
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", "init")
		baseSHA := gitOutput(t, dir, "rev-parse", "HEAD")
		writeFile(t, dir, "a.go", "package p\n// dirty\n")

		var failedBranch string
		f.onFork = func(branch, _ string) error {
			if strings.HasPrefix(branch, "wt_") {
				failedBranch = branch
				return &layerfs.Error{Code: "Failed", Message: "transport error"}
			}
			return nil
		}

		_, _, err := Prepare(t.Context(), Options{RepoDir: dir, Base: baseSHA, FSBackend: "layerfs-strict"})
		if !layerfs.IsCode(err, "Failed") {
			t.Fatalf("expected Failed error, got %v", err)
		}
		if failedBranch == "" || f.trees[failedBranch] != nil {
			t.Fatalf("expected no remote branch created for %q", failedBranch)
		}

		cacheDir, err := store.CacheDir()
		if err != nil {
			t.Fatal(err)
		}
		matches, err := filepath.Glob(filepath.Join(cacheDir, "layerfs-index", "repo_*.json"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("expected 1 snapshot index file, got %v (err=%v)", matches, err)
		}
		c := snapshotCache{snapshotClient: f, project: f.projects[0], indexPath: matches[0]}
		if err := c.load(); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.ephemeral[failedBranch]; !ok {
			t.Fatalf("expected %s to remain recorded in ephemeral index after CLI failure: %v", failedBranch, c.ephemeral)
		}

		// collect calls branch remove, receives NotFound, and still clears the index entry.
		c.collect(time.Second)
		if err := c.load(); err != nil {
			t.Fatal(err)
		}
		if len(c.ephemeral) != 0 {
			t.Fatalf("expected ephemeral index cleared after NotFound collect, got %v", c.ephemeral)
		}
	})
}

func TestWorktreeHeadSyncedPathsChunksLongArgumentsByByteBudget(t *testing.T) {
	t.Run("chunkPathArgs enforces both byte budget and count cap", func(t *testing.T) {
		longPaths := make([]string, 200)
		segment := strings.Repeat("a", 50)
		for i := range longPaths {
			longPaths[i] = fmt.Sprintf("%s/%s/%s/%s/file_%03d.go", segment, segment, segment, segment, i)
		}
		chunks := chunkPathArgs(longPaths, headSyncedMaxPaths, headSyncedMaxArgBytes)
		if len(chunks) <= 1 {
			t.Fatalf("expected 200 long paths (~44KB) to split across multiple chunks, got %d", len(chunks))
		}
		seen := 0
		for i, ch := range chunks {
			if len(ch) == 0 || len(ch) > headSyncedMaxPaths {
				t.Fatalf("chunk %d invalid length %d", i, len(ch))
			}
			bytes := 0
			for _, p := range ch {
				bytes += len(p) + 1
			}
			if len(ch) > 1 && bytes > headSyncedMaxArgBytes {
				t.Fatalf("chunk %d exceeded byte budget: %d > %d", i, bytes, headSyncedMaxArgBytes)
			}
			seen += len(ch)
		}
		if seen != len(longPaths) {
			t.Fatalf("chunks covered %d paths, want %d", seen, len(longPaths))
		}

		shortPaths := make([]string, 250)
		for i := range shortPaths {
			shortPaths[i] = fmt.Sprintf("f%03d.go", i)
		}
		shortChunks := chunkPathArgs(shortPaths, headSyncedMaxPaths, headSyncedMaxArgBytes)
		if len(shortChunks) != 2 || len(shortChunks[0]) != 200 || len(shortChunks[1]) != 50 {
			t.Fatalf("expected count cap split [200, 50], got len=%d", len(shortChunks))
		}

		huge := []string{strings.Repeat("x", headSyncedMaxArgBytes+128), "small.go"}
		hugeChunks := chunkPathArgs(huge, headSyncedMaxPaths, headSyncedMaxArgBytes)
		if len(hugeChunks) != 2 || len(hugeChunks[0]) != 1 || len(hugeChunks[1]) != 1 {
			t.Fatalf("expected oversized single path to progress in its own chunk, got %d chunks", len(hugeChunks))
		}
	})

	t.Run("headSyncedPaths handles >32KB of long path arguments in git ls-tree", func(t *testing.T) {
		dir := initRepo(t)
		ctx := t.Context()

		hashCmd, err := gitx.Command(ctx, dir, "hash-object", "-w", "--stdin")
		if err != nil {
			t.Fatal(err)
		}
		hashCmd.Stdin = strings.NewReader("package p\n")
		oidBytes, err := hashCmd.Output()
		if err != nil {
			t.Fatalf("hash-object failed: %v", err)
		}
		oid := strings.TrimSpace(string(oidBytes))

		const total = 180
		segment := strings.Repeat("d", 50)
		candidates := make([]string, 0, total+1)
		var indexInfo strings.Builder
		for i := 0; i < total; i++ {
			rel := fmt.Sprintf("%s/%s/%s/%s/file_%03d.go", segment, segment, segment, segment, i)
			candidates = append(candidates, rel)
			fmt.Fprintf(&indexInfo, "100644 %s\t%s\n", oid, rel)
		}
		candidates = append(candidates, fmt.Sprintf("%s/%s/%s/%s/missing.go", segment, segment, segment, segment))

		idxCmd, err := gitx.Command(ctx, dir, "update-index", "--index-info")
		if err != nil {
			t.Fatal(err)
		}
		idxCmd.Stdin = strings.NewReader(indexInfo.String())
		if out, err := idxCmd.CombinedOutput(); err != nil {
			t.Fatalf("update-index failed: %v (%s)", err, string(out))
		}
		treeSHA := gitOutput(t, dir, "write-tree")
		commitCmd, err := gitx.Command(ctx, dir, "commit-tree", treeSHA, "-m", "long paths")
		if err != nil {
			t.Fatal(err)
		}
		commitBytes, err := commitCmd.Output()
		if err != nil {
			t.Fatalf("commit-tree failed: %v", err)
		}
		headSHA := strings.TrimSpace(string(commitBytes))

		c := snapshotCache{dir: dir}
		present, err := c.headSyncedPaths(ctx, headSHA, candidates)
		if err != nil {
			t.Fatalf("headSyncedPaths failed with >32KB path args: %v", err)
		}
		if len(present) != total {
			t.Fatalf("headSyncedPaths found %d paths, want %d", len(present), total)
		}
		for i := 0; i < total; i++ {
			if !present[candidates[i]] {
				t.Fatalf("missing expected path %s", candidates[i])
			}
		}
		if present[candidates[total]] {
			t.Fatalf("unexpectedly reported missing path as present")
		}
	})
}
