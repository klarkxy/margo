package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/readlimit"
)

func sampleDiffFile(path string, oldText, newText string) *diff.File {
	return &diff.File{
		Path:    path,
		Status:  diff.StatusModified,
		Added:   1,
		Deleted: 1,
		Hunks: []*diff.Hunk{{
			BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineRemoved, Text: oldText, BaseLine: 1},
				{Kind: diff.LineAdded, Text: newText, HeadLine: 1},
			},
		}},
	}
}

func TestReadDiffSingleAndMultiplePaths(t *testing.T) {
	repoDir := t.TempDir()
	f1 := sampleDiffFile("pkg/a.go", "oldA()", "newA()")
	f2 := &diff.File{
		Path:   "pkg/added.go",
		Status: diff.StatusAdded,
		Added:  2,
		Hunks: []*diff.Hunk{{
			BaseStart: 0, BaseCount: 0, HeadStart: 1, HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, Text: "package pkg", HeadLine: 1},
				{Kind: diff.LineAdded, Text: "func Added() {}", HeadLine: 2},
			},
		}},
	}
	f3 := &diff.File{
		Path:    "pkg/gone.go",
		Status:  diff.StatusDeleted,
		Deleted: 3,
	}
	env := Env{RepoDir: repoDir, Diff: &diff.Set{Files: []*diff.File{f1, f2, f3}}}

	// Single path matches diff.NumberedFile verbatim.
	out := callTool(t, env, "read_diff", `{"paths":["pkg/a.go"]}`)
	if want := diff.NumberedFile(f1, nil); out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}

	// Multiple paths in request order (with deduplication of repeated path and backslash normalization).
	out = callTool(t, env, "read_diff", `{"paths":["pkg/gone.go","pkg\\added.go","./pkg/a.go","pkg/a.go"]}`)
	want := strings.Join([]string{
		diff.NumberedFile(f3, nil),
		diff.NumberedFile(f2, nil),
		diff.NumberedFile(f1, nil),
	}, "\n")
	if out != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}

	// Repo-absolute path is adjusted cleanly to repo-relative.
	absPath := filepath.Join(repoDir, "pkg", "a.go")
	args, _ := json.Marshal(map[string]any{"paths": []string{absPath}})
	out = callTool(t, env, "read_diff", string(args))
	if !strings.HasPrefix(out, "[adjusted: path -> pkg/a.go]\n") || !strings.Contains(out, diff.NumberedFile(f1, nil)) {
		t.Fatalf("unexpected adjusted output:\n%s", out)
	}
}

func TestReadDiffValidationAndBatchLimit(t *testing.T) {
	env := Env{Diff: &diff.Set{Files: []*diff.File{sampleDiffFile("a.go", "1", "2")}}}
	tool := findNamedTool(t, All(env), "read_diff")

	tooMany := make([]string, maxReadDiffPaths+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("f%d.go", i)
	}
	tooManyJSON, _ := json.Marshal(map[string]any{"paths": tooMany})

	for _, raw := range []string{
		`not-json`,
		`{}`,
		`{"paths":[]}`,
		string(tooManyJSON),
		`{"paths":[""]}`,
		`{"paths":["../escape.go"]}`,
		`{"paths":["a\nb.go"]}`,
		`{"paths":["a\u0000b.go"]}`,
		`{"paths":["/etc/passwd"]}`,
		`{"paths":["C:\\outside\\a.go"]}`,
	} {
		out, err := tool.Call(t.Context(), json.RawMessage(raw))
		if err == nil || out != "" {
			t.Errorf("expected error for %s, got out=%q err=%v", raw, out, err)
		}
	}
}

func TestReadDiffRenamedFiles(t *testing.T) {
	renamed := &diff.File{
		Path:    "new/b.go",
		OldPath: "old/a.go",
		Status:  diff.StatusRenamed,
		Added:   1,
		Deleted: 1,
		Hunks: []*diff.Hunk{{
			BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineRemoved, Text: "oldFn()", BaseLine: 1},
				{Kind: diff.LineAdded, Text: "newFn()", HeadLine: 1},
			},
		}},
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{renamed}}}

	want := diff.NumberedFile(renamed, nil)
	if got := callTool(t, env, "read_diff", `{"paths":["new/b.go"]}`); got != want {
		t.Fatalf("by new path:\n%s\nwant:\n%s", got, want)
	}
	if got := callTool(t, env, "read_diff", `{"paths":["old/a.go"]}`); got != want {
		t.Fatalf("by old path:\n%s\nwant:\n%s", got, want)
	}

	// When a new file replaces the old path, exact Path match takes precedence over OldPath.
	replacement := &diff.File{
		Path:   "old/a.go",
		Status: diff.StatusAdded,
		Added:  1,
		Hunks: []*diff.Hunk{{
			HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{{Kind: diff.LineAdded, Text: "brandNew()", HeadLine: 1}},
		}},
	}
	env2 := Env{Diff: &diff.Set{Files: []*diff.File{renamed, replacement}}}
	if got := callTool(t, env2, "read_diff", `{"paths":["old/a.go"]}`); got != diff.NumberedFile(replacement, nil) {
		t.Fatalf("exact path did not take precedence:\n%s", got)
	}
}

