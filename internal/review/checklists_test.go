package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/filepeek"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
	"github.com/klarkxy/margo/prompts"
)

func TestEmbeddedChecklistsAreValidAndClean(t *testing.T) {
	entries, err := prompts.FS.ReadDir("checklists")
	if err != nil {
		t.Fatalf("ReadDir checklists: %v", err)
	}
	if len(entries) < 12 {
		t.Fatalf("expected at least 12 curated checklists, got %d", len(entries))
	}
	for _, entry := range entries {
		data, err := prompts.FS.ReadFile("checklists/" + entry.Name())
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		text := string(data)
		if strings.TrimSpace(text) == "" {
			t.Fatalf("%s is empty", entry.Name())
		}
		if strings.Contains(text, "\r") {
			t.Fatalf("%s contains CR line endings", entry.Name())
		}
		if !utf8.ValidString(text) {
			t.Fatalf("%s is not valid UTF-8", entry.Name())
		}
		for _, r := range text {
			if r >= 0x1F300 && r <= 0x1FAFF || (r >= 0x2600 && r <= 0x27BF) {
				t.Fatalf("%s contains disallowed emoji rune %U", entry.Name(), r)
			}
		}
	}
}

func TestBuiltinChecklistPathMapping(t *testing.T) {
	resolver := defaultChecklistResolver()
	cases := []struct {
		path    string
		wantSub string
	}{
		{"main.go", "# Go review checklist"},
		{"internal/pkg/Server.GO", "# Go review checklist"},
		{"web/src/app.tsx", "# TypeScript and JavaScript review checklist"},
		{"scripts/helper.mjs", "# TypeScript and JavaScript review checklist"},
		{"service/worker.py", "# Python review checklist"},
		{"types/stub.pyi", "# Python review checklist"},
		{"crates/core/src/lib.rs", "# Rust review checklist"},
		{"src/Main.java", "# Java review checklist"},
		{"native/parser.cc", "# C and C++ review checklist"},
		{"include/api.h", "# C and C++ review checklist"},
		{"db/migrations/001_add_idx.sql", "# SQL and migration review checklist"},
		{".github/workflows/ci.yml", "# GitHub Actions security and reliability checklist"},
		{".github/workflows/nested/release.yaml", "# GitHub Actions security and reliability checklist"},
		{".github/actions/deploy/action.yml", "# GitHub Actions security and reliability checklist"},
		{"infra/main.tf", "# Terraform and IaC review checklist"},
		{"infra/prod.tfvars", "# Terraform and IaC review checklist"},
		{"api/v1/service.proto", "# Protobuf and GraphQL schema review checklist"},
		{"api/schema.graphql", "# Protobuf and GraphQL schema review checklist"},
		{"Dockerfile", "# Container and YAML configuration review checklist"},
		{"deploy/Dockerfile.prod", "# Container and YAML configuration review checklist"},
		{"tools/dockerfile.py", "# Python review checklist"},
		{"tools/dockerfile.go", "# Go review checklist"},
		{"tools/dockerfile.rs", "# Rust review checklist"},
		{"tools/dockerfile.proto", "# Protobuf and GraphQL schema review checklist"},
		{"docker-compose.yml", "# Container and YAML configuration review checklist"},
		{"config/settings.yaml", "# Container and YAML configuration review checklist"},
		{"go.mod", "# Package and dependency manifest review checklist"},
		{"web/package.json", "# Package and dependency manifest review checklist"},
		{"crates/app/Cargo.toml", "# Package and dependency manifest review checklist"},
		{"python/pyproject.toml", "# Package and dependency manifest review checklist"},
		{"python/requirements-dev.txt", "# Package and dependency manifest review checklist"},
		{"java/pom.xml", "# Package and dependency manifest review checklist"},
		{"android/build.gradle.kts", "# Package and dependency manifest review checklist"},
		{"ios/Bridge.mm", "# Objective-C and Objective-C++ review checklist"},
		{"math/solver.m", "# MATLAB and Octave review checklist"},
	}

	for _, tc := range cases {
		got := resolver.Resolve(tc.path)
		if !strings.Contains(got, tc.wantSub) {
			t.Errorf("Resolve(%q) = %q, want substring %q", tc.path, got, tc.wantSub)
		}
	}

	// Non-workflow YAML must NOT receive GitHub Actions checklist.
	if got := resolver.Resolve("config/ci.yml"); strings.Contains(got, "GitHub Actions") {
		t.Fatalf("config/ci.yml should not match GitHub Actions checklist: %s", got)
	}

	// Unmatched files produce no built-in checklist.
	for _, unmatched := range []string{"README.md", "docs/notes.txt", "Makefile", "assets/logo.svg"} {
		if got := resolver.Resolve(unmatched); got != "" {
			t.Errorf("Resolve(%q) = %q, want empty", unmatched, got)
		}
	}
}

