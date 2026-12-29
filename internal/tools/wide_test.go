package tools

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/layerfs"
)

func TestWideReadRetainsLongLinesAndRespectsProgramCap(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}
	text := strings.Repeat("a", 100000) + "tail"
	writeFile(t, dir, "wide.txt", text)
	out := callTool(t, env, "read_file", `{"path":"wide.txt"}`)
	if !strings.Contains(out, text) {
		t.Fatal("long line cut before agent output processing")
	}
	batch := callTool(t, env, "read_files", `{"files":[{"path":"wide.txt"}]}`)
	if !strings.Contains(batch, text) {
		t.Fatal("batch clipped long lines before compaction")
	}
	writeFile(t, dir, "many.txt", strings.Repeat(text+"\n", 90))
	out = callTool(t, env, "read_file", `{"path":"many.txt"}`)
	if len(out) > 8<<20 || len(out) < 8<<20-len(text)-256 || !strings.Contains(out, "Use start_line=84 to continue.") {
		t.Fatalf("unexpected page: %d bytes, tail %q", len(out), out[max(0, len(out)-100):])
	}
}

func TestReadFilesSharedMaterializationBudget(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}.WithReadCache()
	writeFile(t, dir, "big.txt", strings.Repeat(strings.Repeat("x", 8192)+"\n", 1024))
	if _, err := env.readFile(t.Context(), json.RawMessage(`{"path":"big.txt","end_line":1}`)); err != nil {
		t.Fatal(err)
	}
	items := make([]string, 16)
	for i := range items {
		items[i] = `{"path":"big.txt"}`
	}
	measure := func(count int) uint64 {
		args := json.RawMessage(`{"files":[` + strings.Join(items[:count], ",") + `]}`)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out, err := env.readFiles(t.Context(), args)
		runtime.ReadMemStats(&after)
		if err != nil || len(out) > 8<<20 || len(out) < 7<<20 || strings.Count(out, "Use start_line=") != count {
			t.Fatalf("%d ranges: batch bytes=%d err=%v", count, len(out), err)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	single, batch := measure(1), measure(16)
	if batch >= 128<<20 || batch > 2*single {
		t.Fatalf("allocated bytes for one range=%d, sixteen ranges=%d", single, batch)
	}
}

func TestReadFilesSparseOutlineSharesBudget(t *testing.T) {
	dir := t.TempDir()
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}
	writeFile(t, dir, "body.txt", strings.Repeat(strings.Repeat("x", 8191)+"\n", 768))
	writeFile(t, dir, "sparse.go", strings.Repeat("//"+strings.Repeat("x", 8189)+"\n", 768)+"func Last() {}\n")
	out := callTool(t, env, "read_files", `{"files":[{"path":"body.txt"},{"path":"sparse.go","outline":true}]}`)
	if len(out) > 8<<20 || !strings.Contains(out, "body.txt (lines 1-768 of 768)") || !strings.Contains(out, "  769  func Last() {}") || strings.Contains(out, "Output capped") {
		t.Fatalf("sparse outline starved a sibling (%d bytes)", len(out))
	}
}

func TestReadFilesFoldedBudget(t *testing.T) {
	dir := t.TempDir()
	line := strings.Repeat("x", 8191)
	writeFile(t, dir, "body", strings.Repeat(line+"\n", 1008))
	writeFile(t, dir, "fold", strings.Repeat(line+"\n", 24))
	visible := map[int]string{}
	for i := 1; i <= 24; i++ {
		visible[i] = line
	}
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, VisibleHead: map[string]map[int]string{"fold": visible}}
	out := callTool(t, env, "read_files", `{"files":[{"path":"body"},{"path":"fold"}]}`)
	if len(out) > 8<<20 || !strings.Contains(out, "body (lines 1-1008 of 1008)") || !strings.Contains(out, "[Same as diff: head lines 1-24]") || strings.Contains(out, "Output capped") {
		t.Fatalf("unnecessary pagination (%d bytes)", len(out))
	}
}

func TestReadFilesOversizeBoundary(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "first", strings.Repeat("x", 524150))
	writeFile(t, dir, "other", strings.Repeat(strings.Repeat("y", 8192)+"\n", 80))
	args := `{"files":[{"path":"first"}` + strings.Repeat(`,{"path":"other"}`, 15) + `]}`
	out := callTool(t, Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}, "read_files", args)
	windows := agent.BatchHeadReadWindows(json.RawMessage(args), out)
	if len(windows) != 16 || strings.Contains(out, "exceeds output limit") {
		t.Fatalf("fitting first line lost: %d windows", len(windows))
	}
	writeFile(t, dir, "first", strings.Repeat("界", 180000))
	out = callTool(t, Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}, "read_files", args)
	windows = agent.BatchHeadReadWindows(json.RawMessage(args), out)
	if !utf8.ValidString(out) || len(out) > 8<<20 || len(windows) != 15 || !strings.Contains(out, "\n=== [2/16] ===\n") {
		t.Fatalf("%d windows, %d bytes", len(windows), len(out))
	}
}

