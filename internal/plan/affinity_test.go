package plan

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func diffFile(path string, lines ...diff.Line) *diff.File {
	f := &diff.File{Path: path, Status: diff.StatusModified}
	h := &diff.Hunk{BaseStart: 1, HeadStart: 1}
	base, head := 1, 1
	for _, l := range lines {
		switch l.Kind {
		case diff.LineAdded:
			l.HeadLine = head
			head++
			f.Added++
			h.HeadCount++
		case diff.LineRemoved:
			l.BaseLine = base
			base++
			f.Deleted++
			h.BaseCount++
		default:
			l.Kind = diff.LineContext
			l.BaseLine = base
			l.HeadLine = head
			base++
			head++
			h.BaseCount++
			h.HeadCount++
		}
		h.Lines = append(h.Lines, l)
	}
	f.Hunks = []*diff.Hunk{h}
	return f
}

func addedFile(path string, textLines ...string) *diff.File {
	lines := make([]diff.Line, 0, len(textLines))
	for _, t := range textLines {
		lines = append(lines, diff.Line{Kind: diff.LineAdded, Text: t})
	}
	return diffFile(path, lines...)
}

func padLines(prefix string, count int) []string {
	out := make([]string, count)
	for i := range count {
		out[i] = fmt.Sprintf("%s_%d", prefix, i)
	}
	return out
}

func sameGroup(groups []Group, pathA, pathB string) bool {
	for _, g := range groups {
		paths := g.Paths()
		if slices.Contains(paths, pathA) && slices.Contains(paths, pathB) {
			return true
		}
	}
	return false
}

func TestGroupsCrossDirectoryTestSourcePairs(t *testing.T) {
	cases := []struct {
		name string
		src  string
		test string
	}{
		{"go_cross_dir", "src/alpha/foo.go", "tests/alpha/foo_test.go"},
		{"java_suffix", "src/main/java/com/acme/Order.java", "src/test/java/com/acme/OrderTest.java"},
		{"python_prefix_underscore", "src/parser.py", "tests/test_parser.py"},
		{"python_prefix_hyphen", "src/lexer.py", "tests/test-lexer.py"},
		{"ts_spec_cross_dir", "src/utils/format.ts", "tests/utils/format.spec.ts"},
		{"tsx_dunder_tests", "pkg/ui/button.tsx", "pkg/ui/__tests__/button.test.tsx"},
		{"js_hyphen_spec", "lib/math.js", "spec/math-spec.js"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := addedFile(tc.src, padLines("a", 25)...)
			tst := addedFile(tc.test, padLines("b", 25)...)
			other := addedFile("unrelated/other.go", padLines("c", 25)...)
			// Budget fits two files comfortably, not three (prevents small-group merging).
			budget := len(diff.Numbered([]*diff.File{src, tst})) + 20
			groups := Groups([]*diff.File{src, tst, other}, budget)
			if len(groups) != 2 {
				t.Fatalf("got %d groups (%v), want 2", len(groups), groups)
			}
			if !sameGroup(groups, tc.src, tc.test) {
				t.Fatalf("%s and %s were split across groups: %#v", tc.src, tc.test, groups)
			}
			if sameGroup(groups, tc.src, other.Path) {
				t.Fatalf("unrelated file merged with pair: %#v", groups)
			}
		})
	}
}

func TestGroupsDisambiguateMirroredDirectoryStems(t *testing.T) {
	aSrc := addedFile("src/a/foo.ts", padLines("a", 20)...)
	aTest := addedFile("tests/a/foo.spec.ts", padLines("b", 20)...)
	bSrc := addedFile("src/b/foo.ts", padLines("c", 20)...)
	bTest := addedFile("tests/b/foo.spec.ts", padLines("d", 20)...)
	budget := len(diff.Numbered([]*diff.File{aSrc, aTest})) + 20

	groups := Groups([]*diff.File{aSrc, aTest, bSrc, bTest}, budget)
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2", len(groups))
	}
	if !sameGroup(groups, aSrc.Path, aTest.Path) || !sameGroup(groups, bSrc.Path, bTest.Path) {
		t.Fatalf("mirrored dirs did not pair cleanly: %#v", groups)
	}
	if sameGroup(groups, aSrc.Path, bTest.Path) {
		t.Fatalf("cross-paired unrelated dirs: %#v", groups)
	}
}