func TestDotMSnifferDistinguishesObjCMATLABAndOctave(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		wantObjC bool
	}{
		{"objc import", "#import <Foundation/Foundation.h>\n@implementation Foo\n@end\n", true},
		{"objc include", "#include <stdio.h>\n", true},
		{"objc pragma", "#pragma mark - Lifecycle\n", true},
		{"objc if", "#if TARGET_OS_IPHONE\n", true},
		{"objc ifdef", "#ifdef DEBUG\n", true},
		{"objc ifndef", "#ifndef FOO\n", true},
		{"objc define", "#define MAX_N 10\n", true},
		{"objc at-import", "@import UIKit;\n", true},
		{"objc interface", "@interface MyView : UIView\n", true},
		{"objc implementation", "@implementation MyView\n", true},
		{"objc class", "@class MyDelegate;\n", true},
		{"objc protocol", "@protocol MyDelegate\n", true},
		{"objc line comment", "// Created by Xcode\n#import \"Foo.h\"\n", true},
		{"objc block comment", "/* License header */\n", true},
		{"objc leading blank lines and BOM", "\ufeff\n   \n\t\n#import \"App.h\"\n", true},
		{"matlab percent comment", "% Compute eigenvalues\nfunction y = solve(x)\n", false},
		{"matlab function", "function y = solve(x)\n  y = x.^2;\nend\n", false},
		{"octave hash comment", "# Octave script comment\nfunction y = f(x)\n", false},
		{"octave hash space if", "# if x > 0 this is an octave comment\n", false},
		{"octave shebang", "#!/usr/bin/env octave\n", false},
		{"octave hash important", "#important octave note\n", false},
		{"octave hash if_note", "#if_note octave comment\n", false},
		{"octave hash unicode", "#if测试 octave comment\n", false},
		{"octave hash greek", "#importα octave comment\n", false},
		{"empty file", "   \n\t\n", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := looksLikeObjC(filepeek.FirstNonBlankLine(tc.content))
			if got != tc.wantObjC {
				t.Fatalf("looksLikeObjC(%q) = %v, want %v", tc.name, got, tc.wantObjC)
			}
		})
	}
}

func TestDotMSnifferReadsFromWorktreeGitRefAndDiffStatelessly(t *testing.T) {
	t.Run("worktree concurrent stateless reads", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "objc.m"), []byte("\ufeff\n#import <Foundation/Foundation.h>\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "octave.m"), []byte("# Octave comment\nfunction y = f(x)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		resolver := NewChecklistResolver(&source.ReviewInput{Mode: source.ModeWorktree, RepoDir: dir}, false)

		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := resolver.Resolve("objc.m"); !strings.Contains(got, "# Objective-C") {
					t.Errorf("objc.m resolved to %q", got)
				}
				if got := resolver.Resolve("octave.m"); !strings.Contains(got, "# MATLAB") {
					t.Errorf("octave.m resolved to %q", got)
				}
			}()
		}
		wg.Wait()
	})

	t.Run("git ref peek without worktree", func(t *testing.T) {
		dir := t.TempDir()
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		git("init")
		git("config", "user.email", "margo@example.invalid")
		git("config", "user.name", "Margo")
		if err := os.WriteFile(filepath.Join(dir, "bridge.m"), []byte("@implementation Bridge\n@end\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "bridge.m")
		git("commit", "-m", "add objc")
		head := git("rev-parse", "HEAD")

		// Overwrite working copy with MATLAB to prove git ref is read instead of MainDir working tree.
		if err := os.WriteFile(filepath.Join(dir, "bridge.m"), []byte("% matlab\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		resolver := NewChecklistResolver(&source.ReviewInput{
			Mode:    source.ModeRange,
			MainDir: dir,
			RepoDir: dir,
			Head:    head,
		}, false)
		if got := resolver.Resolve("bridge.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected ObjC checklist from git ref, got %q", got)
		}
	})

	t.Run("diff hunk line-1 fallback", func(t *testing.T) {
		input := &source.ReviewInput{
			Diff: &diff.Set{Files: []*diff.File{{
				Path:   "view.m",
				Status: diff.StatusAdded,
				Hunks: []*diff.Hunk{{
					HeadStart: 1,
					HeadCount: 2,
					Lines: []diff.Line{
						{Kind: diff.LineAdded, HeadLine: 1, Text: ""},
						{Kind: diff.LineAdded, HeadLine: 2, Text: "@interface View : NSObject"},
					},
				}},
			}}},
		}
		resolver := NewChecklistResolver(input, false)
		if got := resolver.Resolve("view.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected ObjC checklist via diff fallback, got %q", got)
		}
	})

	t.Run("repo override outranks .m sniffer", func(t *testing.T) {
		input := &source.ReviewInput{
			Checklists: &source.ChecklistConfig{
				Rules: []source.ChecklistRule{{Path: "**/*.m", Rule: "Repo MATLAB override"}},
			},
			Diff: &diff.Set{Files: []*diff.File{{
				Path: "view.m",
				Hunks: []*diff.Hunk{{
					HeadStart: 1,
					Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "#import <UIKit/UIKit.h>"}},
				}},
			}}},
		}
		resolver := NewChecklistResolver(input, false)
		if got := resolver.Resolve("view.m"); got != "Repo MATLAB override" {
			t.Fatalf("expected repo override to outrank sniffer, got %q", got)
		}
	})
}