func TestReadFilesExactBatchBoundary(t *testing.T) {
	dir := t.TempDir()
	line := strings.Repeat("f", 8191)
	writeFile(t, dir, "fold", strings.Repeat(line+"\n", 24))
	visible := map[int]string{}
	for i := 1; i <= 24; i++ {
		visible[i] = line
	}
	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, VisibleHead: map[string]map[int]string{"fold": visible}}
	for _, folds := range []int{1, 3} {
		args := `{"files":[` + strings.Repeat(`{"path":"fold"},`, folds) + `{"path":"body"}]}`
		var prefix strings.Builder
		for i := 1; i <= folds; i++ {
			fmt.Fprintf(&prefix, "=== [%d/%d] ===\nfold (lines 1-24 of 24)\n[Same as diff: head lines 1-24]\n(End of file - total 24 lines)\n", i, folds+1)
		}
		fmt.Fprintf(&prefix, "=== [%d/%d] ===\nbody (lines 1-10 of 10)\n", folds+1, folds+1)
		const footer = "(End of file - total 10 lines)\n"
		for _, delta := range []int{-8, 0, 1, 2} {
			target := (8 << 20) + delta
			bytes := target - prefix.Len() - len(footer) - 10*8
			body := strings.Repeat(strings.Repeat("x", bytes/10)+"\n", 9) + strings.Repeat("y", bytes/10+bytes%10) + "\n"
			writeFile(t, dir, "body", body)
			out := callTool(t, env, "read_files", args)
			if !strings.HasPrefix(out, prefix.String()[:strings.LastIndex(prefix.String(), "body (")]) || len(out) > 8<<20 || (delta <= 0 && (len(out) != target || !strings.HasSuffix(out, footer))) || strings.Contains(out, "Output capped") != (delta > 0) {
				t.Errorf("folds=%d delta=%d got %d bytes, tail %q", folds, delta, len(out), out[max(0, len(out)-90):])
			}
		}
	}
}

func TestReadFilesExactPartialError(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", strings.Repeat("界", 200000))
	writeFile(t, dir, "b", "ok\n")
	args := `{"files":[{"path":"a"},{"path":"missing"},{"path":"b"}]}`
	out := callTool(t, Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap}, "read_files", args)
	windows := agent.BatchHeadReadWindows(json.RawMessage(args), out)
	if !utf8.ValidString(out) || !strings.Contains(out, "[error:") || len(windows) != 2 || windows[0].Path != "a" || windows[1].Path != "b" {
		t.Fatal("partial failure lost successful windows")
	}
}

func TestReadFilesExactWaterFill(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "one.go", "package demo\nfunc F() {}\n")
	writeFile(t, dir, "empty", "")
	writeFile(t, dir, "large", strings.Repeat(strings.Repeat("z", 120)+"\n", 80))
	args := `{"files":[{"path":"large"},{"path":"one.go","outline":true},{"path":"empty"},{"path":"large"}]}`
	env := Env{RepoDir: dir, Worktree: true, OutputCap: 100000}
	full := callTool(t, env, "read_files", args)
	env.OutputCap = len(full)
	if got := callTool(t, env, "read_files", args); got != full {
		t.Fatalf("exact fit lost bytes: %d vs %d", len(got), len(full))
	}
	env.OutputCap = 4096
	got := callTool(t, env, "read_files", args)
	windows := agent.BatchHeadReadWindows(json.RawMessage(args), got)
	if len(got) > 4096 || len(windows) != 2 || windows[0].Last != windows[1].Last || strings.Count(got, "Use start_line=") != 2 || !strings.Contains(got, "func F() {}") || !strings.Contains(got, "empty (0 lines)") {
		t.Fatalf("unfair split: %d windows, %d bytes", len(windows), len(got))
	}
}

