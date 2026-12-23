package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/layerfs"
)

func TestCenterGrepSnippetBoundsAndUTF8(t *testing.T) {
	short := "func helper() { return 42 }"
	if got, col, clipped := centerGrepSnippet(short, 6, 6, maxGrepSnippetBytes); got != short || col != 6 || clipped {
		t.Fatalf("short line modified: got=%q col=%d clipped=%v", got, col, clipped)
	}

	// Hit past column 2000 on a long minified line stays centered and visible.
	prefix := strings.Repeat("a", 2400)
	suffix := strings.Repeat("b", 2400)
	line := prefix + "NEEDLE_TOKEN" + suffix
	col := len(prefix) + 1
	got, newCol, clipped := centerGrepSnippet(line, col, len("NEEDLE_TOKEN"), maxGrepSnippetBytes)
	if !clipped {
		t.Fatal("expected long line to be clipped")
	}
	if len(got) > maxGrepSnippetBytes {
		t.Fatalf("snippet length %d exceeds max %d", len(got), maxGrepSnippetBytes)
	}
	if !strings.HasPrefix(got, grepEllipsis) || !strings.HasSuffix(got, grepEllipsis) {
		t.Fatalf("expected ellipses on both ends, got %q", got)
	}
	if !strings.Contains(got, "NEEDLE_TOKEN") {
		t.Fatalf("centered snippet lost the match: %q", got)
	}
	if newCol <= 0 || !strings.HasPrefix(got[newCol-1:], "NEEDLE_TOKEN") {
		t.Fatalf("updated column %d does not point to match in %q", newCol, got)
	}

	// Hit near the end of a long line only clips the left side.
	endLine := strings.Repeat("x", 3000) + "TAIL_HIT"
	endGot, _, endClipped := centerGrepSnippet(endLine, 3001, len("TAIL_HIT"), maxGrepSnippetBytes)
	if !endClipped || len(endGot) > maxGrepSnippetBytes || !strings.HasPrefix(endGot, grepEllipsis) || strings.HasSuffix(endGot, grepEllipsis) || !strings.HasSuffix(endGot, "TAIL_HIT") {
		t.Fatalf("unexpected end snippet: %q (len=%d)", endGot, len(endGot))
	}

	// Hit near the start of a long line only clips the right side.
	startLine := "HEAD_HIT" + strings.Repeat("y", 3000)
	startGot, _, startClipped := centerGrepSnippet(startLine, 1, len("HEAD_HIT"), maxGrepSnippetBytes)
	if !startClipped || len(startGot) > maxGrepSnippetBytes || strings.HasPrefix(startGot, grepEllipsis) || !strings.HasSuffix(startGot, grepEllipsis) || !strings.HasPrefix(startGot, "HEAD_HIT") {
		t.Fatalf("unexpected start snippet: %q (len=%d)", startGot, len(startGot))
	}

	// Multi-byte UTF-8 characters on both sides never split runes.
	utfLine := strings.Repeat("界", 900) + "命中目标" + strings.Repeat("语", 900)
	utfCol := strings.Index(utfLine, "命中目标") + 1
	for _, limit := range []int{512, 64, 17, 16, 15, 7, 5, 3} {
		snippet, _, ok := centerGrepSnippet(utfLine, utfCol, len("命中目标"), limit)
		if !ok {
			t.Fatalf("limit=%d expected clipped", limit)
		}
		if len(snippet) > limit {
			t.Fatalf("limit=%d exceeded: len=%d", limit, len(snippet))
		}
		if !utf8.ValidString(snippet) {
			t.Fatalf("limit=%d produced invalid UTF-8: %q", limit, snippet)
		}
		if limit >= 64 && !strings.Contains(snippet, "命中目标") {
			t.Fatalf("limit=%d lost UTF-8 match: %q", limit, snippet)
		}
	}
}

