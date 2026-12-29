package source

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/diff"
)

func TestPreparePRPreservesBaseTipAndBehindCount(t *testing.T) {
	origin := initRepo(t)
	writeFile(t, origin, "base.go", "package p\nfunc Base() int { return 1 }\n")
	runGit(t, origin, "add", "base.go")
	runGit(t, origin, "commit", "-m", "base0")
	defaultBranch := gitOutput(t, origin, "symbolic-ref", "--short", "HEAD")
	base0 := gitOutput(t, origin, "rev-parse", "HEAD")

	runGit(t, origin, "checkout", "-b", "feature")
	writeFile(t, origin, "feature.go", "package p\nfunc Feature() int { return 2 }\n")
	runGit(t, origin, "add", "feature.go")
	runGit(t, origin, "commit", "-m", "feature")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1/head", head)

	runGit(t, origin, "checkout", defaultBranch)
	writeFile(t, origin, "other1.go", "package p\nvar Other1 = 1\n")
	runGit(t, origin, "add", "other1.go")
	runGit(t, origin, "commit", "-m", "main1")
	writeFile(t, origin, "other2.go", "package p\nvar Other2 = 2\n")
	runGit(t, origin, "add", "other2.go")
	runGit(t, origin, "commit", "-m", "main2")
	baseTip := gitOutput(t, origin, "rev-parse", "HEAD")

	input, cleanup, err := PreparePR(context.Background(), PROptions{
		RepoDir: cloneRepo(t, origin),
		Remote:  "origin",
		PR:      &PRRef{Owner: "o", Repo: "r", Number: 1},
		HeadSHA: head,
		BaseSHA: baseTip,
		BaseRef: defaultBranch,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if input.Base != base0 || input.MergeBase != base0 {
		t.Fatalf("Base/MergeBase = (%q, %q), want mergeBase %q", input.Base, input.MergeBase, base0)
	}
	if input.BaseTip != baseTip || input.BaseRef != defaultBranch {
		t.Fatalf("BaseTip/BaseRef = (%q, %q), want (%q, %q)", input.BaseTip, input.BaseRef, baseTip, defaultBranch)
	}
	if input.BehindBase != 2 {
		t.Fatalf("BehindBase = %d, want 2", input.BehindBase)
	}
	if input.MergeStatus != MergeStatusClean {
		t.Fatalf("MergeStatus = %q, want %q", input.MergeStatus, MergeStatusClean)
	}
	if len(input.ConflictFiles) != 0 {
		t.Fatalf("ConflictFiles = %v, want empty", input.ConflictFiles)
	}
}

func TestPreparePRDetectsZeroNetDiffAfterSquashMerge(t *testing.T) {
	origin := initRepo(t)
	writeFile(t, origin, "a.go", "package p\nfunc A() int { return 1 }\n")
	runGit(t, origin, "add", "a.go")
	runGit(t, origin, "commit", "-m", "base0")
	defaultBranch := gitOutput(t, origin, "symbolic-ref", "--short", "HEAD")
	base0 := gitOutput(t, origin, "rev-parse", "HEAD")

	// PR branch applies changes to a.go and adds b.go.
	runGit(t, origin, "checkout", "-b", "pr-branch")
	writeFile(t, origin, "a.go", "package p\nfunc A() int { return 42 }\n")
	writeFile(t, origin, "b.go", "package p\nfunc B() int { return 99 }\n")
	runGit(t, origin, "add", "a.go", "b.go")
	runGit(t, origin, "commit", "-m", "pr work")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/1137/head", head)

	// Main squash-merges the same changes and advances with another unrelated commit.
	runGit(t, origin, "checkout", defaultBranch)
	writeFile(t, origin, "a.go", "package p\nfunc A() int { return 42 }\n")
	writeFile(t, origin, "b.go", "package p\nfunc B() int { return 99 }\n")
	runGit(t, origin, "add", "a.go", "b.go")
	runGit(t, origin, "commit", "-m", "squash merge #1049")
	writeFile(t, origin, "unrelated.go", "package p\nvar Unrelated = true\n")
	runGit(t, origin, "add", "unrelated.go")
	runGit(t, origin, "commit", "-m", "later main commit")
	baseTip := gitOutput(t, origin, "rev-parse", "HEAD")

	input, cleanup, err := PreparePR(context.Background(), PROptions{
		RepoDir: cloneRepo(t, origin),
		Remote:  "origin",
		PR:      &PRRef{Owner: "o", Repo: "r", Number: 1137},
		HeadSHA: head,
		BaseSHA: baseTip,
		BaseRef: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if input.MergeBase != base0 {
		t.Fatalf("MergeBase = %q, want %q", input.MergeBase, base0)
	}
	if input.BaseTip != baseTip {
		t.Fatalf("BaseTip = %q, want %q", input.BaseTip, baseTip)
	}
	if input.BehindBase != 2 {
		t.Fatalf("BehindBase = %d, want 2", input.BehindBase)
	}
	if input.MergeStatus != MergeStatusZeroDiff {
		t.Fatalf("MergeStatus = %q, want %q", input.MergeStatus, MergeStatusZeroDiff)
	}
}

func TestPreparePRDetectsMergeConflict(t *testing.T) {
	origin := initRepo(t)
	writeFile(t, origin, "shared.go", "package p\nfunc Value() string { return \"orig\" }\n")
	runGit(t, origin, "add", "shared.go")
	runGit(t, origin, "commit", "-m", "base")
	defaultBranch := gitOutput(t, origin, "symbolic-ref", "--short", "HEAD")

	runGit(t, origin, "checkout", "-b", "conflict-pr")
	writeFile(t, origin, "shared.go", "package p\nfunc Value() string { return \"pr\" }\n")
	runGit(t, origin, "commit", "-am", "pr edit")
	head := gitOutput(t, origin, "rev-parse", "HEAD")
	runGit(t, origin, "update-ref", "refs/pull/9/head", head)

	runGit(t, origin, "checkout", defaultBranch)
	writeFile(t, origin, "shared.go", "package p\nfunc Value() string { return \"main\" }\n")
	runGit(t, origin, "commit", "-am", "main edit")
	baseTip := gitOutput(t, origin, "rev-parse", "HEAD")

	input, cleanup, err := PreparePR(context.Background(), PROptions{
		RepoDir: cloneRepo(t, origin),
		Remote:  "origin",
		PR:      &PRRef{Owner: "o", Repo: "r", Number: 9},
		HeadSHA: head,
		BaseSHA: baseTip,
		BaseRef: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if input.MergeStatus != MergeStatusConflict {
		t.Fatalf("MergeStatus = %q, want %q", input.MergeStatus, MergeStatusConflict)
	}
	if !slices.Equal(input.ConflictFiles, []string{"shared.go"}) {
		t.Fatalf("ConflictFiles = %v, want [shared.go]", input.ConflictFiles)
	}
	if input.BehindBase != 1 {
		t.Fatalf("BehindBase = %d, want 1", input.BehindBase)
	}
}

func TestParseMergeTreeOutput(t *testing.T) {
	oid := strings.Repeat("a", 40)
	gotOID, conflicts, ok := parseMergeTreeOutput(oid+"\x00", 0)
	if !ok || gotOID != oid || len(conflicts) != 0 {
		t.Fatalf("exit 0 parse = (%q, %v, %v)", gotOID, conflicts, ok)
	}
	gotOID, conflicts, ok = parseMergeTreeOutput(oid+"\x00b.go\x00a.go\x00a.go\x00\x00Auto-merging a.go\x00", 1)
	if !ok || gotOID != oid || !slices.Equal(conflicts, []string{"a.go", "b.go"}) {
		t.Fatalf("exit 1 NUL parse = (%q, %v, %v)", gotOID, conflicts, ok)
	}
	gotOID, conflicts, ok = parseMergeTreeOutput(oid+"\nfile.go\n\nCONFLICT (content): Merge conflict in file.go\n", 1)
	if !ok || gotOID != oid || !slices.Equal(conflicts, []string{"file.go"}) {
		t.Fatalf("exit 1 newline parse = (%q, %v, %v)", gotOID, conflicts, ok)
	}
	if _, _, ok := parseMergeTreeOutput("usage: git merge-tree", 129); ok {
		t.Fatal("expected unsupported exit code to fail parse")
	}
	if _, _, ok := parseMergeTreeOutput("not-an-oid\x00", 1); ok {
		t.Fatal("expected non-OID stdout to fail parse")
	}
}

func TestChangedFilesBetween(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package p\n")
	writeFile(t, dir, "b.go", "package p\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "c1")
	c1 := gitOutput(t, dir, "rev-parse", "HEAD")

	writeFile(t, dir, "b.go", "package p\nvar B = 1\n")
	writeFile(t, dir, "sub/c.go", "package sub\n")
	runGit(t, dir, "mv", "a.go", "a_renamed.go")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "c2")
	c2 := gitOutput(t, dir, "rev-parse", "HEAD")

	got, err := ChangedFilesBetween(context.Background(), dir, c1, c2)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a.go", "a_renamed.go", "b.go", "sub/c.go"}) {
		t.Fatalf("ChangedFilesBetween = %v, want [a.go a_renamed.go b.go sub/c.go]", got)
	}
}

func TestGeneratedAndMinifiedBundleDetection(t *testing.T) {
	dir := initRepo(t)
	// Base commit has a generated file modified far below line 1, a built bundle whose preamble stays untouched,
	// and a normal multi-line JS file where we edit one long line.
	writeFile(t, dir, "pkg/schema.go", "// Code generated by schema-gen. DO NOT EDIT.\npackage pkg\n"+strings.Repeat("var x = 1\n", 30))
	baseBundlePreamble := "var __commonJS = (cb, mod) => () => (mod || cb((mod = { exports: {} }).exports, mod), mod.exports);\nvar __toESM = (mod) => mod;\n" + strings.Repeat("function keep() { return 0; }\n", 20)
	writeFile(t, dir, "web/partial-bundle.js", baseBundlePreamble+"function tail() { return 1; }\n")
	writeFile(t, dir, "src/normal-edited.js", strings.Repeat("const line = 1;\n", 100)+"const payload = \"short\";\n")
	writeFile(t, dir, ".gitattributes", "override.min.js linguist-generated=false\nvendor/lib.js linguist-vendored=true\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-m", "base")

	// 1. Modified generated file (header at line 1, edit at line 30 -> tests disk/blob header read).
	writeFile(t, dir, "pkg/schema.go", "// Code generated by schema-gen. DO NOT EDIT.\npackage pkg\n"+strings.Repeat("var x = 1\n", 29)+"var x = 2\n")
	// 1b. Modified bundle where top preamble is untouched in diff (even small edit) -> detected via header preamble check.
	writeFile(t, dir, "web/partial-bundle.js", baseBundlePreamble+"function tailAdded() { return 2; }\n")
	// 1c. Normal multi-line JS file with one long edited line MUST remain reviewed (minified stats measured over file sample).
	writeFile(t, dir, "src/normal-edited.js", strings.Repeat("const line = 1;\n", 100)+"const payload = \""+strings.Repeat("z", 4500)+"\";\n")
	// 1d. Lockfile with @generated header MUST stay classified as "lockfile", not "generated".
	writeFile(t, dir, "yarn.lock", "# @generated\n# yarn lockfile v1\n")
	// 2. Minified suffix.
	writeFile(t, dir, "web/app.min.js", "console.log(1);\n")
	// 3. Source map.
	writeFile(t, dir, "web/app.js.map", "{\"version\":3}\n")
	// 4. Protobuf / k8s generated names.
	writeFile(t, dir, "api/v1/service.pb.go", "package v1\n")
	writeFile(t, dir, "api/v1/zz_generated.deepcopy.go", "package v1\n")
	// 5. @generated header comment.
	writeFile(t, dir, "pkg/relay.ts", "/* @generated */\nexport const x = 1;\n")
	// 6. Minified single-line JS without .min.js suffix.
	writeFile(t, dir, "web/compiled.js", "(()=>{var a=1;"+strings.Repeat("a+=1;", 900)+"return a;})();\n")
	// 7. Large unminified esbuild bundle (> 3000 lines, like ds-bot/client.js) -> MUST be generated, NOT size limit!
	var bundle strings.Builder
	bundle.WriteString("var __commonJS = (cb, mod) => () => (mod || cb((mod = { exports: {} }).exports, mod), mod.exports);\n")
	bundle.WriteString("var __toESM = (mod) => mod;\n")
	for i := 0; i < 3100; i++ {
		bundle.WriteString("function f() { return 1; }\n")
	}
	bundle.WriteString("//# sourceMappingURL=client.js.map\n")
	writeFile(t, dir, "ds-bot/client.js", bundle.String())
	// 8. Custom glob-matched file.
	writeFile(t, dir, "custom/output.dat", "generated payload\n")
	// 9. Explicit linguist-generated=false overrides filename heuristic.
	writeFile(t, dir, "override.min.js", "export const handWritten = true;\n")
	// 10. linguist-vendored=true marks generated.
	writeFile(t, dir, "vendor/lib.js", "export const vendored = true;\n")
	// 11. Normal handwritten JS with one long string literal MUST remain reviewed.
	writeFile(t, dir, "src/app.js", strings.Repeat("const x = 1;\n", 40)+"const long = \""+strings.Repeat("a", 600)+"\";\n")
	// 12. Comments with negated @generated or explanatory prose mentioning "automatically generated" MUST remain reviewed.
	writeFile(t, dir, "src/handwritten.go", "// Note: this is not a @generated file (non-@generated)\n// NOTE: see the automatically generated schema for field names.\npackage src\nfunc OK() {}\n")
	// 12b. Single mention of parcelRequire in normal JS MUST remain reviewed.
	writeFile(t, dir, "src/parcel-note.js", "export function hasParcel() { return Boolean(globalThis.parcelRequire); }\n")
	// 13. Sensitive file matching a glob MUST stay sensitive path, never generated.
	writeFile(t, dir, ".env", "SECRET=1\n")

	input, cleanup, err := Prepare(context.Background(), Options{
		RepoDir:        dir,
		GeneratedGlobs: []string{"custom/**", ".env"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	byPath := make(map[string]*diff.File, len(input.Diff.Files))
	for _, f := range input.Diff.Files {
		byPath[f.Path] = f
	}
	wantGenerated := []string{
		"pkg/schema.go",
		"web/partial-bundle.js",
		"web/app.min.js",
		"web/app.js.map",
		"api/v1/service.pb.go",
		"api/v1/zz_generated.deepcopy.go",
		"pkg/relay.ts",
		"web/compiled.js",
		"ds-bot/client.js",
		"custom/output.dat",
		"vendor/lib.js",
	}
	for _, p := range wantGenerated {
		f := byPath[p]
		if f == nil {
			t.Fatalf("missing file %s in diff", p)
		}
		if f.ExcludedReason != diff.ExclusionGenerated || !f.Generated {
			t.Fatalf("%s: ExcludedReason=%q Generated=%v, want %q/true", p, f.ExcludedReason, f.Generated, diff.ExclusionGenerated)
		}
		if f.ExcludedReason.BlocksApproval() {
			t.Fatalf("%s: ExclusionGenerated must not block approval", p)
		}
	}
	wantReviewed := []string{"override.min.js", "src/app.js", "src/normal-edited.js", "src/handwritten.go", "src/parcel-note.js"}
	for _, p := range wantReviewed {
		f := byPath[p]
		if f == nil {
			t.Fatalf("missing file %s in diff", p)
		}
		if f.ExcludedReason != "" {
			t.Fatalf("%s: unexpectedly excluded with %q", p, f.ExcludedReason)
		}
	}
	if lock := byPath["yarn.lock"]; lock == nil || lock.ExcludedReason != "lockfile" {
		t.Fatalf("yarn.lock = %+v, want lockfile exclusion ahead of generated", lock)
	}
	if env := byPath[".env"]; env == nil || env.ExcludedReason != sensitivePathReason {
		t.Fatalf(".env = %+v, want sensitive path exclusion", env)
	}
	// Verify multi-** glob DP completes cleanly without exponential blowup.
	if !matchGlobPath("a/**/b/**/c/**/d/*.js", "a/x/y/b/z/c/d/file.js") {
		t.Fatal("expected multi-** glob to match")
	}
	if matchGlobPath("**/**/**/**/**/nope.js", strings.Repeat("dir/", 30)+"other.js") {
		t.Fatal("expected non-matching multi-** glob to return false")
	}
}

func TestDetectGeneratedFilesLiteralBackslashPaths(t *testing.T) {
	// matchGlobPath preserves literal backslashes in target paths on all platforms.
	if matchGlobPath("gen/a/b.dat", `gen/a\b.dat`) {
		t.Fatal("matchGlobPath must not split literal backslash in target path")
	}
	if !matchGlobPath("gen/a/b.dat", "gen/a/b.dat") {
		t.Fatal("matchGlobPath should match slash-separated control path")
	}
	if !matchGlobPath("gen/*.dat", `gen/a\b.dat`) {
		t.Fatal("matchGlobPath wildcard should match target segment containing literal backslash")
	}

	// End-to-end rule comparison through detectGeneratedFiles:
	// matchesGeneratedGlobs calls filepath.ToSlash, so literal backslashes are
	// preserved as filename characters on Unix (where filepath.Separator == '/')
	// and normalized as path separators on Windows.
	files := []*diff.File{
		{Path: "gen/a/b.dat", Status: diff.StatusAdded},
		{Path: `gen/a\b.dat`, Status: diff.StatusAdded},
	}
	outExact := make(map[string]bool)
	detectGeneratedFiles(context.Background(), "", "", files, []string{"gen/a/b.dat"}, outExact, nil)
	if !outExact["gen/a/b.dat"] {
		t.Fatal("expected exact slash-separated path to match generated glob")
	}
	wantBackslashExact := runtime.GOOS == "windows"
	if outExact[`gen/a\b.dat`] != wantBackslashExact {
		t.Fatalf("detectGeneratedFiles exact glob for literal backslash path = %v, want %v (GOOS=%s)", outExact[`gen/a\b.dat`], wantBackslashExact, runtime.GOOS)
	}

	outWildcard := make(map[string]bool)
	detectGeneratedFiles(context.Background(), "", "", files, []string{"gen/**/*.dat"}, outWildcard, nil)
	if !outWildcard["gen/a/b.dat"] || !outWildcard[`gen/a\b.dat`] {
		t.Fatalf("expected wildcard generated glob to match both paths, got %v", outWildcard)
	}
}

func TestParseWorktreePIDAndCleanStaleWorktrees(t *testing.T) {
	if pid, ok := parseWorktreePID("abcdef123456-1700000000000000000-4242-7"); !ok || pid != 4242 {
		t.Fatalf("parseWorktreePID valid = (%d, %v)", pid, ok)
	}
	for _, bad := range []string{"foo", "a-b-c-d", "abc-123-0-1", "abc-123--5-1", "abc-123-42-0"} {
		if pid, ok := parseWorktreePID(bad); ok {
			t.Fatalf("parseWorktreePID(%q) = (%d, true), want false", bad, pid)
		}
	}
	if !processAlive(os.Getpid()) {
		t.Fatal("processAlive(os.Getpid()) = false, want true")
	}

	dir := t.TempDir()
	now := time.Now()
	mkEntry := func(name string, age time.Duration) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		ts := now.Add(-age)
		if err := os.Chtimes(p, ts, ts); err != nil {
			t.Fatal(err)
		}
		return p
	}

	deadOld := mkEntry("aaaaaaaaaaaa-1700000000000000001-1001-1", 10*time.Minute)
	deadFresh := mkEntry("bbbbbbbbbbbb-1700000000000000002-1001-2", 2*time.Minute)
	aliveMedium := mkEntry("cccccccccccc-1700000000000000003-2002-3", 2*time.Hour)
	aliveTooOld := mkEntry("dddddddddddd-1700000000000000004-2002-4", 25*time.Hour)
	unknownFresh := mkEntry("custom-dir", 10*time.Minute)
	unknownTooOld := mkEntry("old-custom-dir", 25*time.Hour)

	cleanStaleWorktreesAt(dir, now, 24*time.Hour, 5*time.Minute, func(pid int) bool {
		return pid == 2002
	})

	exists := func(p string) bool {
		_, err := os.Stat(p)
		return err == nil
	}
	if exists(deadOld) {
		t.Fatal("dead PID worktree older than 5m should be pruned")
	}
	if !exists(deadFresh) {
		t.Fatal("dead PID worktree younger than 5m should be preserved for race safety")
	}
	if !exists(aliveMedium) {
		t.Fatal("alive PID worktree under 24h should be preserved")
	}
	if !exists(aliveTooOld) {
		t.Fatal("alive PID worktree should be preserved even when older than 24h")
	}
	if !exists(unknownFresh) {
		t.Fatal("unrecognized dir under 24h should be preserved")
	}
	if exists(unknownTooOld) {
		t.Fatal("unrecognized dir over 24h should be pruned")
	}
}