func TestResolveForPathsDedupDeterministicOrderAndXMLWrapping(t *testing.T) {
	resolver := defaultChecklistResolver()

	// Single-language group (multiple Go files + unmatched README.md): bare text, no <rules> wrapper.
	single := resolver.ResolveForPaths([]string{"z.go", "a.go", "README.md", "a.go"}, DefaultChecklistByteCap)
	if !strings.Contains(single, "# Go review checklist") {
		t.Fatalf("expected Go checklist, got %q", single)
	}
	if strings.Contains(single, "<rules") {
		t.Fatalf("single-checklist group must render bare text without <rules> wrapper:\n%s", single)
	}

	// Multi-language group: deterministic sorted order and grouped paths in <rules for="...">.
	multiA := resolver.ResolveForPaths([]string{"z.go", "db/001.sql", "a.go", "web/app.ts"}, DefaultChecklistByteCap)
	multiB := resolver.ResolveForPaths([]string{"web/app.ts", "a.go", "z.go", "db/001.sql"}, DefaultChecklistByteCap)
	if multiA != multiB {
		t.Fatalf("output was not deterministic across path permutations:\nA:\n%s\nB:\n%s", multiA, multiB)
	}
	goIdx := strings.Index(multiA, `<rules for="a.go, z.go">`)
	sqlIdx := strings.Index(multiA, `<rules for="db/001.sql">`)
	tsIdx := strings.Index(multiA, `<rules for="web/app.ts">`)
	if goIdx < 0 || sqlIdx < 0 || tsIdx < 0 {
		t.Fatalf("missing expected <rules for=...> blocks:\n%s", multiA)
	}
	if !(goIdx < sqlIdx && sqlIdx < tsIdx) {
		t.Fatalf("expected deterministic block order a.go < db/001.sql < web/app.ts, got indices %d, %d, %d", goIdx, sqlIdx, tsIdx)
	}

	// XML attribute escaping for paths with quotes or ampersands.
	escaped := resolver.ResolveForPaths([]string{`a&"b".go`, "c.sql"}, DefaultChecklistByteCap)
	if !strings.Contains(escaped, `<rules for="a&amp;&quot;b&quot;.go">`) {
		t.Fatalf("expected XML-escaped attribute, got:\n%s", escaped)
	}

	// Paths containing commas or control characters render as single-line JSON-encoded attributes.
	tricky := resolver.ResolveForPaths([]string{"a,b.go", "c\nd.go", "e.sql"}, DefaultChecklistByteCap)
	if strings.Contains(tricky, "c\nd.go") {
		t.Fatalf("newline in path must not break <rules> opening tag:\n%s", tricky)
	}
	if !strings.Contains(tricky, `<rules for="[&quot;a,b.go&quot;,&quot;c\nd.go&quot;]">`) {
		t.Fatalf("expected structured JSON-encoded for attribute, got:\n%s", tricky)
	}
}