func TestReadDiffSensitiveAndDeniedPaths(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		sampleDiffFile("public/ok.go", "a", "b"),
		sampleDiffFile(".env", "SECRET=1", "SECRET=2"),
		{
			Path:    "renamed_from_env.txt",
			OldPath: ".env.local",
			Status:  diff.StatusRenamed,
			Added:   1,
			Hunks:   []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "TOKEN=xyz", HeadLine: 1}}}},
		},
		{
			Path:    "keys/id_rsa",
			OldPath: "renamed_to_key.txt",
			Status:  diff.StatusRenamed,
			Added:   1,
			Hunks:   []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "PRIVATE KEY", HeadLine: 1}}}},
		},
		{
			Path:           "marked_sensitive.txt",
			Status:         diff.StatusModified,
			ExcludedReason: sensitiveDiffReason,
			Hunks:          []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "SENSITIVE", HeadLine: 1}}}},
		},
		sampleDiffFile("custom_secret.txt", "x", "y"),
	}}
	// Intentionally omit renamed_from_env.txt and renamed_to_key.txt from SensitivePaths
	// to verify read_diff enforces old & new path checks on renames by itself.
	env := Env{Diff: set, SensitivePaths: []string{"custom_secret.txt"}}
	tool := findNamedTool(t, All(env), "read_diff")

	deniedCalls := []string{
		`{"paths":[".env"]}`,
		`{"paths":["public/ok.go",".env"]}`,
		`{"paths":["renamed_from_env.txt"]}`,
		`{"paths":[".env.local"]}`,
		`{"paths":["renamed_to_key.txt"]}`,
		`{"paths":["keys/id_rsa"]}`,
		`{"paths":["marked_sensitive.txt"]}`,
		`{"paths":["custom_secret.txt"]}`,
		`{"paths":["CUSTOM_SECRET.TXT"]}`,
		`{"paths":["public/ok.go","renamed_from_env.txt"]}`,
	}
	for _, args := range deniedCalls {
		out, err := tool.Call(t.Context(), json.RawMessage(args))
		if err == nil || !strings.Contains(err.Error(), "denied") || out != "" {
			t.Errorf("args %s: expected denied policy error with empty output, got out=%q err=%v", args, out, err)
		}
	}

	// Missing path hint must list ONLY public/ok.go and never leak any sensitive/denied path.
	hintOut := callTool(t, env, "read_diff", `{"paths":["not_in_diff.go"]}`)
	if !strings.Contains(hintOut, "public/ok.go") || !strings.Contains(hintOut, "read_file") {
		t.Fatalf("unexpected missing hint:\n%s", hintOut)
	}
	for _, leak := range []string{".env", "renamed_from_env.txt", "renamed_to_key.txt", "id_rsa", "marked_sensitive.txt", "custom_secret.txt", "SECRET", "TOKEN"} {
		if strings.Contains(hintOut, leak) {
			t.Fatalf("hint leaked sensitive token %q:\n%s", leak, hintOut)
		}
	}
}

