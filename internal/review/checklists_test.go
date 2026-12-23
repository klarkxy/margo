package review

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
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
		{"empty file", "   \n\t\n", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := looksLikeObjC(firstNonBlankLine(tc.content))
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
	groups := plan.Groups(input.Diff.Reviewed(), plan.DefaultGroupDiffBudget)

	revTask := ReviewTask(groups[0], len(groups), true, "en")
	survTask := SurveyTaskForInput(input, "en")
	dirTask := DirectionTaskForInput(input, []Direction{{
		Name:      "SQL locks",
		Focus:     "Check `db/001.sql` lock safety",
		Questions: []string{"Does the migration lock writes?"},
	}}, 1, "en")

	for name, task := range map[string]string{
		"review":    revTask,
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
	groups := plan.Groups(baseInput.Diff.Reviewed(), plan.DefaultGroupDiffBudget)
	if ComputeInputFingerprint(common, optsA, groups, false) == ComputeInputFingerprint(common, optsB, groups, false) {
		t.Fatal("toggling DisableBuiltInChecklists must change checkpoint fingerprint")
	}
}