func TestResolveForPathsByteCapEnforcement(t *testing.T) {
	resolver := defaultChecklistResolver()
	paths := []string{
		"a.go", "b.ts", "c.py", "d.rs", "e.java", "f.cpp",
		"g.sql", ".github/workflows/ci.yml", "infra/main.tf",
		"api.proto", "Dockerfile", "go.mod",
	}

	// Multi-language group under a tight cap must stay <= cap and keep <rules for="..."> wrapper.
	const tightCap = 3000
	got := resolver.ResolveForPaths(paths, tightCap)
	if len(got) > tightCap {
		t.Fatalf("rendered checklists exceeded byte cap: len=%d > %d", len(got), tightCap)
	}
	if !strings.Contains(got, `<rules for="`) {
		t.Fatalf("capped multi-language group must retain <rules for=...> scoping:\n%s", got)
	}
	if !strings.Contains(got, "[additional checklists omitted due to size limit]") {
		t.Fatalf("expected omission notice when trailing checklists are dropped:\n%s", got)
	}

	// Default 12 KB cap also holds strictly even when all 12+ domains are mixed.
	defaultOut := resolver.ResolveForPaths(paths, DefaultChecklistByteCap)
	if len(defaultOut) > DefaultChecklistByteCap {
		t.Fatalf("default cap exceeded: len=%d > %d", len(defaultOut), DefaultChecklistByteCap)
	}

	// Oversized single checklist with multibyte UTF-8 truncates cleanly without invalid UTF-8.
	hugeResolver := NewChecklistResolver(&source.ReviewInput{
		Checklists: &source.ChecklistConfig{
			Rules: []source.ChecklistRule{{Path: "**/*.go", Rule: strings.Repeat("审查规则检查项。\n", 400)}},
		},
	}, false)
	singleTrunc := hugeResolver.ResolveForPaths([]string{"a.go"}, 500)
	if len(singleTrunc) > 500 {
		t.Fatalf("single checklist exceeded cap: len=%d > 500", len(singleTrunc))
	}
	if !utf8.ValidString(singleTrunc) {
		t.Fatal("truncated UTF-8 checklist is invalid UTF-8")
	}
	if !strings.Contains(singleTrunc, "[checklist truncated due to size limit]") {
		t.Fatalf("expected truncation marker, got %q", singleTrunc)
	}

	// Tiny byteCap on multi-language group must NEVER emit an unclosed <rules tag.
	for _, capBytes := range []int{20, 60, 120} {
		tiny := resolver.ResolveForPaths([]string{"very/long/path/one.go", "very/long/path/two.go", "other.sql"}, capBytes)
		if len(tiny) > capBytes {
			t.Fatalf("cap=%d exceeded: len=%d (%q)", capBytes, len(tiny), tiny)
		}
		if strings.Contains(tiny, "<rules") && !strings.Contains(tiny, "</rules>") {
			t.Fatalf("cap=%d emitted unclosed <rules> tag: %q", capBytes, tiny)
		}
	}
}

func TestRepoLocalChecklistOverridesAndPrecedence(t *testing.T) {
	t.Run("merge_builtin preserves both with repo override first", func(t *testing.T) {
		r := NewChecklistResolver(&source.ReviewInput{
			Checklists: &source.ChecklistConfig{
				Rules: []source.ChecklistRule{{
					Path:         "**/*.go",
					Rule:         "Never use global mutable caches.",
					MergeBuiltin: true,
				}},
			},
		}, false)
		got := r.Resolve("pkg/cache.go")
		repoIdx := strings.Index(got, "Never use global mutable caches.")
		builtinIdx := strings.Index(got, "# Go review checklist")
		if repoIdx < 0 || builtinIdx < 0 || repoIdx >= builtinIdx {
			t.Fatalf("expected repo override before built-in checklist:\n%s", got)
		}
	})

	t.Run("replace and suppress built-in checklist", func(t *testing.T) {
		r := NewChecklistResolver(&source.ReviewInput{
			Checklists: &source.ChecklistConfig{
				Rules: []source.ChecklistRule{
					{Path: "generated/**/*.go", Rule: ""},
					{Path: "**/*.go", Rule: "Only check SQL placeholders."},
				},
			},
		}, false)
		if got := r.Resolve("generated/pb.go"); got != "" {
			t.Fatalf("expected suppressed checklist, got %q", got)
		}
		if got := r.Resolve("cmd/app.go"); got != "Only check SQL placeholders." {
			t.Fatalf("expected replaced checklist, got %q", got)
		}
	})

	t.Run("disable_builtins skips defaults but keeps explicit repo rules", func(t *testing.T) {
		r := NewChecklistResolver(&source.ReviewInput{
			Checklists: &source.ChecklistConfig{
				DisableBuiltins: true,
				Rules:           []source.ChecklistRule{{Path: "**/*.sql", Rule: "Custom SQL check"}},
			},
		}, false)
		if got := r.Resolve("main.go"); got != "" {
			t.Fatalf("expected empty checklist when builtins disabled, got %q", got)
		}
		if got := r.Resolve("db/001.sql"); got != "Custom SQL check" {
			t.Fatalf("expected explicit repo rule to still apply, got %q", got)
		}
	})

	t.Run("task sections declare repository rules authoritative", func(t *testing.T) {
		r := defaultChecklistResolver()
		rev := r.RenderReviewSection([]string{"a.go"}, DefaultChecklistByteCap)
		surv := r.RenderSurveySection([]string{"a.go"}, DefaultChecklistByteCap)
		for name, section := range map[string]string{"review": rev, "survey": surv} {
			if !strings.Contains(section, `Repository rules in the "Repository rules" section always take precedence`) {
				t.Errorf("%s section missing repo-rule precedence statement:\n%s", name, section)
			}
		}
	})
}