func TestGrepCentersLongMinifiedLinePastColumn2000(t *testing.T) {
	dir := initRepo(t)
	minified := strings.Repeat("a=1;", 700) + "secretTargetCall(42)" + strings.Repeat(";b=2", 700)
	writeFile(t, dir, "bundle.min.js", minified+"\n")
	writeFile(t, dir, "short.js", "const x = secretTargetCall(7)\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")

	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"secretTargetCall"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "bundle.min.js:1:...") || !strings.Contains(out, "secretTargetCall(42)") {
		t.Fatalf("minified hit past col 2000 was not centered/visible:\n%s", out)
	}
	if !strings.Contains(out, grepSnippetNote) {
		t.Fatalf("missing centered-snippet note:\n%s", out)
	}
	if !strings.Contains(out, "short.js:1:const x = secretTargetCall(7)\n") {
		t.Fatalf("ordinary short line formatting changed:\n%s", out)
	}

	// Short-only matches must not emit the long-line excerpt note.
	shortOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"secretTargetCall","glob":"short.js"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(shortOut, grepSnippetNote) || strings.Contains(shortOut, "...") {
		t.Fatalf("short-line search unexpectedly excerpted:\n%s", shortOut)
	}
	if !strings.Contains(shortOut, "short.js:1:const x = secretTargetCall(7)\n") {
		t.Fatalf("short-line match missing:\n%s", shortOut)
	}

	// Even with a very small OutputCap, oversize-match fallback stays centered on the hit.
	tight := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 320}
	tightOut, err := tight.grep(context.Background(), json.RawMessage(`{"pattern":"secretTargetCall","glob":"bundle.min.js"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tightOut) > tight.cap() {
		t.Fatalf("tight output exceeded cap %d: %d", tight.cap(), len(tightOut))
	}
	if !strings.Contains(tightOut, "secretTargetCall(42)") {
		t.Fatalf("tight oversize fallback lost match past col 2000:\n%s", tightOut)
	}
}

func TestGrepCenteredWindowOnDependencyAndLayerFSBackends(t *testing.T) {
	// Dependency grep path (vendor/ without git grep).
	dir := initRepo(t)
	longLine := strings.Repeat("界", 800) + "targetDepSymbol" + strings.Repeat("语", 800)
	writeFile(t, dir, "vendor/pkg/min.js", longLine+"\n")
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	depOut, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"targetDepSymbol","glob":"vendor/**/*.js"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(depOut) || !strings.Contains(depOut, "targetDepSymbol") || !strings.Contains(depOut, grepSnippetNote) {
		t.Fatalf("dependency grep did not center long UTF-8 line:\n%s", depOut)
	}

	// LayerFS backend (returns line text without --column; regex fallback locates match).
	itemJSON, err := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"path": "/bundle.min.js", "line": 1, "text": longLine, "context": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stub := layerStub(func(a []string) (string, error) {
		return string(itemJSON), nil
	})
	layerEnv := Env{
		Snapshot: &layerfs.Snapshot{Backend: "layerfs-strict", Client: stub, Base: "main", Head: "dev", BaseSHA: "aaaa", HeadSHA: "bbbb"},
	}
	layerOut, err := layerEnv.grep(context.Background(), json.RawMessage(`{"pattern":"targetDepSymbol"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(layerOut) || !strings.Contains(layerOut, "targetDepSymbol") || !strings.Contains(layerOut, grepSnippetNote) {
		t.Fatalf("layerfs grep did not center long line via regex fallback:\n%s", layerOut)
	}
}

func TestSearchJSONCentersOversizeMatchPastColumn2000(t *testing.T) {
	root := t.TempDir()
	env := Env{RepoDir: root, MainDir: root, Worktree: true, OutputCap: 240}
	longLine := strings.Repeat("x", 2500) + "DEEP_PTC_MATCH" + strings.Repeat("y", 2500)
	writeFile(t, root, "vendor/min.js", longLine+"\n")

	data, err := env.searchJSON(context.Background(), "grep", json.RawMessage(`{"glob":"vendor/*.js","pattern":"DEEP_PTC_MATCH"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > env.cap() {
		t.Fatalf("searchJSON exceeded cap %d: %d", env.cap(), len(data))
	}
	var page struct {
		Items []searchItem `json:"items"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Text == nil || !page.Items[0].TextClipped {
		t.Fatalf("unexpected clipped item: %+v", page.Items)
	}
	if !strings.Contains(*page.Items[0].Text, "DEEP_PTC_MATCH") {
		t.Fatalf("PTC clipped JSON text lost deep match: %q", *page.Items[0].Text)
	}
}

func TestGrepNoMatchAndInvalidRegexGuidance(t *testing.T) {
	dir := grepRepo(t)
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}

	for _, mode := range []string{"content", "files", "count"} {
		out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"NO_SUCH_SYMBOL","glob":"a.txt","mode":"`+mode+`"}`))
		if err != nil {
			t.Fatalf("mode=%s: %v", mode, err)
		}
		if !strings.Contains(out, "No matches found.") || !strings.Contains(out, "ignore_case=true") || !strings.Contains(out, "broaden or omit glob") {
			t.Fatalf("mode=%s missing actionable no-match guidance: %q", mode, out)
		}
	}

	// Case-insensitive search without glob should not suggest already-set options.
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"NO_SUCH_SYMBOL","ignore_case":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "ignore_case=true") || strings.Contains(out, "glob") || !strings.Contains(out, "escape regex metacharacters") {
		t.Fatalf("unexpected no-match tip for ignore_case without glob: %q", out)
	}

	// Invalid regex on git grep backend provides extended-regex escaping guidance.
	_, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"foo("}`))
	if err == nil {
		t.Fatal("expected invalid regex error from git grep")
	}
	if !strings.Contains(err.Error(), "invalid regular expression") || !strings.Contains(err.Error(), "escape literal metacharacters") {
		t.Fatalf("expected invalid regex guidance, got: %v", err)
	}

	// Invalid regex on dependency grep backend also provides guidance.
	_, err = env.grep(context.Background(), json.RawMessage(`{"pattern":"[unclosed","glob":"vendor/**/*.go"}`))
	if err == nil {
		t.Fatal("expected invalid regex error from dependency grep")
	}
	if !strings.Contains(err.Error(), "invalid regular expression") || !strings.Contains(err.Error(), "escape literal metacharacters") {
		t.Fatalf("expected dependency invalid regex guidance, got: %v", err)
	}
}

func TestGrepEndOfLineZeroWidthMatchAndValidUFFFDBoundary(t *testing.T) {
	// Finding #6: zero-width end-of-line match ($) produces col == len(text)+1 and must not panic.
	longLine := strings.Repeat("a", 2500) + "TAIL_END"
	for _, limit := range []int{512, 64, 6, 4} {
		snippet, _, clipped := centerGrepSnippet(longLine, len(longLine)+1, 0, limit)
		if !clipped || len(snippet) > limit || !utf8.ValidString(snippet) {
			t.Fatalf("centerGrepSnippet($, limit=%d) bad: len=%d valid=%v %q", limit, len(snippet), utf8.ValidString(snippet), snippet)
		}
	}
	jsonSlice := centeredJSONSlice(longLine, len(longLine), 0, 80)
	if len(jsonSlice) > 80 || !utf8.ValidString(jsonSlice) || !strings.HasSuffix(jsonSlice, "TAIL_END") {
		t.Fatalf("centeredJSONSlice($) bad: %q", jsonSlice)
	}

	dir := initRepo(t)
	writeFile(t, dir, "long.txt", longLine+"\n")
	writeFile(t, dir, "vendor/long.txt", longLine+"\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "initial")

	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	out, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"$","glob":"long.txt"}`))
	if err != nil {
		t.Fatalf("native grep '$' failed: %v", err)
	}
	if !strings.Contains(out, "TAIL_END") {
		t.Fatalf("native grep '$' lost line tail: %q", out)
	}

	tight := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: 200}
	data, err := tight.searchJSON(context.Background(), "grep", json.RawMessage(`{"pattern":"$","glob":"vendor/long.txt"}`))
	if err != nil || len(data) > tight.cap() {
		t.Fatalf("PTC searchJSON '$' failed: len=%d err=%v", len(data), err)
	}

	// Finding #7: legitimate 3-byte U+FFFD (\xef\xbf\xbd) at snippet boundary must not split into invalid UTF-8.
	fffdLine := strings.Repeat("\uFFFD", 400) + "HIT" + strings.Repeat("\uFFFD", 400)
	col := strings.Index(fffdLine, "HIT") + 1
	for _, limit := range []int{512, 511, 510, 65, 64, 63, 19, 18, 17} {
		snippet, _, ok := centerGrepSnippet(fffdLine, col, 3, limit)
		if !ok || len(snippet) > limit || !utf8.ValidString(snippet) {
			t.Fatalf("U+FFFD limit=%d produced invalid UTF-8 or overrun: len=%d valid=%v %x", limit, len(snippet), utf8.ValidString(snippet), snippet)
		}
	}
}

func TestGrepLongestMatchAlignsWithPOSIXEREAndInlineIgnoreCase(t *testing.T) {
	// Finding #13: re.Longest() + full-line matching aligns with POSIX ERE.
	re := compileGrepRegex("foo|foobar", false)
	if col, n := locateGrepMatch(re, "xx foobar yy", 4); col != 4 || n != 6 {
		t.Fatalf("expected longest match (4, 6), got (%d, %d)", col, n)
	}
	anchored := compileGrepRegex("^foo", false)
	if col, n := locateGrepMatch(anchored, "bar foo", 5); col != 5 || n != 0 {
		t.Fatalf("anchored mismatch should fall back to matchLen=0, got (%d, %d)", col, n)
	}

	// Finding #15: inline (?i) suppresses redundant ignore_case=true hint, while (?-i) keeps it.
	if hint := grepNoMatchHint(grepOptions{pattern: "(?i)missing"}); strings.Contains(hint, "ignore_case=true") {
		t.Fatalf("inline (?i) should suppress ignore_case tip: %q", hint)
	}
	if hint := grepNoMatchHint(grepOptions{pattern: "(?mi)missing"}); strings.Contains(hint, "ignore_case=true") {
		t.Fatalf("inline (?mi) should suppress ignore_case tip: %q", hint)
	}
	if hint := grepNoMatchHint(grepOptions{pattern: "(?-i)missing"}); !strings.Contains(hint, "ignore_case=true") {
		t.Fatalf("negated (?-i) should keep ignore_case tip: %q", hint)
	}
}

func TestGrepLayerFSUnlocatedFallbackAndRegexInvalidInput(t *testing.T) {
	// Finding #8: LayerFS strict mode with unlocatable long-line match surfaces unlocated note.
	longLine := strings.Repeat("x", 1500) + "deep" + strings.Repeat("y", 1500)
	itemJSON, err := json.Marshal(map[string]any{
		"items": []map[string]any{
			{"path": "/bundle.min.js", "line": 1, "text": longLine, "context": false},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stub := layerStub(func([]string) (string, error) { return string(itemJSON), nil })
	strictEnv := Env{
		Snapshot: &layerfs.Snapshot{Backend: "layerfs-strict", Client: stub, Base: "main", Head: "dev", BaseSHA: "aaaa", HeadSHA: "bbbb"},
	}
	// Pattern with backreference that Go RE2 cannot compile, so column remains 0 in strict mode.
	out, err := strictEnv.grep(context.Background(), json.RawMessage(`{"pattern":"(deep)\\1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, grepUnlocatedNote) || strings.Contains(out, grepSnippetNote) {
		t.Fatalf("strict unlocated long line should emit unlocated note: %q", out)
	}

	// Finding #14: LayerFS InvalidInput regex error preserves Fix and adds escaping guidance,
	// without mislabeling glob errors.
	regexStub := layerStub(func([]string) (string, error) {
		return "", &layerfs.Error{Code: "InvalidInput", Message: "invalid regex pattern: unclosed group", Fix: "balance parentheses"}
	})
	regexEnv := Env{
		Snapshot: &layerfs.Snapshot{Backend: "layerfs-strict", Client: regexStub, Base: "main", Head: "dev", BaseSHA: "aaaa", HeadSHA: "bbbb"},
	}
	_, err = regexEnv.grep(context.Background(), json.RawMessage(`{"pattern":"foo("}`))
	if err == nil || !strings.Contains(err.Error(), "balance parentheses") || !strings.Contains(err.Error(), "escape literal metacharacters") {
		t.Fatalf("expected LayerFS regex guidance with Fix, got: %v", err)
	}

	globStub := layerStub(func([]string) (string, error) {
		return "", &layerfs.Error{Code: "InvalidInput", Message: "invalid include glob syntax"}
	})
	globEnv := Env{
		Snapshot: &layerfs.Snapshot{Backend: "layerfs-strict", Client: globStub, Base: "main", Head: "dev", BaseSHA: "aaaa", HeadSHA: "bbbb"},
	}
	_, err = globEnv.grep(context.Background(), json.RawMessage(`{"pattern":"foo","glob":"["}`))
	if err == nil || strings.Contains(err.Error(), "invalid regular expression") {
		t.Fatalf("glob InvalidInput should not be mislabeled as regex error: %v", err)
	}
}

func TestPTCHostDeliversSafeInvalidRegexGuidance(t *testing.T) {
	// Finding #9: PTC host converts typed invalid regex error into structured JSON guidance
	// without leaking raw git stderr.
	dir := grepRepo(t)
	env := Env{RepoDir: dir, MainDir: dir, Worktree: true}
	host := agent.RunConfig{Tools: All(env), ToolOutputCap: 4096}.PTCHost()

	data, err := host.Call(context.Background(), "grep", json.RawMessage(`{"pattern":"foo("}`))
	if err != nil {
		t.Fatalf("PTCHost should return structured JSON guidance for invalid regex, got err=%v", err)
	}
	var res struct {
		OK    bool   `json:"ok"`
		Items []any  `json:"items"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("unmarshal %s: %v", data, err)
	}
	if res.OK || len(res.Items) != 0 || !strings.Contains(res.Error, "escape literal metacharacters") || strings.Contains(res.Error, "fatal:") {
		t.Fatalf("unexpected PTC invalid regex payload: %s", data)
	}
}

func TestGrepNativeTinyOutputCapNeverExceedsLimit(t *testing.T) {
	// Finding #12: total==0 and shown==0 fallbacks stay strictly <= limit even under tiny caps.
	dir := grepRepo(t)
	writeFile(t, dir, "huge.txt", "needle "+strings.Repeat("x", 3000)+"\nsecond needle\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "huge")

	for _, limit := range []int{40, 80, 120} {
		env := Env{RepoDir: dir, MainDir: dir, Worktree: true, OutputCap: limit}
		for _, mode := range []string{"content", "files", "count"} {
			noMatch, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"NO_SUCH","mode":"`+mode+`"}`))
			if err != nil {
				t.Fatalf("limit=%d mode=%s noMatch err: %v", limit, mode, err)
			}
			if len(noMatch) > limit || !utf8.ValidString(noMatch) {
				t.Fatalf("limit=%d mode=%s noMatch exceeded cap: len=%d %q", limit, mode, len(noMatch), noMatch)
			}
			hit, err := env.grep(context.Background(), json.RawMessage(`{"pattern":"needle","mode":"`+mode+`"}`))
			if err != nil {
				t.Fatalf("limit=%d mode=%s hit err: %v", limit, mode, err)
			}
			if len(hit) > limit || !utf8.ValidString(hit) {
				t.Fatalf("limit=%d mode=%s hit exceeded cap: len=%d %q", limit, mode, len(hit), hit)
			}
		}
	}
}
