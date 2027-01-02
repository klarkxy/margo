package tools

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
)

func TestReadFilesBatchCapAndReadOnly(t *testing.T) {
	dir := initRepo(t)
	line := strings.Repeat("a", 80) + "\n"
	big := strings.Repeat(line, 250) // ~20 KiB each
	writeFile(t, dir, "one.txt", big)
	writeFile(t, dir, "two.txt", big)

	env := Env{
		RepoDir:   dir,
		MainDir:   dir,
		Worktree:  true,
		OutputCap: agent.ProgramOutputCap,
		PageCap:   24 << 10,
		BatchCap:  48 << 10,
	}

	// Verify read_files is marked ReadOnly() == true so agent.scheduleCalls runs it
	// concurrently with sibling read-only tools (grep/find_files/read_file).
	var foundReadFiles bool
	for _, tool := range All(env) {
		if tool.Name() == "read_files" {
			foundReadFiles = true
			ro, ok := tool.(interface{ ReadOnly() bool })
			if !ok || !ro.ReadOnly() {
				t.Fatal("read_files must implement ReadOnly() == true")
			}
		}
	}
	if !foundReadFiles {
		t.Fatal("read_files not found in tools.All")
	}

	// With BatchCap=48 KiB and PageCap=24 KiB, reading two ~20 KiB files in one
	// read_files batch must exceed 24 KiB (no premature 24 KiB clipping) while
	// staying <= 48 KiB.
	out := callTool(t, env, "read_files", `{"files":[{"path":"one.txt"},{"path":"two.txt"}]}`)
	if len(out) <= 24<<10 {
		t.Fatalf("read_files was clipped to PageCap (len=%d <= 24 KiB); expected BatchCap=48 KiB", len(out))
	}
	if len(out) > 48<<10 {
		t.Fatalf("read_files exceeded BatchCap: %d > %d", len(out), 48<<10)
	}
}

func TestSeedGitTreeCacheAvoidsSubprocessAndHonorsSensitivePaths(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\nfunc A() {}\n")
	writeFile(t, dir, ".env", "SECRET=1\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "base")
	baseSHA := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	aOID := strings.TrimSpace(gitRun(t, dir, "rev-parse", baseSHA+":a.go"))
	envOID := strings.TrimSpace(gitRun(t, dir, "rev-parse", baseSHA+":.env"))

	backend := NewGitTreeBackend(dir, baseSHA, baseSHA, []string{".env"})
	ok := SeedGitTreeCache(backend, baseSHA, []TreeBlob{
		{Path: ".env", OID: envOID},
		{Path: "a.go", OID: aOID},
	}, 128)
	if !ok {
		t.Fatal("SeedGitTreeCache returned false")
	}

	gt := backend.(*gitTreeBackend)
	// Seeded cache must resolve a.go directly and exclude denied .env.
	files, hit := gt.env.trees.lookup(baseSHA, []string{"a.go", ".env"})
	if !hit || len(files) != 1 || files[0].path != "a.go" || files[0].oid != aOID {
		t.Fatalf("treeCache lookup = %+v (hit=%v), want only a.go", files, hit)
	}
	// ReadBase must work cleanly using the seeded OID.
	blob, err := backend.ReadBase(context.Background(), "a.go")
	if err != nil || !strings.Contains(blob.Content, "func A()") {
		t.Fatalf("ReadBase(a.go) = %+v, %v", blob, err)
	}
	// Sensitive path must still be denied.
	if _, err := backend.ReadBase(context.Background(), ".env"); err == nil {
		t.Fatal("expected sensitive .env to remain denied")
	}
}

func BenchmarkTreeCacheLookup(b *testing.B) {
	c := newTreeCache()
	rev := strings.Repeat("a", 40)
	files := make([]dependencyFile, 2000)
	for i := range files {
		files[i] = dependencyFile{
			path: fmt.Sprintf("internal/pkg%02d/file_%04d.go", i/100, i),
			oid:  strings.Repeat("b", 40),
		}
	}
	if !c.seed(rev, files, 2000*80) {
		b.Fatal("seed failed")
	}
	targets := []string{
		"internal/pkg00/file_0010.go",
		"internal/pkg10/file_1050.go",
		"internal/pkg19/file_1999.go",
	}
	b.ReportAllocs()
	for b.Loop() {
		got, ok := c.lookup(rev, targets)
		if !ok || len(got) != len(targets) {
			b.Fatalf("lookup failed: %d ok=%v", len(got), ok)
		}
	}
}

func BenchmarkReadFilesBatchCap(b *testing.B) {
	dir := b.TempDir()
	body := strings.Repeat("func example() int { return 42 }\n", 300)
	var items []string
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("f%d.go", i)
		writeFile(b, dir, name, body)
		items = append(items, fmt.Sprintf(`{"path":%q}`, name))
	}
	args := []byte(fmt.Sprintf(`{"files":[%s]}`, strings.Join(items, ",")))
	env := Env{
		RepoDir:   dir,
		MainDir:   dir,
		Worktree:  true,
		OutputCap: agent.ProgramOutputCap,
		PageCap:   24 << 10,
		BatchCap:  48 << 10,
	}.WithReadCache()
	b.ReportAllocs()
	for b.Loop() {
		out, err := env.readFiles(context.Background(), args)
		if err != nil || len(out) == 0 || len(out) > 48<<10 {
			b.Fatalf("readFiles: len=%d err=%v", len(out), err)
		}
	}
}