func TestDirectionChecklistPathsSelection(t *testing.T) {
	reviewed := []*diff.File{
		{Path: "internal/server/auth.go"},
		{Path: "db/migrations/001_idx.sql"},
		{Path: "web/src/app.ts"},
	}

	byPath := directionChecklistPaths(Direction{
		Name:  "Migration locks",
		Focus: "Check online DDL locks in db/migrations/001_idx.sql",
	}, reviewed)
	if len(byPath) != 1 || byPath[0] != "db/migrations/001_idx.sql" {
		t.Fatalf("byPath = %v", byPath)
	}

	byBase := directionChecklistPaths(Direction{
		Name:      "Auth boundary",
		Focus:     "Token validation",
		Questions: []string{"Does `auth.go` reject expired tokens?"},
	}, reviewed)
	if len(byBase) != 1 || byBase[0] != "internal/server/auth.go" {
		t.Fatalf("byBase = %v", byBase)
	}

	fallback := directionChecklistPaths(Direction{
		Name:  "Cross-cutting error handling",
		Focus: "Verify errors propagate across layers",
	}, reviewed)
	if len(fallback) != 3 {
		t.Fatalf("expected fallback to all 3 reviewed files, got %v", fallback)
	}
}

func TestTaskTemplatesRenderChecklistsWithoutUnrenderedPlaceholders(t *testing.T) {
	input := &source.ReviewInput{
		Mode:  source.ModeWorktree,
		Base:  "base",
		Rules: []source.RuleFile{{Path: "AGENTS.md", Content: "Always prefer repo rules."}},
		Diff: &diff.Set{Files: []*diff.File{
			{Path: "api/handler.go", Status: diff.StatusModified, Added: 2},
			{Path: "db/001.sql", Status: diff.StatusAdded, Added: 3},
		}},
	}
	survTask := SurveyTask(input, "en")
	dirTask := DirectionTaskForInput(input, []Direction{{
		Name:      "SQL locks",
		Focus:     "Check `db/001.sql` lock safety",
		Questions: []string{"Does the migration lock writes?"},
	}}, 1, "en")

	for name, task := range map[string]string{
		"survey":    survTask,
		"direction": dirTask,
	} {
		if strings.Contains(task, "{{") {
			t.Errorf("%s task still contains unrendered placeholder:\n%s", name, task)
		}
		if !strings.Contains(task, "## Language and domain checklists") {
			t.Errorf("%s task missing checklists section:\n%s", name, task)
		}
	}
	if !strings.Contains(dirTask, "# SQL and migration review checklist") || strings.Contains(dirTask, "# Go review checklist") {
		t.Fatalf("direction task should include only SQL checklist:\n%s", dirTask)
	}
}

func TestCheckpointIdentityReflectsChecklistOverrides(t *testing.T) {
	baseInput := testInput()
	optsA := Options{Input: baseInput, Language: "en", Plan: "survey"}
	optsB := Options{Input: baseInput, Language: "en", Plan: "survey", DisableBuiltInChecklists: true}

	common := BuildCommon(baseInput, "en")
	if ComputeInputFingerprint(common, optsA) == ComputeInputFingerprint(common, optsB) {
		t.Fatal("toggling DisableBuiltInChecklists must change checkpoint fingerprint")
	}
}

func TestNestedBracesAndLiteralTargetPaths(t *testing.T) {
	if !matchGlob("src/{a,{b,c}}/*.go", "src/c/main.go") {
		t.Fatal("nested brace glob failed to match")
	}
	if !matchGlob("{src,}/main.go", "main.go") || !matchGlob("{src,}/main.go", "src/main.go") {
		t.Fatal("empty brace alternative failed to match")
	}
	if _, err := expandBraces("{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}{a,b}.go"); !errors.Is(err, source.ErrTooManyBraceExpansions) {
		t.Fatalf("expected ErrTooManyBraceExpansions, got %v", err)
	}
	// Literal target path with leading space or backslash is not mutated.
	resolver := defaultChecklistResolver()
	if got := resolver.ResolveForPaths([]string{" leading.go", "x.sql"}, DefaultChecklistByteCap); !strings.Contains(got, `<rules for=" leading.go">`) {
		t.Fatalf("leading space in literal git path was mutated:\n%s", got)
	}
}