func TestReadDiffExcludedFilesAndMissingHints(t *testing.T) {
	files := []*diff.File{
		{Path: "img.png", Status: diff.StatusModified, Binary: true},
		{Path: "gen/api.pb.go", Status: diff.StatusModified, Generated: true, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "GEN_BODY", HeadLine: 1}}}}},
		{Path: "package-lock.json", Status: diff.StatusModified, Lockfile: true, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "LOCK_BODY", HeadLine: 1}}}}},
		{Path: "huge.go", Status: diff.StatusModified, ExcludedReason: diff.ExclusionSizeLimit, Hunks: []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "HUGE_BODY", HeadLine: 1}}}}},
	}
	for i := 1; i <= 13; i++ {
		files = append(files, sampleDiffFile(fmt.Sprintf("dir/f%02d.go", i), "old", "new"))
	}
	env := Env{Diff: &diff.Set{Files: files}}

	// Excluded files never return raw hunks and report their exclusion reason.
	exclOut := callTool(t, env, "read_diff", `{"paths":["img.png","gen/api.pb.go","package-lock.json","huge.go"]}`)
	for _, want := range []string{"excluded: binary", "excluded: generated", "excluded: lockfile", "excluded: size limit"} {
		if !strings.Contains(exclOut, want) {
			t.Fatalf("missing %q in:\n%s", want, exclOut)
		}
	}
	for _, leaked := range []string{"GEN_BODY", "LOCK_BODY", "HUGE_BODY"} {
		if strings.Contains(exclOut, leaked) {
			t.Fatalf("excluded body leaked %q:\n%s", leaked, exclOut)
		}
	}

	// Missing path lists at most 10 sorted reviewable paths + "(and 3 more)" + read_file guidance.
	missOut := callTool(t, env, "read_diff", `{"paths":["dir/f01.go","outside.go"]}`)
	if !strings.Contains(missOut, "=== dir/f01.go (modified, +1 -1) ===") {
		t.Fatalf("missing found file in mixed response:\n%s", missOut)
	}
	if !strings.Contains(missOut, "Diff not found for: outside.go") ||
		!strings.Contains(missOut, "Diffs exist for: dir/f01.go, dir/f02.go, dir/f03.go, dir/f04.go, dir/f05.go, dir/f06.go, dir/f07.go, dir/f08.go, dir/f09.go, dir/f10.go (and 3 more)") ||
		!strings.Contains(missOut, "read_file") {
		t.Fatalf("unexpected not-found hint:\n%s", missOut)
	}
	for _, excluded := range []string{"img.png", "gen/api.pb.go", "package-lock.json", "huge.go", "dir/f11.go"} {
		if strings.Contains(missOut, excluded) {
			t.Fatalf("unexpected path %q in hint:\n%s", excluded, missOut)
		}
	}

	// Empty diff set gives clear read_file hint without listing anything.
	emptyOut := callTool(t, Env{}, "read_diff", `{"paths":["anything.go"]}`)
	if !strings.Contains(emptyOut, "no available file diffs") || !strings.Contains(emptyOut, "read_file") {
		t.Fatalf("unexpected empty diff hint:\n%s", emptyOut)
	}
}

func TestReadDiffOutputCapUTF8(t *testing.T) {
	f := &diff.File{
		Path:   "unicode.go",
		Status: diff.StatusAdded,
		Added:  20,
		Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: 20}},
	}
	for i := 1; i <= 20; i++ {
		f.Hunks[0].Lines = append(f.Hunks[0].Lines, diff.Line{
			Kind:     diff.LineAdded,
			HeadLine: i,
			Text:     fmt.Sprintf("line%02d := %q", i, strings.Repeat("界", 20)),
		})
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{f}}, OutputCap: 300}
	out := callTool(t, env, "read_diff", `{"paths":["unicode.go"]}`)
	if len(out) > 300 || (!strings.HasSuffix(out, "[output truncated]\n") && !strings.Contains(out, "[diff truncated for unicode.go")) || strings.Contains(out, "\ufffd") {
		t.Fatalf("bad capped output (len=%d):\n%q", len(out), out)
	}
}

type readDiffStepStreamer struct {
	handler func(llm.Request) []llm.Event
}

func (s *readDiffStepStreamer) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	events := s.handler(req)
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

