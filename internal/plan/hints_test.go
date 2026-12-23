package plan

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func TestIsCommentOnlyAndDirectives(t *testing.T) {
	cases := []struct {
		name string
		file *diff.File
		want bool
	}{
		{
			name: "go_ordinary_comment_from_line_1",
			file: &diff.File{
				Path:   "pkg/foo.go",
				Status: diff.StatusModified,
				Hunks: []*diff.Hunk{{
					BaseStart: 1, BaseCount: 3, HeadStart: 1, HeadCount: 3,
					Lines: []diff.Line{
						{Kind: diff.LineContext, Text: "package foo", BaseLine: 1, HeadLine: 1},
						{Kind: diff.LineRemoved, Text: "// old explanation", BaseLine: 2},
						{Kind: diff.LineAdded, Text: "// updated explanation", HeadLine: 2},
						{Kind: diff.LineContext, Text: "func Run() {}", BaseLine: 3, HeadLine: 3},
					},
				}},
			},
			want: true,
		},
		{
			name: "go_mid_file_unseen_context_is_conservative",
			file: &diff.File{
				Path:   "pkg/rawstring.go",
				Status: diff.StatusModified,
				Hunks: []*diff.Hunk{{
					BaseStart: 19, BaseCount: 1, HeadStart: 19, HeadCount: 1,
					Lines: []diff.Line{
						{Kind: diff.LineRemoved, Text: "//old.example/path", BaseLine: 19},
						{Kind: diff.LineAdded, Text: "//new.example/path", HeadLine: 19},
					},
				}},
			},
			want: false,
		},
		{
			name: "python_type_ignore_directive",
			file: diffFile("app/worker.py", diff.Line{Kind: diff.LineAdded, Text: "# type: ignore[attr-defined]"}),
			want: false,
		},
		{
			name: "python_pyright_directive",
			file: diffFile("app/worker.py", diff.Line{Kind: diff.LineAdded, Text: "# pyright: strict"}),
			want: false,
		},
		{
			name: "ruby_shareable_constant_value",
			file: diffFile("lib/run.rb", diff.Line{Kind: diff.LineAdded, Text: "# shareable_constant_value: literal"}),
			want: false,
		},
		{
			name: "ruby_sorbet_typed",
			file: diffFile("lib/run.rb", diff.Line{Kind: diff.LineAdded, Text: "# typed: strict"}),
			want: false,
		},
		{
			name: "rust_triple_slash_doctest_comment",
			file: diffFile("src/lib.rs", diff.Line{Kind: diff.LineAdded, Text: "/// let x = 1;"}),
			want: false,
		},
		{
			name: "rust_inner_doc_comment",
			file: diffFile("src/lib.rs", diff.Line{Kind: diff.LineAdded, Text: "//! Module doctest"}),
			want: false,
		},
		{
			name: "rust_ordinary_comment",
			file: diffFile("src/lib.rs", diff.Line{Kind: diff.LineAdded, Text: "// ordinary implementation note"}),
			want: true,
		},
		{
			name: "py_ordinary_comment",
			file: diffFile("app/worker.py", diff.Line{Kind: diff.LineAdded, Text: "# clarify retry backoff"}),
			want: true,
		},
		{
			name: "ts_ordinary_comment",
			file: diffFile("web/app.ts", diff.Line{Kind: diff.LineAdded, Text: "// note about state"}),
			want: true,
		},
		{
			name: "rb_ordinary_comment",
			file: diffFile("lib/job.rb", diff.Line{Kind: diff.LineAdded, Text: "# ordinary note"}),
			want: true,
		},
		{
			name: "go_embed_directive",
			file: diffFile("pkg/assets.go", diff.Line{Kind: diff.LineAdded, Text: "//go:embed templates/*.md"}),
			want: false,
		},
		{
			name: "go_build_directive",
			file: diffFile("pkg/os.go", diff.Line{Kind: diff.LineAdded, Text: "//go:build linux"}),
			want: false,
		},
		{
			name: "go_legacy_plus_build",
			file: diffFile("pkg/os.go", diff.Line{Kind: diff.LineAdded, Text: "// +build darwin"}),
			want: false,
		},
		{
			name: "go_cgo_directive",
			file: diffFile("pkg/ffi.go", diff.Line{Kind: diff.LineAdded, Text: "// #cgo LDFLAGS: -lm"}),
			want: false,
		},
		{
			name: "go_cgo_directive_no_space",
			file: diffFile("pkg/ffi.go", diff.Line{Kind: diff.LineAdded, Text: "//#cgo CFLAGS: -O2"}),
			want: false,
		},
		{
			name: "go_generate_directive",
			file: diffFile("pkg/gen.go", diff.Line{Kind: diff.LineAdded, Text: "//go:generate stringer -type=Mode"}),
			want: false,
		},
		{
			name: "ts_expect_error_directive",
			file: diffFile("web/app.ts", diff.Line{Kind: diff.LineAdded, Text: "// @ts-expect-error narrow union"}),
			want: false,
		},
		{
			name: "ts_ignore_directive",
			file: diffFile("web/app.tsx", diff.Line{Kind: diff.LineAdded, Text: "//@ts-ignore legacy api"}),
			want: false,
		},
		{
			name: "js_removed_ts_check_directive",
			file: diffFile("web/check.js",
				diff.Line{Kind: diff.LineRemoved, Text: "// @ts-check"},
				diff.Line{Kind: diff.LineAdded, Text: "// regular comment"},
			),
			want: false,
		},
		{
			name: "ts_triple_slash_reference",
			file: diffFile("web/types.ts", diff.Line{Kind: diff.LineAdded, Text: `/// <reference path="./env.d.ts" />`}),
			want: false,
		},
		{
			name: "python_shebang",
			file: diffFile("scripts/run.py", diff.Line{Kind: diff.LineAdded, Text: "#!/usr/bin/env python3"}),
			want: false,
		},
		{
			name: "python_coding_directive",
			file: diffFile("scripts/run.py", diff.Line{Kind: diff.LineAdded, Text: "# -*- coding: utf-8 -*-"}),
			want: false,
		},
		{
			name: "ruby_encoding_directive",
			file: diffFile("lib/run.rb", diff.Line{Kind: diff.LineAdded, Text: "# encoding: utf-8"}),
			want: false,
		},
		{
			name: "ruby_frozen_string_literal",
			file: diffFile("lib/run.rb", diff.Line{Kind: diff.LineAdded, Text: "# frozen_string_literal: true"}),
			want: false,
		},
		{
			name: "mixed_comment_and_code",
			file: diffFile("pkg/foo.go",
				diff.Line{Kind: diff.LineAdded, Text: "// comment"},
				diff.Line{Kind: diff.LineAdded, Text: "return nil"},
			),
			want: false,
		},
		{
			name: "whitespace_only",
			file: diffFile("pkg/foo.go", diff.Line{Kind: diff.LineAdded, Text: "   "}),
			want: false,
		},
		{
			name: "block_comment_delimiter_is_conservative",
			file: diffFile("pkg/foo.go",
				diff.Line{Kind: diff.LineContext, Text: "/* block"},
				diff.Line{Kind: diff.LineAdded, Text: "// inside"},
			),
			want: false,
		},
		{
			name: "renamed_file_not_comment_only",
			file: &diff.File{
				Path: "pkg/new.go", OldPath: "pkg/old.go", Status: diff.StatusRenamed,
				Hunks: []*diff.Hunk{{Lines: []diff.Line{{Kind: diff.LineAdded, Text: "// moved"}}}},
			},
			want: false,
		},
		{
			name: "markdown_not_comment_only",
			file: diffFile("README.md", diff.Line{Kind: diff.LineAdded, Text: "// note"}),
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCommentOnly(tc.file); got != tc.want {
				t.Fatalf("IsCommentOnly(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func commentFile(path string, lines int) *diff.File {
	text := make([]string, lines)
	for i := range lines {
		text[i] = fmt.Sprintf("// documentation note %d", i)
	}
	return addedFile(path, text...)
}

func TestCappedDemotesCommentOnlyBeforeLogicGroups(t *testing.T) {
	// Logic files are LARGER than comment-only files. Without demotion, Capped
	// would drop the larger logic groups and keep the smaller comment-only groups.
	logic1 := addedFile("a/logic1.go", padLines("logicA", 40)...)
	logic2 := addedFile("b/logic2.go", padLines("logicB", 40)...)
	logic3 := addedFile("c/logic3.go", padLines("logicC", 40)...)
	directive := addedFile("d/build_tag.go", append([]string{"//go:build linux"}, padLines("// note", 35)...)...)
	comment1 := commentFile("e/comments1.go", 20)
	comment2 := commentFile("f/comments2.go", 20)

	budget := len(diff.NumberedFile(logic1, nil)) + 20
	kept, dropped := Capped([]*diff.File{logic1, logic2, logic3, directive, comment1, comment2}, budget, budget, 4)
	if len(kept) != 4 {
		t.Fatalf("kept %d groups, want 4", len(kept))
	}
	var keptPaths, droppedPaths []string
	for _, g := range kept {
		keptPaths = append(keptPaths, g.Paths()...)
	}
	for _, g := range dropped {
		droppedPaths = append(droppedPaths, g.Paths()...)
	}
	for _, mustKeep := range []string{logic1.Path, logic2.Path, logic3.Path, directive.Path} {
		if !slices.Contains(keptPaths, mustKeep) {
			t.Fatalf("logic/directive file %s was dropped; kept=%v dropped=%v", mustKeep, keptPaths, droppedPaths)
		}
	}
	for _, mustDrop := range []string{comment1.Path, comment2.Path} {
		if !slices.Contains(droppedPaths, mustDrop) {
			t.Fatalf("comment-only file %s was not demoted; kept=%v dropped=%v", mustDrop, keptPaths, droppedPaths)
		}
	}
}

func TestCappedSeparatesInterleavedCommentFileToPreserveLogic(t *testing.T) {
	// a/logic.go and c/logic.go together fit in 1 group, while alphabetical
	// packing with b/comments.go in between would otherwise strand c/logic.go.
	logicA := addedFile("a/logic.go", padLines("alpha", 15)...)
	commentB := commentFile("b/comments.go", 14)
	logicC := addedFile("c/logic.go", padLines("gamma", 15)...)

	budget := len(diff.Numbered([]*diff.File{logicA, logicC}))
	kept, dropped := Capped([]*diff.File{logicA, commentB, logicC}, budget, budget, 1)
	if len(kept) != 1 || len(dropped) != 1 {
		t.Fatalf("kept=%d dropped=%d, want 1 and 1", len(kept), len(dropped))
	}
	if !slices.Equal(kept[0].Paths(), []string{logicA.Path, logicC.Path}) {
		t.Fatalf("kept paths = %v, want both logic files", kept[0].Paths())
	}
	if !slices.Equal(dropped[0].Paths(), []string{commentB.Path}) {
		t.Fatalf("dropped paths = %v, want comment file", dropped[0].Paths())
	}
}

func TestChangeHintsFormatPriorityAndCap(t *testing.T) {
	files := []*diff.File{
		diffFile("pkg/old_policy.go", diff.Line{Kind: diff.LineRemoved, Text: "func EvaluatePolicy(PolicyInput) {}"}),
		diffFile("pkg/new_policy.go", diff.Line{Kind: diff.LineAdded, Text: "func EvaluatePolicy(PolicyInput) {}"}),
		diffFile("config/settings.json",
			diff.Line{Kind: diff.LineRemoved, Text: `  "MAX_RETRIES": "OldSecret"`},
			diff.Line{Kind: diff.LineAdded, Text: `  "MAX_RETRIES": "NewSecret"`},
		),
		addedFile("config/deploy.yaml", "replicas: 3", "timeout_sec: 30"),
		diffFile("pkg/notes.go", diff.Line{Kind: diff.LineAdded, Text: "// explain timeout"}),
		addedFile("pkg/caller.go", "func LaunchWorker(WorkerConfig) {}"),
		addedFile("pkg/worker.go", "func LaunchWorker(WorkerConfig) {}"),
	}

	hints := ChangeHints(files, DefaultHintMaxBytes)
	for _, want := range []string{
		"Automated change hints (verify in code):",
		"- [pkg/old_policy.go -> pkg/new_policy.go] Possible migration: EvaluatePolicy, PolicyInput",
		"- [config/deploy.yaml] Changed config keys: replicas, timeout_sec",
		"- [config/settings.json] Changed config keys: MAX_RETRIES",
		"- [pkg/notes.go] Comment-only change",
		"- [pkg/caller.go, pkg/worker.go] Added: LaunchWorker, WorkerConfig",
	} {
		if !strings.Contains(hints, want) {
			t.Fatalf("missing %q in hints:\n%s", want, hints)
		}
	}
	for _, forbidden := range []string{"OldSecret", "NewSecret"} {
		if strings.Contains(hints, forbidden) {
			t.Fatalf("config value leaked into hints: %q\n%s", forbidden, hints)
		}
	}
	// Migration must appear before config keys, comment-only, and added symbols.
	migIdx := strings.Index(hints, "Possible migration:")
	cfgIdx := strings.Index(hints, "Changed config keys:")
	cmtIdx := strings.Index(hints, "Comment-only change")
	addIdx := strings.Index(hints, "Added:")
	if !(migIdx < cfgIdx && cfgIdx < cmtIdx && cmtIdx < addIdx) {
		t.Fatalf("unexpected priority ordering:\n%s", hints)
	}

	// Enforce strict byte cap on large hint sets.
	var many []*diff.File
	for i := range 40 {
		var keys []string
		for j := range 7 {
			keys = append(keys, fmt.Sprintf("Option%02d_%d_%s: true", i, j, strings.Repeat("xy", 16)))
		}
		many = append(many, addedFile(fmt.Sprintf("cfg/file_%02d.yaml", i), keys...))
	}
	for _, capBytes := range []int{60, 200, 400, 600, DefaultHintMaxBytes} {
		capped := ChangeHints(many, capBytes)
		if len(capped) > capBytes {
			t.Fatalf("cap=%d exceeded: got %d bytes", capBytes, len(capped))
		}
		if capBytes >= 400 && capped == "" {
			t.Fatalf("cap=%d unexpectedly dropped all hints", capBytes)
		}
		if capped != "" && !strings.Contains(capped, "\n- ") {
			t.Fatalf("cap=%d emitted header without any hint lines: %q", capBytes, capped)
		}
	}

	// Empty when no signals apply or when over maxEvidenceFiles.
	if got := ChangeHints([]*diff.File{addedFile("x.go", "x := 1")}, DefaultHintMaxBytes); got != "" {
		t.Fatalf("unexpected hints for single simple file: %q", got)
	}
	oversized := make([]*diff.File, maxEvidenceFiles+1)
	for i := range oversized {
		oversized[i] = addedFile(fmt.Sprintf("f%03d.yaml", i), "key: val")
	}
	if got := ChangeHints(oversized, DefaultHintMaxBytes); got != "" {
		t.Fatalf("expected empty hints above maxEvidenceFiles, got %q", got)
	}
}

func TestChangeHintsIndentedYAMLBlockScalarAndSanitizedPaths(t *testing.T) {
	t.Run("indented_yaml_keys_and_block_scalar_exclusion", func(t *testing.T) {
		wf := diffFile(".github/workflows/ci.yml",
			diff.Line{Kind: diff.LineContext, Text: "jobs:"},
			diff.Line{Kind: diff.LineContext, Text: "  build:"},
			diff.Line{Kind: diff.LineAdded, Text: "    runs-on: ubuntu-latest"},
			diff.Line{Kind: diff.LineAdded, Text: "    timeout-minutes: 15"},
			diff.Line{Kind: diff.LineAdded, Text: "    script: |"},
			diff.Line{Kind: diff.LineAdded, Text: "      InnerShellKey: should_not_appear"},
			diff.Line{Kind: diff.LineAdded, Text: "    env:"},
		)
		hints := ChangeHints([]*diff.File{wf}, DefaultHintMaxBytes)
		if !strings.Contains(hints, "Changed config keys: runs-on, timeout-minutes, script, env") {
			t.Fatalf("missing indented YAML keys:\n%s", hints)
		}
		if strings.Contains(hints, "InnerShellKey") {
			t.Fatalf("YAML block scalar body leaked into config keys:\n%s", hints)
		}
	})

	t.Run("control_chars_in_path_are_escaped", func(t *testing.T) {
		evil := diffFile("dir\n- [fake.go] Possible migration: Injected/evil.go", diff.Line{Kind: diff.LineAdded, Text: "// note"})
		hints := ChangeHints([]*diff.File{evil}, DefaultHintMaxBytes)
		lines := strings.Split(strings.TrimSpace(hints), "\n")
		if len(lines) != 2 {
			t.Fatalf("control character injected extra hint lines (%d lines):\n%s", len(lines), hints)
		}
		if !strings.Contains(lines[1], `dir\n- [fake.go] Possible migration: Injected/evil.go`) {
			t.Fatalf("newline in path was not escaped: %q", lines[1])
		}
	})

	t.Run("docstrings_and_block_comments_do_not_suppress_migration_hints", func(t *testing.T) {
		oldPy := diffFile("old_mod.py",
			diff.Line{Kind: diff.LineContext, Text: `"""Module docstring"""`},
			diff.Line{Kind: diff.LineRemoved, Text: "def RotateSigningKey():"},
			diff.Line{Kind: diff.LineRemoved, Text: `    """Inner FakeSecret docstring"""`},
		)
		newPy := diffFile("new_mod.py",
			diff.Line{Kind: diff.LineContext, Text: `"""New module docstring"""`},
			diff.Line{Kind: diff.LineAdded, Text: "def RotateSigningKey():"},
		)
		hints := ChangeHints([]*diff.File{oldPy, newPy}, DefaultHintMaxBytes)
		if !strings.Contains(hints, "- [old_mod.py -> new_mod.py] Possible migration: RotateSigningKey") {
			t.Fatalf("migration hint lost due to docstring:\n%s", hints)
		}
		if strings.Contains(hints, "FakeSecret") {
			t.Fatalf("docstring text leaked into hints:\n%s", hints)
		}
	})
}