func TestGroupsHeaderSourcePairs(t *testing.T) {
	cases := []struct {
		name   string
		header string
		source string
	}{
		{"c_same_dir", "net/conn.h", "net/conn.c"},
		{"cpp_cross_dir", "include/net/codec.hpp", "src/net/codec.cpp"},
		{"hh_cc_cross_dir", "include/audio/dsp.hh", "src/audio/dsp.cc"},
		{"objc_mm_pair", "ios/bridge.h", "ios/bridge.mm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hdr := addedFile(tc.header, padLines("h", 25)...)
			src := addedFile(tc.source, padLines("s", 25)...)
			other := addedFile("z/unrelated.go", padLines("u", 25)...)
			budget := len(diff.Numbered([]*diff.File{hdr, src})) + 20
			groups := Groups([]*diff.File{hdr, src, other}, budget)
			if len(groups) != 2 {
				t.Fatalf("got %d groups, want 2", len(groups))
			}
			if !sameGroup(groups, tc.header, tc.source) {
				t.Fatalf("%s and %s were not paired: %#v", tc.header, tc.source, groups)
			}
		})
	}
}

func TestGroupsRelativeImportsAndIncludes(t *testing.T) {
	t.Run("ts_js_to_ts_import", func(t *testing.T) {
		caller := addedFile("web/pages/home.ts", append([]string{`import { formatPrice } from '../shared/money.js';`}, padLines("a", 25)...)...)
		target := addedFile("web/shared/money.ts", append([]string{`export function formatPrice(n: number) { return n; }`}, padLines("b", 25)...)...)
		other := addedFile("web/other/noise.ts", padLines("c", 25)...)
		budget := len(diff.Numbered([]*diff.File{caller, target})) + 20
		groups := Groups([]*diff.File{caller, target, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, caller.Path, target.Path) {
			t.Fatalf("TS .js -> .ts relative import did not pair: %#v", groups)
		}
	})

	t.Run("ts_extensionless_import", func(t *testing.T) {
		caller := addedFile("app/feature/view.tsx", append([]string{`import { apiClient } from '../net/client';`}, padLines("a", 25)...)...)
		target := addedFile("app/net/client.ts", padLines("b", 25)...)
		other := addedFile("app/misc/other.ts", padLines("c", 25)...)
		budget := len(diff.Numbered([]*diff.File{caller, target})) + 20
		groups := Groups([]*diff.File{caller, target, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, caller.Path, target.Path) {
			t.Fatalf("TS extensionless relative import did not pair: %#v", groups)
		}
	})

	t.Run("cpp_include_link", func(t *testing.T) {
		hdr := addedFile("include/codec_defs.h", padLines("h", 25)...)
		src := addedFile("engine/decoder.cpp", append([]string{`#include "../include/codec_defs.h"`}, padLines("s", 25)...)...)
		other := addedFile("engine/other.cpp", padLines("o", 25)...)
		budget := len(diff.Numbered([]*diff.File{hdr, src})) + 20
		groups := Groups([]*diff.File{hdr, src, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, hdr.Path, src.Path) {
			t.Fatalf("C++ #include link did not pair: %#v", groups)
		}
	})

	t.Run("python_relative_import", func(t *testing.T) {
		caller := addedFile("pkg/api/handler.py", append([]string{`from ..core.auth import verify_token`}, padLines("a", 25)...)...)
		target := addedFile("pkg/core/auth.py", padLines("b", 25)...)
		other := addedFile("pkg/misc/other.py", padLines("c", 25)...)
		budget := len(diff.Numbered([]*diff.File{caller, target})) + 20
		groups := Groups([]*diff.File{caller, target, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, caller.Path, target.Path) {
			t.Fatalf("Python relative import did not pair: %#v", groups)
		}
	})
}

func TestGroupsSharedChangedSymbolsAndInterfaceCaller(t *testing.T) {
	t.Run("shared_symbols_merge_across_dirs", func(t *testing.T) {
		a := addedFile("alpha/producer.go", append([]string{"BuildPipeline(RetryBudget)"}, padLines("x", 25)...)...)
		b := addedFile("zeta/consumer.go", append([]string{"BuildPipeline(RetryBudget)"}, padLines("y", 25)...)...)
		other := addedFile("middle/other.go", padLines("z", 25)...)
		budget := len(diff.Numbered([]*diff.File{a, b})) + 20
		groups := Groups([]*diff.File{a, b, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, a.Path, b.Path) {
			t.Fatalf("shared changed symbols did not pair: %#v", groups)
		}
	})

	t.Run("interface_schema_and_caller", func(t *testing.T) {
		schema := addedFile("proto/billing.proto", append([]string{"message InvoiceLedger {"}, padLines("p", 25)...)...)
		caller := addedFile("internal/service/charge.go", append([]string{"var ledger InvoiceLedger"}, padLines("q", 25)...)...)
		other := addedFile("internal/other/misc.go", padLines("r", 25)...)
		budget := len(diff.Numbered([]*diff.File{schema, caller})) + 20
		groups := Groups([]*diff.File{schema, caller, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, schema.Path, caller.Path) {
			t.Fatalf("schema and caller did not pair: %#v", groups)
		}
	})

	t.Run("high_fanout_symbol_does_not_merge", func(t *testing.T) {
		var files []*diff.File
		for i := range maxEvidenceFanout + 1 {
			files = append(files, addedFile(fmt.Sprintf("dir%02d/f.go", i), append([]string{"CommonHelper(SharedFlag)"}, padLines("k", 25)...)...))
		}
		budget := len(diff.NumberedFile(files[0], nil)) + 20
		groups := Groups(files, budget)
		if len(groups) != maxEvidenceFanout+1 {
			t.Fatalf("high-fanout symbol caused unexpected merges: got %d groups, want %d", len(groups), maxEvidenceFanout+1)
		}
	})

	t.Run("max_evidence_files_bound", func(t *testing.T) {
		files := make([]*diff.File, maxEvidenceFiles+3)
		for i := range maxEvidenceFiles + 1 {
			files[i] = addedFile(fmt.Sprintf("d%03d/f.go", i), fmt.Sprintf("UniquePair%d(ArgPair%d)", i/2, i/2))
		}
		// Even above maxEvidenceFiles, path-level test/source pairing must still work.
		src := addedFile("zsrc/widget.go", padLines("w", 10)...)
		tst := addedFile("ztests/widget_test.go", padLines("t", 10)...)
		files[maxEvidenceFiles+1] = src
		files[maxEvidenceFiles+2] = tst

		budget := len(diff.Numbered([]*diff.File{src, tst})) + 10
		// Make singletons larger than budget/4 so small-group merge doesn't mask pairing.
		for i := range maxEvidenceFiles + 1 {
			files[i] = addedFile(fmt.Sprintf("d%03d/f.go", i), append([]string{fmt.Sprintf("UniquePair%d(ArgPair%d)", i/2, i/2)}, padLines("p", 12)...)...)
		}
		groups := Groups(files, budget)
		if sameGroup(groups, "d000/f.go", "d001/f.go") {
			t.Fatalf("exceeding maxEvidenceFiles should skip shared-symbol postings")
		}
		if !sameGroup(groups, src.Path, tst.Path) {
			t.Fatalf("path-level test/source pair broke when len(files) > maxEvidenceFiles")
		}
	})

	t.Run("high_stem_fanout_keeps_same_dir_and_mirrored_pairs", func(t *testing.T) {
		var files []*diff.File
		for i := range maxEvidenceFanout + 2 {
			files = append(files,
				addedFile(fmt.Sprintf("pkg%02d/index.go", i), padLines(fmt.Sprintf("a%d", i), 20)...),
				addedFile(fmt.Sprintf("pkg%02d/index_test.go", i), padLines(fmt.Sprintf("b%d", i), 20)...),
			)
		}
		budget := len(diff.Numbered(files[:2])) + 20
		groups := Groups(files, budget)
		if len(groups) != maxEvidenceFanout+2 {
			t.Fatalf("got %d groups, want %d (one per dir pair)", len(groups), maxEvidenceFanout+2)
		}
		for i := range maxEvidenceFanout + 2 {
			src := fmt.Sprintf("pkg%02d/index.go", i)
			tst := fmt.Sprintf("pkg%02d/index_test.go", i)
			if !sameGroup(groups, src, tst) {
				t.Fatalf("high-fanout stem broke same-dir pair %s / %s", src, tst)
			}
		}
	})

	t.Run("block_comment_and_docstring_files_keep_symbol_affinity", func(t *testing.T) {
		a := diffFile("alpha/service.go",
			diff.Line{Kind: diff.LineContext, Text: "/* package doc comment */"},
			diff.Line{Kind: diff.LineAdded, Text: "func SyncInvoice(LedgerEntry) {}"},
		)
		b := diffFile("zeta/caller.go",
			diff.Line{Kind: diff.LineContext, Text: "/*"},
			diff.Line{Kind: diff.LineContext, Text: " * caller notes"},
			diff.Line{Kind: diff.LineContext, Text: " */"},
			diff.Line{Kind: diff.LineAdded, Text: "SyncInvoice(LedgerEntry)"},
		)
		// Pad both so small-group merge won't combine with unrelated file.
		a.Hunks[0].Lines = append(a.Hunks[0].Lines, addedFile("a", padLines("p", 25)...).Hunks[0].Lines...)
		b.Hunks[0].Lines = append(b.Hunks[0].Lines, addedFile("b", padLines("q", 25)...).Hunks[0].Lines...)
		other := addedFile("mid/other.go", padLines("r", 25)...)
		budget := len(diff.Numbered([]*diff.File{a, b})) + 20
		groups := Groups([]*diff.File{a, b, other}, budget)
		if len(groups) != 2 || !sameGroup(groups, a.Path, b.Path) {
			t.Fatalf("block comments broke shared-symbol pairing: %#v", groups)
		}
	})
}

func TestGroupsRespectBudgetAndRenderedFits(t *testing.T) {
	src := addedFile("pkg/foo.go", padLines("a", 30)...)
	tst := addedFile("pkg/foo_test.go", padLines("b", 30)...)
	pairSize := len(diff.Numbered([]*diff.File{src, tst}))

	// Budget strictly smaller than pairSize must keep them separate and never exceed budget.
	groups := Groups([]*diff.File{src, tst}, pairSize-1)
	if len(groups) != 2 {
		t.Fatalf("got %d groups, want 2 when pair exceeds budget", len(groups))
	}
	for _, g := range groups {
		if g.Size() > pairSize-1 {
			t.Fatalf("group %d exceeded budget %d: got %d", g.Index, pairSize-1, g.Size())
		}
	}

	// Custom Fits callback accounting for rendered prompt overhead prevents over-budget merge.
	const overhead = 100
	const promptLimit = 400
	smallA := addedFile("a/one.go", "func SharedAlpha(SharedBeta int) {}")
	smallB := addedFile("b/two.go", "func Call() { SharedAlpha(SharedBeta) }")
	fits := func(g Group, _ int) bool {
		return overhead+len(strings.Join(g.Paths(), "\n"))+g.Size() <= promptLimit
	}
	if !fits(Group{Items: []Item{{File: smallA}}}, promptLimit) || !fits(Group{Items: []Item{{File: smallB}}}, promptLimit) {
		t.Fatal("singletons should fit custom prompt budget")
	}
	// Shrink limit so pair does not fit even though diff size is well below DefaultGroupDiffBudget.
	tightLimit := overhead + len(smallA.Path) + len(smallB.Path) + 1 + len(diff.Numbered([]*diff.File{smallA, smallB})) - 1
	tightFits := func(g Group, _ int) bool {
		return overhead+len(strings.Join(g.Paths(), "\n"))+g.Size() <= tightLimit
	}
	optsGroups := GroupsWithOptions([]*diff.File{smallA, smallB}, Options{Budget: DefaultGroupDiffBudget, Fits: tightFits})
	if len(optsGroups) != 2 {
		t.Fatalf("custom Fits did not block oversized merge: got %d groups", len(optsGroups))
	}
	for _, g := range optsGroups {
		if !tightFits(g, tightLimit) {
			t.Fatalf("group %d violated Fits predicate", g.Index)
		}
	}
}

func TestGroupsAndHintsDeterministicAcrossPermutations(t *testing.T) {
	base := []*diff.File{
		addedFile("src/main/java/Order.java", append([]string{"class OrderService {}"}, padLines("a", 15)...)...),
		addedFile("src/test/java/OrderTest.java", append([]string{"OrderService()"}, padLines("b", 15)...)...),
		addedFile("include/codec.hpp", padLines("c", 15)...),
		addedFile("src/codec.cpp", append([]string{`#include "../include/codec.hpp"`}, padLines("d", 15)...)...),
		diffFile("old/mover.go", diff.Line{Kind: diff.LineRemoved, Text: "func MigrateToken() {}"}),
		diffFile("new/mover.go", diff.Line{Kind: diff.LineAdded, Text: "func MigrateToken() {}"}),
		addedFile("cfg/app.yaml", "timeout_ms: 5000", "retry_limit: 3"),
		diffFile("notes/comment.go", diff.Line{Kind: diff.LineAdded, Text: "// clarify lifecycle"}),
	}
	budget := 900
	wantGroups := Groups(base, budget)
	wantHints := ChangeHints(base, DefaultHintMaxBytes)

	rng := rand.New(rand.NewPCG(42, 99))
	for iter := range 20 {
		perm := append([]*diff.File(nil), base...)
		rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		gotGroups := Groups(perm, budget)
		if len(gotGroups) != len(wantGroups) {
			t.Fatalf("iter %d: group count %d != %d", iter, len(gotGroups), len(wantGroups))
		}
		for i := range wantGroups {
			if !slices.Equal(gotGroups[i].Paths(), wantGroups[i].Paths()) || gotGroups[i].Index != wantGroups[i].Index {
				t.Fatalf("iter %d group %d: got %v, want %v", iter, i, gotGroups[i].Paths(), wantGroups[i].Paths())
			}
		}
		if gotHints := ChangeHints(perm, DefaultHintMaxBytes); gotHints != wantHints {
			t.Fatalf("iter %d: hints differed:\ngot:\n%s\nwant:\n%s", iter, gotHints, wantHints)
		}
	}
}