func TestReadDiffOutputStorePagination(t *testing.T) {
	f := &diff.File{
		Path:   "big.go",
		Status: diff.StatusAdded,
		Added:  40,
		Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: 40}},
	}
	for i := 1; i <= 40; i++ {
		f.Hunks[0].Lines = append(f.Hunks[0].Lines, diff.Line{
			Kind:     diff.LineAdded,
			HeadLine: i,
			Text:     fmt.Sprintf("const item_%03d = %q", i, strings.Repeat("x", 40)),
		})
	}
	fullWant := diff.NumberedFile(f, nil)
	store := &agent.OutputStore{Dir: t.TempDir(), Head: "headsha"}
	defer store.Close()

	env := Env{Outputs: store, OutputCap: agent.ProgramOutputCap, Diff: &diff.Set{Files: []*diff.File{f}}}
	var collected strings.Builder
	var savedID string
	turn := 0
	client := &readDiffStepStreamer{handler: func(req llm.Request) []llm.Event {
		turn++
		if turn == 1 {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "c1", Name: "read_diff"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"paths":["big.go"]}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		last := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
		if last == nil || last.IsError {
			t.Fatalf("turn %d unexpected tool result: %+v", turn, last)
		}
		if turn == 2 {
			marker := "[read_result id="
			idx := strings.Index(last.Content, marker)
			if idx < 0 {
				t.Fatalf("expected read_result save hint, got:\n%s", last.Content)
			}
			rest := last.Content[idx+len(marker):]
			savedID, _, _ = strings.Cut(rest, " ")
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "p0", Name: "read_result"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: fmt.Sprintf(`{"id":%q,"offset":0}`, savedID)}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		var page struct {
			Body string `json:"body"`
			Next *int64 `json:"next_offset"`
		}
		if err := json.Unmarshal([]byte(last.Content), &page); err != nil {
			t.Fatalf("invalid read_result JSON %q: %v", last.Content, err)
		}
		collected.WriteString(page.Body)
		if page.Next != nil {
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: fmt.Sprintf("p%d", turn), Name: "read_result"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: fmt.Sprintf(`{"id":%q,"offset":%d}`, savedID, *page.Next)}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		}
		return []llm.Event{
			{Kind: llm.EventTextDelta, Text: "done"},
			{Kind: llm.EventDone, StopReason: "end_turn"},
		}
	}}

	res, err := agent.Run(t.Context(), client, agent.RunConfig{
		Model:         "fake",
		Tools:         All(env),
		ToolOutputCap: 600,
		MaxTurns:      30,
	}, []llm.Part{{Kind: llm.PartText, Text: "read big.go diff"}})
	if err != nil || res.Text != "done" {
		t.Fatalf("agent run failed: %+v %v", res, err)
	}
	if collected.String() != fullWant {
		t.Fatalf("reconstructed diff mismatch: got %d bytes, want %d bytes", collected.Len(), len(fullWant))
	}
}