func TestSingleReadExactBoundary(t *testing.T) {
	dir := initRepo(t)
	const limit = 8 << 20
	const footer = "(End of file - total 2 lines)\n"
	tail := strings.Repeat("界", 64) + "end"
	for _, base := range []bool{true, false} {
		tool, prefix := "read_file", ""
		if base {
			tool, prefix = "read_base_file", "base version of "
		}
		for _, delta := range []int{-1, 0, 1} {
			name := fmt.Sprintf("file%d.txt", delta)
			header := prefix + name + " (lines 1-2 of 2)\n    1  "
			last := "\n    2  " + tail + "\n" + footer
			line := strings.Repeat("x", limit+delta-len(header)-len(last))
			writeFile(t, dir, name, line+"\n"+tail+"\n")
		}
		if base {
			gitRun(t, dir, "add", "-A")
			gitRun(t, dir, "commit", "-m", "base")
		}
		env := Env{RepoDir: dir, MainDir: dir, Base: "HEAD", Worktree: true, OutputCap: limit}.WithReadCache()
		for _, delta := range []int{-1, 0, 1} {
			name := fmt.Sprintf("file%d.txt", delta)
			got := callTool(t, env, tool, fmt.Sprintf(`{"path":%q}`, name))
			if len(got) > limit || !utf8.ValidString(got) {
				t.Fatalf("%s delta=%d invalid output", tool, delta)
			}
			if delta <= 0 {
				if len(got) != limit+delta || !strings.HasSuffix(got, "\n    2  "+tail+"\n"+footer) || !strings.HasPrefix(got, prefix+name+" (lines 1-2 of 2)\n") {
					t.Errorf("%s delta=%d lost complete output (%d bytes)", tool, delta, len(got))
				}
			} else if !strings.Contains(got, "start_line=2") || strings.Contains(got, footer) {
				t.Errorf("%s missing continuation", tool)
			} else {
				next := callTool(t, env, tool, fmt.Sprintf(`{"path":%q,"start_line":2}`, name))
				if next != prefix+name+" (lines 2-2 of 2)\n    2  "+tail+"\n"+footer {
					t.Errorf("%s lost trailing line", tool)
				}
			}
		}
	}
}

func TestSingleReadPageBoundary(t *testing.T) {
	dir := initRepo(t)
	const limit = 8 << 20
	const footer = "Output capped. Showing lines 1-1 of 2. Use start_line=2 to continue.\n"
	tail := strings.Repeat("y", 4096)
	for _, tool := range []string{"read_base_file", "read_file"} {
		prefix := ""
		if tool == "read_base_file" {
			prefix = "base version of "
		}
		for _, room := range []int{100, len(footer), 68, -10} {
			name := fmt.Sprintf("page%d.txt", room)
			header := prefix + name + " (lines 1-1 of 2)\n    1  "
			line := strings.Repeat("x", limit-room-len(header)-1-len("界")) + "界"
			writeFile(t, dir, name, line+"\n"+tail+"\n")
			if tool == "read_base_file" {
				gitRun(t, dir, "add", name)
				gitRun(t, dir, "commit", "-m", "base page")
			}
			env := Env{RepoDir: dir, MainDir: dir, Base: "HEAD", Worktree: true, OutputCap: limit}.WithReadCache()
			args := fmt.Sprintf(`{"path":%q}`, name)
			got := callTool(t, env, tool, args)
			if len(got) > limit || !utf8.ValidString(got) {
				t.Fatalf("%s room %d: invalid page", tool, room)
			}
			if room >= len(footer) {
				if got != header+line+"\n"+footer {
					t.Errorf("%s room %d lost numbered first line (%d bytes)", tool, room, len(got))
				}
			} else if room == 68 {
				if got != header+line+"\nUse start_line=2 to continue.\n" {
					t.Errorf("%s lost complete line with short hint", tool)
				}
			} else if !strings.Contains(got, "exceeds output limit; use start_line=2") {
				t.Errorf("%s missing oversized continuation", tool)
			}
			if tool == "read_file" {
				path, lo, hi, ok := agent.HeadReadWindow(json.RawMessage(args), got)
				if ok != (room >= 68) || ok && (path != name || lo != 1 || hi != 1) {
					t.Errorf("room %d: wrong evidence window", room)
				}
			}
			next := callTool(t, env, tool, fmt.Sprintf(`{"path":%q,"start_line":2}`, name))
			if next != prefix+name+" (lines 2-2 of 2)\n    2  "+tail+"\n(End of file - total 2 lines)\n" {
				t.Errorf("%s room %d lost second page", tool, room)
			}
		}
	}
}