func TestChecklistResolverLiteralBackslashPaths(t *testing.T) {
	input := &source.ReviewInput{
		Checklists: &source.ChecklistConfig{
			Rules: []source.ChecklistRule{
				{Path: "dir/a/b.go", Rule: "Slash path rule", MergeBuiltin: false},
				{Path: `other\x\y.go`, Rule: "Backslash pattern rule", MergeBuiltin: false},
			},
		},
	}
	resolver := NewChecklistResolver(input, false)

	// Slash-separated control paths match their repo override rules.
	if got := resolver.Resolve("dir/a/b.go"); got != "Slash path rule" {
		t.Fatalf("Resolve(dir/a/b.go) = %q, want %q", got, "Slash path rule")
	}
	if got := resolver.Resolve("other/x/y.go"); got != "Backslash pattern rule" {
		t.Fatalf("Resolve(other/x/y.go) = %q, want %q", got, "Backslash pattern rule")
	}

	// Unlike source.matchesGeneratedGlobs (which normalizes OS separators via
	// filepath.ToSlash), matchGlob and ChecklistResolver split target paths
	// strictly on "/" and use path.Match on all platforms (including Windows).
	// Literal backslashes in Git target paths are therefore preserved and never
	// split as separators, so they must not match multi-segment override rules
	// and instead fall through to the built-in **/*.go checklist.
	for _, target := range []string{`dir/a\b.go`, `other/x\y.go`} {
		if matchGlob("dir/a/b.go", target) || matchGlob(`other\x\y.go`, target) {
			t.Fatalf("matchGlob unexpectedly split literal backslash in target path %q", target)
		}
		got := resolver.Resolve(target)
		if got == "Slash path rule" || got == "Backslash pattern rule" {
			t.Fatalf("Resolve(%q) unexpectedly matched slash-separated override rule: %q", target, got)
		}
		if !strings.Contains(got, "# Go review checklist") {
			t.Fatalf("Resolve(%q) = %q, want built-in Go review checklist", target, got)
		}
	}

	rendered := resolver.ResolveForPaths([]string{`dir/a\b.go`, "x.sql"}, DefaultChecklistByteCap)
	if !strings.Contains(rendered, `<rules for="dir/a\b.go">`) || !strings.Contains(rendered, "# Go review checklist") {
		t.Fatalf("ResolveForPaths did not preserve literal backslash target path:\n%s", rendered)
	}
}

func TestBaseChecklistRulesLiveInL1AndControlL3Builtins(t *testing.T) {
	input := &source.ReviewInput{
		Mode: source.ModeWorktree,
		Base: "base",
		Checklists: &source.ChecklistConfig{
			Rules: []source.ChecklistRule{
				{Path: "**/*.go", Rule: "Repo Go override", MergeBuiltin: false},
				{Path: "**/*.sql", Rule: "Repo SQL addendum", MergeBuiltin: true},
			},
		},
		Diff: &diff.Set{Files: []*diff.File{
			{Path: "api/handler.go", Status: diff.StatusModified, Added: 2},
			{Path: "db/001.sql", Status: diff.StatusAdded, Added: 2},
		}},
	}
	common := BuildCommon(input, "en")
	if !strings.Contains(common.Repository, "Repo Go override") || !strings.Contains(common.Repository, "Repo SQL addendum") {
		t.Fatalf("expected base .margo/checklists.json rules in L1 Repository rules:\n%s", common.Repository)
	}
	if strings.Contains(common.Repository, "# Go review checklist") || strings.Contains(common.Repository, "# SQL and migration review checklist") {
		t.Fatalf("L1 Repository rules must not contain built-in checklists:\n%s", common.Repository)
	}

	snap := newChecklistSnapshot(context.Background(), input, false, DefaultChecklistByteCap)
	goTask := snap.RenderReviewSection([]string{"api/handler.go"})
	if goTask != "" {
		t.Fatalf("merge_builtin=false should suppress L3 built-in checklist since L1 carries repo rule, got:\n%s", goTask)
	}
	sqlTask := snap.RenderReviewSection([]string{"db/001.sql"})
	if !strings.Contains(sqlTask, "# SQL and migration review checklist") || strings.Contains(sqlTask, "Repo SQL addendum") {
		t.Fatalf("merge_builtin=true should keep only built-in checklist in L3 without duplicating L1 repo rule:\n%s", sqlTask)
	}
}

func TestDirectionRenameOldPathFilesAndDomainPrioritization(t *testing.T) {
	reviewed := []*diff.File{
		{Path: "a/server.go", Status: diff.StatusModified},
		{Path: "b/worker.py", Status: diff.StatusModified},
		{Path: "c/new_auth.rs", OldPath: "legacy/old_auth.rs", Status: diff.StatusRenamed},
		{Path: "z/001_migrate.sql", Status: diff.StatusAdded},
	}

	// Match via renamed OldPath and normalized ./ token.
	byOld := directionChecklistPaths(Direction{
		Name:  "Rename check",
		Focus: "Inspect ./legacy/old_auth.rs migration",
	}, reviewed)
	if len(byOld) != 1 || byOld[0] != "c/new_auth.rs" {
		t.Fatalf("expected renamed file via OldPath, got %v", byOld)
	}

	// Explicit Direction.Files takes precedence.
	byFiles := directionChecklistPaths(Direction{
		Name:  "Explicit",
		Focus: "Check everything",
		Files: []string{"z/001_migrate.sql"},
	}, reviewed)
	if len(byFiles) != 1 || byFiles[0] != "z/001_migrate.sql" {
		t.Fatalf("expected Direction.Files match, got %v", byFiles)
	}

	// Cross-cutting direction mentioning SQL locks prioritizes SQL checklist under tight cap.
	snap := newChecklistSnapshot(context.Background(), &source.ReviewInput{Diff: &diff.Set{Files: reviewed}}, false, 2000)
	dirSection := snap.RenderDirectionSection(Direction{
		Name:  "Database lock safety",
		Focus: "Check SQL migration lock contention on production tables",
	}, reviewed)
	if !strings.Contains(dirSection, "# SQL and migration review checklist") {
		t.Fatalf("expected SQL checklist prioritized ahead of truncated languages:\n%s", dirSection)
	}
}