func TestReadDiffPTCAndWorker(t *testing.T) {
	files := []*diff.File{
		sampleDiffFile("a.go", "oldA", "newA"),
		{
			Path:    "new_name.go",
			OldPath: "old_name.go",
			Status:  diff.StatusRenamed,
			Added:   1,
			Deleted: 1,
			Hunks: []*diff.Hunk{{
				BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 1,
				Lines: []diff.Line{
					{Kind: diff.LineRemoved, Text: "oldName", BaseLine: 1},
					{Kind: diff.LineAdded, Text: "newName", HeadLine: 1},
				},
			}},
		},
		{Path: "pkg.lock", Status: diff.StatusModified, Lockfile: true},
		{
			Path:    "renamed_secret.txt",
			OldPath: ".env",
			Status:  diff.StatusRenamed,
			Added:   1,
			Hunks:   []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, Text: "TOPSECRET", HeadLine: 1}}}},
		},
	}
	for i := 1; i <= 10; i++ {
		files = append(files, sampleDiffFile(fmt.Sprintf("z%02d.go", i), "x", "y"))
	}
	// Diff-only Env (no RepoDir/Snapshot) must still work for read_diff.
	env := Env{Diff: &diff.Set{Files: files}}
	host := agent.RunConfig{Tools: All(env)}.PTCHost()

	// Normal + rename-by-old-path + excluded + missing with bounded available_paths hint.
	data, err := host.Call(t.Context(), "read_diff", []byte(`{"paths":["a.go","old_name.go","pkg.lock","missing.go"]}`))
	if err != nil {
		t.Fatalf("host.Call failed: %v", err)
	}
	var page readDiffPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if len(page.Items) != 4 || page.Truncated {
		t.Fatalf("unexpected page: %+v", page)
	}
	if !page.Items[0].OK || page.Items[0].Path != "a.go" || !strings.Contains(*page.Items[0].Text, "+ newA") {
		t.Fatalf("item 0: %+v", page.Items[0])
	}
	if !page.Items[1].OK || page.Items[1].Path != "new_name.go" || page.Items[1].OldPath != "old_name.go" || page.Items[1].Status != "renamed" {
		t.Fatalf("item 1: %+v", page.Items[1])
	}
	if page.Items[2].OK || page.Items[2].Error != "excluded" || page.Items[2].Reason != "lockfile" {
		t.Fatalf("item 2: %+v", page.Items[2])
	}
	if page.Items[3].OK || page.Items[3].Error != "not_found" {
		t.Fatalf("item 3: %+v", page.Items[3])
	}
	if len(page.AvailablePaths) != readDiffHintMaxListed || page.AvailableMore != 2 || !strings.Contains(page.Hint, "read_file") {
		t.Fatalf("unexpected available hint: %+v", page)
	}
	if strings.Contains(string(data), "renamed_secret.txt") || strings.Contains(string(data), ".env") || strings.Contains(string(data), "TOPSECRET") {
		t.Fatalf("leaked denied path in PTC response: %s", data)
	}
	for _, p := range page.AvailablePaths {
		if p == "pkg.lock" || p == "renamed_secret.txt" || p == ".env" {
			t.Fatalf("leaked excluded/denied path %q in available_paths: %v", p, page.AvailablePaths)
		}
	}

	// Sensitive rename rejected by PTC host with zero data.
	for _, denied := range []string{`{"paths":["renamed_secret.txt"]}`, `{"paths":["a.go","renamed_secret.txt"]}`, `{"paths":[".env"]}`} {
		if d, err := host.Call(t.Context(), "read_diff", []byte(denied)); err == nil || d != nil {
			t.Fatalf("PTC host allowed %s: %s", denied, d)
		}
	}

	// Tight budget clips cleanly at UTF-8 boundary and never exceeds ToolOutputCap.
	wide := &diff.File{
		Path:   "wide.go",
		Status: diff.StatusAdded,
		Added:  2,
		Hunks: []*diff.Hunk{{
			HeadStart: 1, HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 1, Text: strings.Repeat("界<&", 200)},
				{Kind: diff.LineAdded, HeadLine: 2, Text: "tail"},
			},
		}},
	}
	tightHost := agent.RunConfig{Tools: All(Env{Diff: &diff.Set{Files: []*diff.File{wide}}}), ToolOutputCap: 260}.PTCHost()
	clipped, err := tightHost.Call(t.Context(), "read_diff", []byte(`{"paths":["wide.go"]}`))
	var clippedPage readDiffPage
	if err != nil || len(clipped) > 260 || json.Unmarshal(clipped, &clippedPage) != nil || !clippedPage.Truncated || len(clippedPage.Items) != 1 || !clippedPage.Items[0].Truncated || strings.Contains(*clippedPage.Items[0].Text, "\ufffd") {
		t.Fatalf("bad tight budget result (len=%d): %s err=%v", len(clipped), clipped, err)
	}

	// Impossibly small budget returns ErrReadBudget.
	tinyHost := agent.RunConfig{Tools: All(Env{Diff: &diff.Set{Files: []*diff.File{wide}}}), ToolOutputCap: 20}.PTCHost()
	if d, err := tinyHost.Call(t.Context(), "read_diff", []byte(`{"paths":["wide.go"]}`)); !errors.Is(err, agent.ErrReadBudget) || d != nil {
		t.Fatalf("expected ErrReadBudget, got data=%s err=%v", d, err)
	}

	// End-to-end ptcworker.Review running both direct read_diff and batch([{tool:'read_diff'}]).
	var review ptcworker.Review
	ctx, cancel := context.WithTimeout(readlimit.WithLimit(t.Context(), 2), 10*time.Second)
	defer cancel()
	req, _ := json.Marshal(ptc.Request{Code: `
		const d = read_diff({paths: ['a.go', 'missing.go']});
		const b = batch([{tool: 'read_diff', args: {paths: ['old_name.go']}}, {tool: 'read_diff', args: {paths: ['renamed_secret.txt']}}]);
		emit({
			a_ok: d.items[0].ok,
			a_has_new: d.items[0].text.indexOf('+ newA') >= 0,
			miss_err: d.items[1].error,
			hint_count: d.available_paths.length,
			renamed_path: b[0].items[0].path,
			denied_ok: b[1].ok
		});
	`})
	rawOut, err := review.Run(ctx, req, host)
	if errors.Is(err, ptcworker.ErrIsolation) {
		t.Skip(err)
	}
	var got ptc.Result
	if err != nil || json.Unmarshal(rawOut, &got) != nil || !got.Partial || len(got.Failed) != 1 || got.Failed[0] != "read_diff" || len(got.Emits) != 1 {
		t.Fatalf("worker run: data=%s err=%v", rawOut, err)
	}
	var emitted struct {
		AOK         bool   `json:"a_ok"`
		AHasNew     bool   `json:"a_has_new"`
		MissErr     string `json:"miss_err"`
		HintCount   int    `json:"hint_count"`
		RenamedPath string `json:"renamed_path"`
		DeniedOK    bool   `json:"denied_ok"`
	}
	if err := json.Unmarshal(got.Emits[0], &emitted); err != nil {
		t.Fatalf("unmarshal emit %s: %v", got.Emits[0], err)
	}
	if !emitted.AOK || !emitted.AHasNew || emitted.MissErr != "not_found" || emitted.HintCount != readDiffHintMaxListed || emitted.RenamedPath != "new_name.go" || emitted.DeniedOK {
		t.Fatalf("unexpected emit: %+v", emitted)
	}
}

