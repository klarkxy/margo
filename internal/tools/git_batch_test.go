package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/readlimit"
)

func runTreeReads(t testing.TB, ctx context.Context, env Env, name string, paths []string) []llm.Part {
	t.Helper()
	var events []llm.Event
	for i, path := range paths {
		events = append(events,
			llm.Event{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{Index: i, ID: fmt.Sprint(i), Name: name}},
			llm.Event{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Index: i, Args: fmt.Sprintf(`{"path":%q}`, path)}},
			llm.Event{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{Index: i}})
	}
	events = append(events, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
	var results []llm.Part
	client := fakeStreamer(func(req llm.Request) []llm.Event {
		if len(req.Messages) == 1 {
			return events
		}
		results = req.Messages[len(req.Messages)-1].Parts
		return []llm.Event{{Kind: llm.EventTextDelta, Text: "done"}, {Kind: llm.EventDone, StopReason: "end_turn"}}
	})
	_, err := agent.Run(ctx, client, agent.RunConfig{Model: "fake", Tools: All(env)}, []llm.Part{{Kind: llm.PartText, Text: "check"}})
	if err != nil || len(results) != len(paths) {
		t.Fatalf("read results: %d for %d paths, %v", len(results), len(paths), err)
	}
	return results
}

func TestGitReadGroupBatchesPinnedBlobs(t *testing.T) {
	dir, base := treeCacheFixture(t, 4)
	writeFile(t, dir, "pkg/file003.go", "package pkg\nconst Changed = 30\n")
	writeFile(t, dir, "pkg/binary", "binary\x00bytes")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	sensitive := []string{"pkg/file001.go"}
	env := Env{RepoDir: dir, Base: base, SensitivePaths: sensitive, FS: NewGitTreeBackend(dir, base, head, sensitive)}.WithReadCache()
	paths := []string{"pkg/file003.go", "pkg/file000.go", "pkg/file002.go", "pkg/file000.go"}
	job := new(perf.Job)
	ctx := perf.WithJob(t.Context(), job)
	for _, name := range []string{"read_file", "read_base_file"} {
		before := job.Summary().Subprocs
		for range 2 {
			parts := runTreeReads(t, ctx, env, name, paths)
			for i, want := range []string{"Changed", "Example0", "Example2", "Example0"} {
				if name == "read_base_file" && i == 0 {
					want = "Example3"
				}
				if r := parts[i].ToolResult; r == nil || r.IsError || !strings.Contains(r.Content, want) {
					t.Fatalf("%s item %d: %+v", name, i, r)
				}
			}
		}
		if got := job.Summary().Subprocs - before; got != 2 {
			t.Fatalf("%s: %d git processes, want one ls-tree and one cat-file", name, got)
		}
	}
	// Partial success must not disclose a denied file or change individual
	// missing/binary errors. Use a fresh scope so these are all cold reads.
	env.cache = nil
	env = env.WithReadCache()
	paths = []string{"pkg/binary", "pkg/file002.go", "pkg/file001.go", "pkg/missing.go", "pkg/file003.go"}
	parts := runTreeReads(t, ctx, env, "read_file", paths)
	for i, bad := range []bool{true, false, true, true, false} {
		if r := parts[i].ToolResult; r == nil || r.IsError != bad || strings.Contains(r.Content, "Example1") {
			t.Fatalf("path %s: %+v", paths[i], r)
		}
	}
	if _, hit := env.cache.getHead("pkg/file001.go"); hit {
		t.Fatal("cached a denied file")
	}
}

func TestGitReadFilesSharedPreload(t *testing.T) {
	dir, rev := treeCacheFixture(t, 3)
	env := Env{RepoDir: dir, Base: rev, FS: NewGitTreeBackend(dir, rev, rev, nil)}.WithReadCache()
	job := new(perf.Job)
	ctx := readlimit.WithLimit(perf.WithJob(t.Context(), job), 2)
	args := json.RawMessage(`{"files":[{"path":"pkg/file002.go"},{"path":"pkg/file000.go"},{"path":"pkg/file001.go"}]}`)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			out, err := env.readFiles(ctx, args)
			if err != nil || strings.Count(out, "const Example") != 3 || strings.Index(out, "Example2") > strings.Index(out, "Example0") {
				t.Errorf("read_files: %v, %s", err, out)
			}
		})
	}
	wg.Wait()
	if n := job.Summary().Subprocs; n != 2 {
		t.Fatalf("concurrent callers used %d git processes, want 2", n)
	}
}

func TestGitBatchRejectsInvalidSiblingsAndMutableRevisions(t *testing.T) {
	dir, rev := treeCacheFixture(t, 3)
	job := new(perf.Job)
	ctx := perf.WithJob(t.Context(), job)
	for _, head := range []string{"HEAD", rev} {
		env := Env{RepoDir: dir, Base: rev, FS: NewGitTreeBackend(dir, rev, head, nil)}.WithReadCache()
		tool := All(env)[0].(simpleTool)
		valid := []json.RawMessage{json.RawMessage(`{"path":"pkg/file000.go"}`), json.RawMessage(`{"path":"pkg/file001.go"}`)}
		if head == rev {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			tool.PreloadReads(canceled, valid)
			valid[1] = json.RawMessage(`{"path":"pkg/file001.go","start_line":[]}`)
		}
		tool.PreloadReads(ctx, valid)
		if len(env.cache.head) != 0 || job.Summary().Subprocs != 0 {
			t.Fatalf("unexpected preload for %q", head)
		}
	}
}

func BenchmarkGitTreeReadGroup(b *testing.B) {
	dir, rev := treeCacheFixture(b, 16)
	for _, size := range []int{2, 8} {
		var paths []string
		var items []batchRangeItem
		for i := range size {
			path := fmt.Sprintf("pkg/file%03d.go", i)
			paths = append(paths, path)
			items = append(items, batchRangeItem{Path: path})
		}
		args, err := json.Marshal(batchRangeArgs{Files: items})
		if err != nil {
			b.Fatal(err)
		}
		for _, name := range []string{"read_file", "read_base_file", "read_files"} {
			b.Run(fmt.Sprintf("%s/%d", name, size), func(b *testing.B) {
				job := new(perf.Job)
				ctx := perf.WithJob(b.Context(), job)
				b.ReportAllocs()
				for b.Loop() {
					env := Env{RepoDir: dir, Base: rev, FS: NewGitTreeBackend(dir, rev, rev, nil)}.WithReadCache()
					if name == "read_files" {
						text, err := env.readFiles(ctx, args)
						if err != nil || strings.Count(text, "const Example") != size {
							b.Fatalf("read_files: %s, %v", text, err)
						}
					} else {
						for i, part := range runTreeReads(b, ctx, env, name, paths) {
							if r := part.ToolResult; r == nil || r.IsError || !strings.Contains(r.Content, fmt.Sprintf("const Example%d", i)) {
								b.Fatalf("read %d: %+v", i, r)
							}
						}
					}
				}
				b.ReportMetric(float64(job.Summary().Subprocs)/float64(b.N), "git/op")
			})
		}
	}
}