type fakeLayerFSCaller struct {
	calls atomic.Int32
	text  string
}

func (f *fakeLayerFSCaller) Call(_ context.Context, _ []byte, out any, _ ...string) error {
	f.calls.Add(1)
	raw, _ := json.Marshal(map[string]any{"text": f.text, "binary": false})
	return json.Unmarshal(raw, out)
}

func TestDotMSnifferDeletedLayerFSAndSnapshotCaching(t *testing.T) {
	t.Run("deleted .m file sniffs deleted diff line 1", func(t *testing.T) {
		input := &source.ReviewInput{
			Diff: &diff.Set{Files: []*diff.File{{
				Path:   "old.m",
				Status: diff.StatusDeleted,
				Hunks: []*diff.Hunk{{
					BaseStart: 1,
					BaseCount: 1,
					Lines:     []diff.Line{{Kind: diff.LineRemoved, BaseLine: 1, Text: "#import <Foundation/Foundation.h>"}},
				}},
			}}},
		}
		if got := NewChecklistResolver(input, false).Resolve("old.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected deleted ObjC .m file to resolve as Objective-C, got %q", got)
		}
	})

	t.Run("external LayerFS .m file reads head via FS QuickPeeker and caches per snapshot", func(t *testing.T) {
		caller := &fakeLayerFSCaller{text: "#import <UIKit/UIKit.h>\n@implementation A\n@end\n"}
		snapCfg := &layerfs.Snapshot{
			Client:  caller,
			Project: "store/proj",
			Head:    "main",
			HeadSHA: "abc123",
			Backend: "layerfs-strict",
		}
		input := &source.ReviewInput{
			Mode: source.ModeLayerFS,
			FS:   tools.NewLayerFSBackend(snapCfg, nil, "", nil),
			Diff: &diff.Set{Files: []*diff.File{{
				Path:   "ios/view.m",
				Status: diff.StatusModified,
				Hunks:  []*diff.Hunk{{HeadStart: 20, HeadCount: 1}},
			}}},
		}
		snap := newChecklistSnapshot(context.Background(), input, false, DefaultChecklistByteCap)
		if got := snap.RenderReviewSection([]string{"ios/view.m"}); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected LayerFS ObjC sniff, got:\n%s", got)
		}
		_ = snap.RenderSurveySection([]string{"ios/view.m"})
		if caller.calls.Load() != 1 {
			t.Fatalf("expected exactly 1 LayerFS sniff call across snapshot reuse, got %d", caller.calls.Load())
		}
	})

	t.Run("frozen ModeWorktree peeks via FS and never reads live disk", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "ios"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Live disk has MATLAB code, while frozen LayerFS snapshot has Objective-C.
		if err := os.WriteFile(filepath.Join(dir, "ios", "view.m"), []byte("function y = f(x)\ny = x + 1;\nend\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		caller := &fakeLayerFSCaller{text: "#import <UIKit/UIKit.h>\n@implementation View\n@end\n"}
		snapCfg := &layerfs.Snapshot{
			Client:  caller,
			Project: "margo/repo_1",
			Head:    "wt_1",
			GitDir:  dir,
			Backend: "layerfs-strict",
		}
		input := &source.ReviewInput{
			Mode:    source.ModeWorktree,
			RepoDir: dir,
			MainDir: dir,
			FS:      tools.NewLayerFSBackend(snapCfg, nil, dir, nil),
			Diff: &diff.Set{Files: []*diff.File{{
				Path:   "ios/view.m",
				Status: diff.StatusModified,
				Hunks:  []*diff.Hunk{{HeadStart: 20, HeadCount: 1}},
			}}},
		}
		if !input.IsFrozen() {
			t.Fatal("expected LayerFS ModeWorktree input to be frozen")
		}
		got := NewChecklistResolver(input, false).Resolve("ios/view.m")
		if !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected frozen worktree to sniff via FS (Objective-C), not live disk (MATLAB), got:\n%s", got)
		}
		if caller.calls.Load() != 1 {
			t.Fatalf("expected 1 LayerFS peek call, got %d", caller.calls.Load())
		}
	})

	t.Run("git-tree backend peeks committed head and base instead of live disk", func(t *testing.T) {
		dir := t.TempDir()
		git := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("git %v: %v: %s", args, err, out)
			}
			return strings.TrimSpace(string(out))
		}
		git("init")
		if err := os.WriteFile(filepath.Join(dir, "deleted.m"), []byte("#import <Foundation/Foundation.h>\n@interface Old\n@end\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "keep.m"), []byte("function y = f(x)\ny = x;\nend\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "deleted.m", "keep.m")
		git("-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "base")
		baseSHA := git("rev-parse", "HEAD")

		if err := os.Remove(filepath.Join(dir, "deleted.m")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "keep.m"), []byte("#import <UIKit/UIKit.h>\n@implementation Keep\n@end\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("-c", "user.name=test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-m", "head")
		headSHA := git("rev-parse", "HEAD")

		// Mutate live disk to MATLAB so reading live disk would misclassify keep.m.
		if err := os.WriteFile(filepath.Join(dir, "keep.m"), []byte("function y = live(x)\ny = x;\nend\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		input := &source.ReviewInput{
			Mode:    source.ModeRange,
			RepoDir: dir,
			MainDir: dir,
			Base:    baseSHA,
			Head:    headSHA,
			FS:      tools.NewGitTreeBackend(dir, baseSHA, headSHA, nil),
			Diff: &diff.Set{Files: []*diff.File{
				{Path: "keep.m", Status: diff.StatusModified, Hunks: []*diff.Hunk{{HeadStart: 20, HeadCount: 1}}},
				{Path: "deleted.m", Status: diff.StatusDeleted, Hunks: []*diff.Hunk{{BaseStart: 20, BaseCount: 1}}},
			}},
		}
		resolver := NewChecklistResolver(input, false)
		if got := resolver.Resolve("keep.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected git-tree head sniff to resolve Objective-C, got:\n%s", got)
		}
		if got := resolver.Resolve("deleted.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected git-tree deleted base sniff to resolve Objective-C, got:\n%s", got)
		}
	})

	t.Run("non-QuickPeeker backend falls back to ReadHead and ReadBase", func(t *testing.T) {
		backend := minimalCodeFSBackend{
			head: map[string]codefs.FileBlob{
				"head.m": {Content: "\n#import <UIKit/UIKit.h>\n@end\n"},
			},
			base: map[string]codefs.FileBlob{
				"gone.m": {Content: "// ObjC deleted file\n"},
			},
		}
		input := &source.ReviewInput{
			Mode: source.ModeWorktree,
			FS:   backend,
			Diff: &diff.Set{Files: []*diff.File{
				{Path: "head.m", Status: diff.StatusModified, Hunks: []*diff.Hunk{{HeadStart: 20, HeadCount: 1}}},
				{Path: "gone.m", Status: diff.StatusDeleted, Hunks: []*diff.Hunk{{BaseStart: 20, BaseCount: 1}}},
			}},
		}
		resolver := NewChecklistResolver(input, false)
		if got := resolver.Resolve("head.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected ReadHead fallback to resolve Objective-C, got:\n%s", got)
		}
		if got := resolver.Resolve("gone.m"); !strings.Contains(got, "# Objective-C") {
			t.Fatalf("expected ReadBase fallback to resolve Objective-C, got:\n%s", got)
		}
	})

	t.Run("Run surfaces ChecklistWarnings in Result.Warnings", func(t *testing.T) {
		input := testInput()
		input.ChecklistWarnings = []string{"ignored invalid .margo/checklists.json from base revision"}
		stream := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			return terminalEvents("", `{"findings":[],"assessment":{"verdict":"approved","summary":"ok","direction":""}}`)
		}}
		res, err := Run(t.Context(), Options{Input: input, Plan: "groups", Client: stream, Model: "fake", Language: "en"})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "ignored invalid .margo/checklists.json") {
			t.Fatalf("expected ChecklistWarnings in Result.Warnings, got %+v", res.Warnings)
		}
	})
}