func findNamedTool(t *testing.T, set []agent.Tool, name string) agent.Tool {
	t.Helper()
	for _, tool := range set {
		if tool.Name() == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return nil
}

func TestReadDiffBudgetPreservesTrailingFilesAndHints(t *testing.T) {
	big := &diff.File{
		Path:   "big.go",
		Status: diff.StatusAdded,
		Added:  80,
		Hunks:  []*diff.Hunk{{HeadStart: 1, HeadCount: 80}},
	}
	for i := 1; i <= 80; i++ {
		big.Hunks[0].Lines = append(big.Hunks[0].Lines, diff.Line{
			Kind:     diff.LineAdded,
			HeadLine: i,
			Text:     fmt.Sprintf("bigLine_%03d := %q", i, strings.Repeat("a", 50)),
		})
	}
	small := sampleDiffFile("small.go", "oldSmall()", "newSmall()")
	env := Env{Diff: &diff.Set{Files: []*diff.File{big, small}}, OutputCap: 900}

	out := callTool(t, env, "read_diff", `{"paths":["big.go","small.go","missing.go"]}`)
	if len(out) > 900 {
		t.Fatalf("output exceeded cap: len=%d", len(out))
	}
	if !strings.Contains(out, "[diff truncated for big.go;") {
		t.Fatalf("expected truncation guidance for big.go:\n%s", out)
	}
	if !strings.Contains(out, diff.NumberedFile(small, nil)) {
		t.Fatalf("trailing small.go was dropped or truncated:\n%s", out)
	}
	if !strings.Contains(out, "Diff not found for: missing.go") || !strings.Contains(out, "Diffs exist for: big.go, small.go") {
		t.Fatalf("missing-path hint was dropped:\n%s", out)
	}
}

func TestReadDiffPTCZeroCountsNoNaN(t *testing.T) {
	addedOnly := &diff.File{
		Path:   "added.go",
		Status: diff.StatusAdded,
		Added:  2,
		Hunks: []*diff.Hunk{{
			HeadStart: 1, HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 1, Text: "package a"},
				{Kind: diff.LineAdded, HeadLine: 2, Text: "var X = 1"},
			},
		}},
	}
	deletedOnly := &diff.File{
		Path:    "deleted.go",
		Status:  diff.StatusDeleted,
		Deleted: 3,
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{addedOnly, deletedOnly}}}
	host := agent.RunConfig{Tools: All(env)}.PTCHost()

	data, err := host.Call(t.Context(), "read_diff", []byte(`{"paths":["added.go","deleted.go"]}`))
	if err != nil {
		t.Fatalf("host.Call failed: %v", err)
	}
	if !strings.Contains(string(data), `"added":2,"deleted":0`) || !strings.Contains(string(data), `"added":0,"deleted":3`) {
		t.Fatalf("zero counts omitted from PTC JSON: %s", data)
	}

	res, failure := ptc.Run(ptc.Request{
		Code: `const r = read_diff({paths:['added.go','deleted.go']}); emit(r.items.reduce((s, x) => s + x.added + x.deleted, 0));`,
	}, func(name string, args json.RawMessage) (json.RawMessage, error) {
		return host.Call(t.Context(), name, args)
	})
	if failure != nil || len(res.Emits) != 1 || string(res.Emits[0]) != "5" {
		t.Fatalf("PTC numeric sum failed: emits=%v failure=%v", res.Emits, failure)
	}
}

