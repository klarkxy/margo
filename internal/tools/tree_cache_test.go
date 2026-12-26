package tools

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/perf"
)

func treeCacheFixture(t testing.TB, n int) (string, string) {
	t.Helper()
	dir := initRepo(t)
	for i := range n {
		writeFile(t, dir, fmt.Sprintf("pkg/file%03d.go", i), fmt.Sprintf("package pkg\nconst Example%d = %d\n", i, i))
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "files")
	return dir, strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
}

func TestGitTreeSharesListingAcrossDistinctRequests(t *testing.T) {
	dir, rev := treeCacheFixture(t, 5)
	b := NewGitTreeBackend(dir, rev, rev, nil).(*gitTreeBackend)
	job := new(perf.Job)
	ctx := perf.WithJob(t.Context(), job)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			path := fmt.Sprintf("pkg/file%03d.go", i%5)
			got, err := b.FindFiles(ctx, path)
			if err != nil || !slices.Equal(got, []string{path}) {
				t.Errorf("find %q: %v, %v", path, got, err)
			}
		})
	}
	wg.Wait()
	if n := job.Summary().Subprocs; n != 1 {
		t.Fatalf("ls-tree count = %d, want 1", n)
	}
	if _, err := b.ReadHead(ctx, "pkg/file001.go"); err != nil {
		t.Fatal(err)
	}
	if matches, err := b.GrepBase(ctx, GrepRequest{Pattern: "Example1"}); err != nil || len(matches) != 1 {
		t.Fatalf("grep = %v, %v", matches, err)
	}
	if n := job.Summary().Subprocs; n != 3 {
		t.Fatalf("expected ls-tree, cat-file, grep only, got %d processes", n)
	}
	got, err := b.env.treeBlobs(ctx, rev, false, "pkg/file003.go", "pkg/file001.go", "pkg/file003.go", "pkg/missing.go")
	if err != nil || len(got) != 2 || got[0].path != "pkg/file001.go" || got[1].path != "pkg/file003.go" || job.Summary().Subprocs != 3 {
		t.Fatalf("exact lookups lost Git ordering or deduplication: %v, %v", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.FindFiles(cancelled, "**"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled listing: %v", err)
	}
	if _, err := b.ReadHead(cancelled, "pkg/file000.go"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled lookup: %v", err)
	}
}

func TestTreeListingAdmission(t *testing.T) {
	c := newTreeCache()
	if c.admit(treeListing{bytes: maxTreeBytes + 1}) || c.admit(treeListing{files: []dependencyFile{{path: "z"}, {path: "a"}}}) {
		t.Fatal("oversize or unsorted listing must not be retained")
	}
	if !c.admit(treeListing{bytes: maxTreeBytes - 100}) || c.admit(treeListing{files: make([]dependencyFile, 0, 3)}) {
		t.Fatal("listings did not share their storage budget")
	}
}

func TestGitTreeListingScopeAndRevisions(t *testing.T) {
	dir, base := treeCacheFixture(t, 2)
	first := NewGitTreeBackend(dir, base, "HEAD", nil)
	if files, err := first.FindFiles(t.Context(), "**"); err != nil || len(files) != 2 {
		t.Fatalf("initial list: %v, %v", files, err)
	}
	writeFile(t, dir, "pkg/a.go", "package pkg\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	if files, err := first.FindFiles(t.Context(), "**"); err != nil || len(files) != 3 {
		t.Fatalf("cached mutable ref: %v, %v", files, err)
	}
	b := NewGitTreeBackend(dir, base, head, nil).(*gitTreeBackend)
	if files, err := b.FindFiles(t.Context(), "**"); err != nil || len(files) != 3 {
		t.Fatalf("head: %v, %v", files, err)
	}
	if files, err := b.FindBaseFiles(t.Context(), "**"); err != nil || len(files) != 2 {
		t.Fatalf("base: %v, %v", files, err)
	}
	limited := b.withSensitive([]string{"pkg/file001.go"})
	if files, err := limited.FindFiles(t.Context(), "**"); err != nil || !slices.Equal(files, []string{"pkg/a.go", "pkg/file000.go"}) {
		t.Fatalf("sensitive path: %v, %v", files, err)
	}
	if files, err := b.FindFiles(t.Context(), "**"); err != nil || len(files) != 3 {
		t.Fatalf("original backend changed: %v, %v", files, err)
	}
}

func BenchmarkGitTreeDistinctSearch(b *testing.B) {
	dir, rev := treeCacheFixture(b, 120)
	job := new(perf.Job)
	ctx := perf.WithJob(b.Context(), job)
	b.ReportAllocs()
	for b.Loop() {
		tree := NewGitTreeBackend(dir, rev, rev, nil).(*gitTreeBackend)
		for _, glob := range []string{"**/*.go", "pkg/file11*.go"} {
			if files, err := tree.FindFiles(ctx, glob); err != nil || len(files) == 0 {
				b.Fatalf("find %q: %v, %v", glob, files, err)
			}
		}
		for _, pattern := range []string{"Example1", "Example2"} {
			if got, err := tree.Grep(ctx, GrepRequest{Pattern: pattern}); err != nil || len(got) == 0 {
				b.Fatalf("grep %q: %v, %v", pattern, got, err)
			}
		}
		if _, err := tree.ReadHead(ctx, "pkg/file011.go"); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(job.Summary().Subprocs)/float64(b.N), "git/op")
}
