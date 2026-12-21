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
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

type fakeSnapshotStore struct {
	trees                            map[string]map[string]string
	probeErr                         error
	timeout                          bool
	writes, failAt, compacts, probes int
}

func fakeSnapshots(t *testing.T) *fakeSnapshotStore {
	t.Helper()
	t.Cleanup(store.SetCacheDirForTest(t.TempDir()))
	f := &fakeSnapshotStore{trees: map[string]map[string]string{}}
	old := newSnapshotClient
	t.Cleanup(func() { newSnapshotClient = old })
	newSnapshotClient = func(layerfs.Config) (snapshotClient, error) { return f, nil }
	return f
}
func (f *fakeSnapshotStore) Root() string { return "fake" }
func (f *fakeSnapshotStore) Probe(ctx context.Context) error {
	f.probes++
	if f.timeout {
		<-ctx.Done()
		return ctx.Err()
	}
	return f.probeErr
}
func (f *fakeSnapshotStore) InitProject(context.Context, string) error {
	if f.trees["main"] != nil {
		return &layerfs.Error{Code: "Exists"}
	}
	f.trees["main"] = map[string]string{}
	return nil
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
	tree := f.trees[branch]
	switch args[0] + " " + args[1] {
	case "branch get":
		if tree == nil {
			return &layerfs.Error{Code: "NotFound"}
		}
	case "branch fork":
		if tree != nil {
			return &layerfs.Error{Code: "Exists"}
		}
		if f.trees[args[4]] == nil {
			return &layerfs.Error{Code: "NotFound"}
		}
		f.trees[branch] = maps.Clone(f.trees[args[4]])
	case "branch remove":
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
	return Options{RepoDir: dir, Base: "HEAD^", Head: "HEAD", SnapshotBackend: "layerfs-strict"}
}

func TestSnapshotPublishAndReuse(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	ctx := context.Background()
	f.failAt = 2
	if _, _, err := Prepare(ctx, opts); !layerfs.IsCode(err, "Busy") {
		t.Fatalf("strict failure = %v", err)
	}
	head := "c_" + gitOutput(t, opts.RepoDir, "rev-parse", "HEAD")[:16]
	if f.trees[head] != nil {
		t.Fatal("published partial head")
	}
	f.failAt = 0
	input, cleanup, err := Prepare(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	s := input.Snapshot
	if s == nil || s.Head != head || input.RepoDir != opts.RepoDir || !maps.Equal(f.trees[s.Base], map[string]string{"/before": "old", "/nested/stable": "same"}) || !maps.Equal(f.trees[head], map[string]string{"/after": "new", "/nested/stable": "same", "/binary": string([]byte{0, 255})}) {
		t.Fatalf("incorrect snapshots: %v", f.trees)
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
	for range 2 {
		input, release, err := Prepare(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		release()
		if len(f.trees[input.Snapshot.Head]) != 260 {
			t.Fatal("incomplete snapshot")
		}
		clear(f.trees)
	}
}

func TestSnapshotFallback(t *testing.T) {
	f := fakeSnapshots(t)
	opts := snapshotRange(t)
	for _, tc := range []struct {
		backend string
		err     error
		timeout bool
	}{{"worktree", nil, false}, {"auto", os.ErrNotExist, false}, {"layerfs", errors.New("unsupported 1.x"), false}, {"auto", &layerfs.Error{Code: "Busy"}, false}, {"auto", &json.SyntaxError{}, false}, {"auto", nil, true}} {
		f.probeErr = tc.err
		f.timeout = tc.timeout
		opts.SnapshotBackend = tc.backend
		opts.LayerFS.SyncTimeout = "10ms"
		input, cleanup, err := Prepare(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(input.RepoDir, "after"))
		cleanup()
		if err != nil || string(data) != "new" || input.RepoDir == opts.RepoDir || input.Snapshot != nil {
			t.Fatalf("fallback %v: %v", tc, err)
		}
		if tc.backend == "worktree" && f.probes != 0 {
			t.Fatal("default probed LayerFS")
		}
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
	input, release, err := PreparePR(context.Background(), PROptions{RepoDir: clone, PR: &PRRef{Number: 1}, BaseSHA: base, HeadSHA: head, Since: since, SnapshotBackend: "layerfs-strict"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if input.Snapshot == nil || input.Snapshot.BaseSHA != since || input.Snapshot.HeadSHA != head || input.MergeBase != base || input.Anchor == nil || input.Mode != ModePR {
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