func TestReadDiffSanitizesNULInReviewedFile(t *testing.T) {
	f := &diff.File{
		Path:   "nul.txt",
		Status: diff.StatusModified,
		Added:  1,
		Hunks: []*diff.Hunk{{
			HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "a\x00b"}},
		}},
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{f}}}

	native := callTool(t, env, "read_diff", `{"paths":["nul.txt"]}`)
	if strings.ContainsRune(native, 0) || !strings.Contains(native, `a\x00b`) || strings.Contains(native, "excluded:") {
		t.Fatalf("unexpected native NUL handling:\n%q", native)
	}
	missHint := callTool(t, env, "read_diff", `{"paths":["other.txt"]}`)
	if !strings.Contains(missHint, "nul.txt") {
		t.Fatalf("reviewed file with NUL should still be in available hint:\n%s", missHint)
	}

	host := agent.RunConfig{Tools: All(env)}.PTCHost()
	data, err := host.Call(t.Context(), "read_diff", []byte(`{"paths":["nul.txt"]}`))
	if err != nil || strings.Contains(string(data), `\u0000`) || !strings.Contains(string(data), `a\\x00b`) {
		t.Fatalf("unexpected PTC NUL handling: data=%s err=%v", data, err)
	}
}

func TestReadDiffNonRenamedOldPathNotAliasedButStillDenied(t *testing.T) {
	copied := &diff.File{
		Path:    "copy_dst.go",
		OldPath: "copy_src.go",
		Status:  diff.StatusModified,
		Added:   1,
		Hunks:   []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "copied()"}}}},
	}
	copiedFromSecret := &diff.File{
		Path:    "copied_from_env.txt",
		OldPath: ".env",
		Status:  diff.StatusModified,
		Added:   1,
		Hunks:   []*diff.Hunk{{HeadStart: 1, HeadCount: 1, Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "SECRET=1"}}}},
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{copied, copiedFromSecret}}}

	// Non-renamed entry's OldPath must NOT alias lookups of copy_src.go.
	out := callTool(t, env, "read_diff", `{"paths":["copy_src.go"]}`)
	if !strings.Contains(out, "Diff not found for: copy_src.go") || strings.Contains(out, "copied()") {
		t.Fatalf("non-renamed OldPath was wrongly aliased:\n%s", out)
	}
	// Requesting copy_dst.go works normally.
	out = callTool(t, env, "read_diff", `{"paths":["copy_dst.go"]}`)
	if !strings.Contains(out, "copied()") {
		t.Fatalf("copy_dst.go lookup failed:\n%s", out)
	}
	// Copy from sensitive OldPath is STILL denied on both paths.
	tool := findNamedTool(t, All(env), "read_diff")
	for _, raw := range []string{`{"paths":["copied_from_env.txt"]}`, `{"paths":[".env"]}`} {
		if got, err := tool.Call(t.Context(), json.RawMessage(raw)); err == nil || got != "" {
			t.Fatalf("expected denied error for %s, got out=%q err=%v", raw, got, err)
		}
	}
}

func TestReadDiffIndexCacheAndLazyAvailable(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		sampleDiffFile("b.go", "1", "2"),
		sampleDiffFile("a.go", "3", "4"),
	}}
	env := Env{Diff: set}.WithReadCache()
	if env.diffCache == nil {
		t.Fatal("WithReadCache should initialize diffCache")
	}
	if _, err := env.readDiff(t.Context(), []byte(`{"paths":["a.go"]}`)); err != nil {
		t.Fatal(err)
	}
	idx1 := env.diffCache.idx
	if idx1 == nil {
		t.Fatal("expected cached diffIndex after first read_diff")
	}
	if idx1.available != nil {
		t.Fatalf("available paths should not be built when no path was missing, got %v", idx1.available)
	}
	if _, err := env.readDiff(t.Context(), []byte(`{"paths":["missing.go"]}`)); err != nil {
		t.Fatal(err)
	}
	if env.diffCache.idx != idx1 {
		t.Fatal("expected subsequent read_diff to reuse cached diffIndex")
	}
	if len(idx1.available) != 2 || idx1.available[0] != "a.go" || idx1.available[1] != "b.go" {
		t.Fatalf("expected lazily sorted available paths, got %v", idx1.available)
	}
}