func TestOversizeDependencyProvenance(t *testing.T) {
	dir := initRepo(t)
	main := t.TempDir()
	const rel = "node_modules/pkg/index.js"
	text := strings.Repeat("x", (8<<20)+512) + "\ntail\n"
	writeFile(t, dir, rel, text)
	gitRun(t, dir, "add", "-f", rel)
	gitRun(t, dir, "commit", "-m", "dependency")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "rm", "-f", rel)
	gitRun(t, dir, "commit", "-m", "remove dependency")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	writeFile(t, main, rel, text)
	for _, local := range []bool{false, true} {
		env := Env{RepoDir: dir, MainDir: main, Base: base, OutputCap: agent.ProgramOutputCap}.WithReadCache()
		origin := "[dependency fallback: committed base " + base + "]"
		if local {
			origin = "[dependency fallback: local installation]"
			snap := &layerfs.Snapshot{Backend: "layerfs-strict", GitDir: dir, BaseSHA: base, HeadSHA: head, Base: "base", Head: "head", Client: layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "NotFound"} })}
			env.FS = NewLayerFSBackend(snap, nil, main, nil)
		}
		for _, name := range []string{"read_file", "read_files"} {
			args := `{"path":"node_modules/pkg/index.js","start_line":0}`
			if name == "read_files" {
				args = `{"files":[` + args + `]}`
			}
			out := callTool(t, env, name, args)
			if len(out) > 8<<20 || !utf8.ValidString(out) || !strings.Contains(out, "[adjusted: start_line 0 -> 1]\n") || !strings.Contains(out, origin+"\n    1  x") || !strings.Contains(out, "exceeds output limit; use start_line=2") {
				t.Errorf("%s local=%t: %q", name, local, out[:min(240, len(out))])
			}
			if _, _, _, ok := agent.HeadReadWindow(json.RawMessage(args), out); ok || len(agent.BatchHeadReadWindows(json.RawMessage(args), out)) != 0 {
				t.Fatal("fragment recorded as evidence")
			}
		}
	}
}

func TestPageCapEnablesWaterFillAndClipLineOverProgramOutputCap(t *testing.T) {
	dir := t.TempDir()
	longLine := strings.Repeat("a", 3000) + "\n"
	writeFile(t, dir, "long.txt", longLine)
	var big strings.Builder
	for i := 1; i <= 500; i++ {
		fmt.Fprintf(&big, "line %03d body text for page cap test\n", i)
	}
	writeFile(t, dir, "big.txt", big.String())
	writeFile(t, dir, "small.txt", "small\n")

	env := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, PageCap: 4096}

	// Single read with PageCap > 0 re-enables clipLine and 350-line default cap.
	longOut := callTool(t, env, "read_file", `{"path":"long.txt"}`)
	if !strings.Contains(longOut, "... (line truncated to 2000 chars)") {
		t.Fatalf("expected clipLine with PageCap > 0, got %d bytes", len(longOut))
	}
	bigOut := callTool(t, Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, PageCap: 64 << 10}, "read_file", `{"path":"big.txt"}`)
	if !strings.HasPrefix(bigOut, "big.txt (lines 1-350 of 500)\n") {
		t.Fatalf("expected default 350-line window with PageCap > 0, got %q", strings.SplitN(bigOut, "\n", 2)[0])
	}

	// Batch read_files water-fills within PageCap even when OutputCap == ProgramOutputCap.
	batchOut := callTool(t, env, "read_files", `{"files":[{"path":"big.txt"},{"path":"small.txt"}]}`)
	if len(batchOut) > 4096 {
		t.Fatalf("read_files exceeded PageCap: %d > 4096", len(batchOut))
	}
	if !strings.Contains(batchOut, "=== [2/2] ===\nsmall.txt (lines 1-1 of 1)\n    1  small\n") {
		t.Fatalf("small file starved under PageCap water-fill:\n%s", batchOut)
	}
	if !strings.Contains(batchOut, "Output capped. Showing lines 1-") {
		t.Fatalf("expected clean continuation hint for capped sibling:\n%s", batchOut)
	}

	// With OutputStore attached, a single line exceeding PageCap falls back to rawCap so
	// agent.modelOutput can save the complete line to OutputStore while capping inline output.
	hugeLine := strings.Repeat("z", 30000) + "TAIL\n"
	writeFile(t, dir, "huge_line.go", "package p\n"+hugeLine)
	store := &agent.OutputStore{Dir: t.TempDir()}
	defer store.Close()
	withStore := Env{RepoDir: dir, Worktree: true, OutputCap: agent.ProgramOutputCap, PageCap: 24 << 10, Outputs: store}
	gotHuge := callTool(t, withStore, "read_file", `{"path":"huge_line.go","start_line":2}`)
	if !strings.Contains(gotHuge, "TAIL") {
		t.Fatalf("expected oversize single line to preserve full line for OutputStore fallback, got %d bytes", len(gotHuge))
	}
	// Normal long lines <= PageCap remain clipped even when OutputStore is attached.
	gotMed := callTool(t, withStore, "read_file", `{"path":"long.txt"}`)
	if !strings.Contains(gotMed, "... (line truncated to 2000 chars)") {
		t.Fatalf("expected <= PageCap long line to remain clipped, got %d bytes", len(gotMed))
	}
}