// minimalCodeFSBackend implements only the core codefs.Backend interface (no QuickPeeker).
type minimalCodeFSBackend struct {
	head map[string]codefs.FileBlob
	base map[string]codefs.FileBlob
}

func (m minimalCodeFSBackend) Name() string              { return "minimal" }
func (m minimalCodeFSBackend) Identity() codefs.Identity { return codefs.Identity{Backend: "minimal"} }
func (m minimalCodeFSBackend) IsFrozen() bool            { return true }
func (m minimalCodeFSBackend) ReadHead(_ context.Context, rel string) (codefs.FileBlob, error) {
	blob, ok := m.head[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return blob, nil
}
func (m minimalCodeFSBackend) ReadBase(_ context.Context, rel string) (codefs.FileBlob, error) {
	blob, ok := m.base[rel]
	if !ok {
		return codefs.FileBlob{}, os.ErrNotExist
	}
	return blob, nil
}
func (m minimalCodeFSBackend) FindFiles(context.Context, string) ([]string, error) { return nil, nil }
func (m minimalCodeFSBackend) FindBaseFiles(context.Context, string) ([]string, error) {
	return nil, nil
}
func (m minimalCodeFSBackend) Grep(context.Context, codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return nil, nil
}
func (m minimalCodeFSBackend) GrepBase(context.Context, codefs.GrepRequest) ([]codefs.GrepMatch, error) {
	return nil, nil
}