func TestReadDiffPTCDeduplicatesAndTinyBudgetNoEmptyClipped(t *testing.T) {
	renamed := &diff.File{
		Path:    "new.go",
		OldPath: "old.go",
		Status:  diff.StatusRenamed,
		Added:   1,
		Deleted: 1,
		Hunks: []*diff.Hunk{{
			BaseStart: 1, BaseCount: 1, HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineRemoved, Text: strings.Repeat("r", 40), BaseLine: 1},
				{Kind: diff.LineAdded, Text: strings.Repeat("a", 40), HeadLine: 1},
			},
		}},
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{renamed}}}

	// Requesting duplicate / rename alias paths deduplicates to 1 block with full budget.
	host := agent.RunConfig{Tools: All(env), ToolOutputCap: 320}.PTCHost()
	data, err := host.Call(t.Context(), "read_diff", []byte(`{"paths":["new.go","old.go","new.go"]}`))
	if err != nil {
		t.Fatalf("dedup call failed: %v", err)
	}
	var page readDiffPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if len(page.Items) != 1 || page.Truncated || page.Items[0].Truncated {
		t.Fatalf("expected single untruncated deduplicated item, got %+v", page)
	}

	// Tiny budget where envelope fits (only ~8 bytes left for text, < 20 for text_clipped):
	// must NOT set text_clipped on empty text and must NOT exceed ToolOutputCap or return ErrReadBudget.
	empty := ""
	zero := 0
	probeEnv, _ := json.Marshal(readDiffPage{
		Items: []readDiffBlock{{OK: true, Path: "new.go", OldPath: "old.go", Status: "renamed", Added: &zero, Deleted: &zero, Text: &empty}},
	})
	tinyCap := len(probeEnv) + 8
	tinyHost := agent.RunConfig{Tools: All(env), ToolOutputCap: tinyCap}.PTCHost()
	tinyData, err := tinyHost.Call(t.Context(), "read_diff", []byte(`{"paths":["new.go"]}`))
	if err != nil {
		t.Fatalf("tiny budget failed (cap=%d): %v", tinyCap, err)
	}
	if len(tinyData) > tinyCap {
		t.Fatalf("tinyData len=%d exceeded cap=%d: %s", len(tinyData), tinyCap, tinyData)
	}
	var tinyPage readDiffPage
	if err := json.Unmarshal(tinyData, &tinyPage); err != nil {
		t.Fatalf("unmarshal %s: %v", tinyData, err)
	}
	if !tinyPage.Truncated || len(tinyPage.Items) != 1 || !tinyPage.Items[0].Truncated || tinyPage.Items[0].Clipped || *tinyPage.Items[0].Text != "" {
		t.Fatalf("unexpected tiny budget page (should not set text_clipped on empty text): %+v", tinyPage)
	}
}

func TestReadDiffHugeLineBounded(t *testing.T) {
	huge := &diff.File{
		Path:   "minified.js",
		Status: diff.StatusAdded,
		Added:  1,
		Hunks: []*diff.Hunk{{
			HeadStart: 1, HeadCount: 1,
			Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: strings.Repeat("x<&界", 250000)}},
		}},
	}
	env := Env{Diff: &diff.Set{Files: []*diff.File{huge}}, OutputCap: 400}
	out := callTool(t, env, "read_diff", `{"paths":["minified.js"]}`)
	if len(out) > 400 || strings.Contains(out, "\ufffd") {
		t.Fatalf("native huge line exceeded cap or corrupted UTF-8: len=%d", len(out))
	}
	host := agent.RunConfig{Tools: All(env), ToolOutputCap: 400}.PTCHost()
	data, err := host.Call(t.Context(), "read_diff", []byte(`{"paths":["minified.js"]}`))
	if err != nil || len(data) > 400 {
		t.Fatalf("PTC huge line failed: len=%d err=%v", len(data), err)
	}
}

func TestJSONEncodedPrefixMatchesMarshal(t *testing.T) {
	samples := []string{
		"plain ascii 123",
		`"quotes"\back\n\r\t\b\f` + "\x01\x1f<>&",
		"unicode 界 \u2028 \u2029 \ufffd",
		string([]byte{'a', 0xff, 0xfe, 'b', 0xe4, 0xb8, 0x96}),
	}
	for _, s := range samples {
		marshaled, _ := json.Marshal(s)
		wantLen := len(marshaled) - 2
		prefix, gotLen, complete := jsonEncodedPrefix(s, wantLen)
		if !complete || prefix != s || gotLen != wantLen {
			t.Fatalf("full %q: got (%q, %d, %v), want (%q, %d, true)", s, prefix, gotLen, complete, s, wantLen)
		}
		for limit := 0; limit <= wantLen+2; limit++ {
			p, n, comp := jsonEncodedPrefix(s, limit)
			enc, _ := json.Marshal(p)
			actual := len(enc) - 2
			if actual != n || n > limit {
				t.Fatalf("s=%q limit=%d: got len=%d actual=%d prefix=%q", s, limit, n, actual, p)
			}
			if comp != (p == s) {
				t.Fatalf("s=%q limit=%d: complete=%v but p==s is %v", s, limit, comp, p == s)
			}
		}
	}
}
