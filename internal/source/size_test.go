package source

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func TestSymmetricSizeLimitPreservesExclusionReasons(t *testing.T) {
	for _, tc := range []struct {
		file diff.File
		want diff.ExclusionReason
	}{
		{diff.File{Path: "insert.go", Added: 3000}, ""},
		{diff.File{Path: "remove.go", Deleted: 3000}, ""},
		{diff.File{Path: "replace.go", Added: 1500, Deleted: 1500}, ""},
		{diff.File{Path: "insert.go", Added: 3001}, diff.ExclusionSizeLimit},
		{diff.File{Path: "remove.go", Deleted: 3001}, diff.ExclusionSizeLimit},
		{diff.File{Path: "replace.go", Added: 1500, Deleted: 1501}, diff.ExclusionSizeLimit},
		{diff.File{Path: "generated.go", Generated: true, Deleted: 3001}, diff.ExclusionGenerated},
		{diff.File{Path: "binary", Binary: true, Deleted: 3001}, "binary"},
		{diff.File{Path: "package-lock.json", Deleted: 3001}, "lockfile"},
		{diff.File{Path: "ignored", ExcludedReason: "ignored", Deleted: 3001}, "ignored"},
	} {
		ExcludeDiffSet(&diff.Set{Files: []*diff.File{&tc.file}})
		if tc.file.ExcludedReason != tc.want {
			t.Errorf("%s (+%d -%d): reason %q, want %q", tc.file.Path, tc.file.Added, tc.file.Deleted, tc.file.ExcludedReason, tc.want)
		}
	}
}

func TestBulkRemovalsDoNotConsumeReviewBudget(t *testing.T) {
	set := &diff.Set{}
	for i := range 4 {
		// Eligible removals are smaller than each live change. Without
		// secondary priority they would win the size tie-breaker.
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("a%d.go", i), Added: 2, Deleted: 430})
	}
	for i := range 40 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("z%d.go", i), Added: 500})
	}
	ExcludeDiffSet(set)
	if len(set.Reviewed()) != 40 || len(set.Excluded()) != 4 {
		t.Fatalf("reviewed %d files, excluded %d", len(set.Reviewed()), len(set.Excluded()))
	}
	for _, f := range set.Excluded() {
		if f.Deleted != 430 || f.ExcludedReason != diff.ExclusionSizeLimit {
			t.Errorf("unexpected exclusion: %+v", f)
		}
	}
}

func TestForwardingStubsDoNotCrowdOutNewCode(t *testing.T) {
	set := &diff.Set{}
	for i := range 7 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("legacy%d.go", i), Added: 2, Deleted: 2700})
	}
	logic := &diff.File{Path: "z.go", Added: 2900}
	set.Files = append(set.Files, logic)
	ExcludeDiffSet(set)
	if logic.ExcludedReason != "" || len(set.Excluded()) != 1 {
		t.Fatalf("new code exclusion=%q, excluded files=%d", logic.ExcludedReason, len(set.Excluded()))
	}
}

func TestLineBudgetPrefersCodeWithoutReorderingInput(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		set := &diff.Set{}
		for i := range 6 {
			set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("src/f%d.go", i), Added: 3000})
		}
		set.Files = append(set.Files,
			&diff.File{Path: "a.md", Added: 600},
			&diff.File{Path: "b.JSON", Added: 600},
			&diff.File{Path: "c.go", Status: diff.StatusDeleted, Deleted: 600},
			&diff.File{Path: "docs/data.txt", Added: 500},
			&diff.File{Path: "e.csv", Added: 500},
			&diff.File{Path: "z.go", Added: 1500},
			&diff.File{Path: "zz.go", Status: diff.StatusRenamed},
		)
		if reverse {
			slices.Reverse(set.Files)
		}
		original := slices.Clone(set.Files)
		ExcludeDiffSet(set)
		if !slices.Equal(set.Files, original) {
			t.Fatal("input order changed")
		}
		total := 0
		for _, f := range set.Reviewed() {
			total += f.ChangedLines()
		}
		if total != 20000 {
			t.Fatalf("reviewed %d lines, want 20000", total)
		}
		var excluded []string
		for _, f := range set.Excluded() {
			excluded = append(excluded, f.Path)
			if f.ExcludedReason != diff.ExclusionSizeLimit {
				t.Fatalf("%s: reason %q", f.Path, f.ExcludedReason)
			}
		}
		if !slices.Equal(excluded, []string{"a.md", "b.JSON", "c.go", "e.csv"}) {
			t.Errorf("reverse=%v: excluded %v", reverse, excluded)
		}
	}
}

func TestSmallDeletionInLiveCodeOutranksDocumentation(t *testing.T) {
	set := &diff.Set{}
	for i := range 6 {
		set.Files = append(set.Files, &diff.File{Path: fmt.Sprintf("src/f%d.go", i), Added: 3000})
	}
	doc := &diff.File{Path: "a.md", Added: 1}
	code := &diff.File{Path: "z.go", Status: diff.StatusModified, Deleted: 1}
	set.Files = append(set.Files, &diff.File{Path: "core.go", Added: 1999}, doc, code)
	ExcludeDiffSet(set)
	if code.ExcludedReason != "" || doc.ExcludedReason != diff.ExclusionSizeLimit {
		t.Fatalf("single deletion priority: code=%q doc=%q", code.ExcludedReason, doc.ExcludedReason)
	}
}

func TestRebasedOversizedFileScope(t *testing.T) {
	dir := initRepo(t)
	commit := func(subject string) string {
		t.Helper()
		runGit(t, dir, "commit", "-m", subject)
		return gitOutput(t, dir, "rev-parse", "HEAD")
	}
	writeFile(t, dir, "base.go", "package base\n")
	runGit(t, dir, "add", ".")
	base := commit("base")
	body := strings.Repeat("echo hello\n", 3000)
	writeFile(t, dir, "old.sh", body+"echo extra\n")
	writeFile(t, dir, "feature.go", "package feature\n")
	runGit(t, dir, "add", ".")
	runGit(t, dir, "update-index", "--chmod=-x", "old.sh")
	previous := commit("original feature")
	runGit(t, dir, "checkout", "--detach", base)
	writeFile(t, dir, "other.go", "package other\n")
	runGit(t, dir, "add", ".")
	tip := commit("advance main")
	runGit(t, dir, "checkout", previous, "--", "feature.go", "old.sh")
	pure := commit("same patch")
	runGit(t, dir, "update-index", "--chmod=+x", "old.sh")
	executable := commit("executable")
	runGit(t, dir, "mv", "old.sh", "new.sh")
	writeFile(t, dir, "new.sh", body)
	runGit(t, dir, "add", "new.sh")
	renamed := commit("rename and shrink")
	for _, full := range []bool{false, true} {
		opts := PROptions{PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, BaseSHA: tip, HeadSHA: renamed,
			Since: previous, SinceMergeBase: base, SinceSizeExcluded: map[string]bool{"old.sh": true}, GeneratedGlobs: []string{"new.sh"}}
		if full {
			opts.OriginalHead, opts.Since = previous, ""
		}
		in, err := committedInput(t.Context(), dir, dir, tip, opts)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(in.DeferredSizePaths, []string{"new.sh"}) || (in.Anchor == nil) != full {
			t.Fatalf("full=%t since=%q deferred=%v", full, in.Since, in.DeferredSizePaths)
		}
	}
	for _, tc := range []struct {
		name, head    string
		full, blocked bool
	}{
		{"pure", pure, false, false},
		{"mode only", executable, false, true},
		{"rename and shrink", renamed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := committedInput(t.Context(), dir, dir, tip, PROptions{PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, BaseSHA: tip, HeadSHA: tc.head, Since: previous, SinceMergeBase: base, SinceSizeExcluded: map[string]bool{"old.sh": true}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.full {
				reviewed := in.Diff.Reviewed()
				if in.Anchor != nil || in.Since != "" || !strings.Contains(in.FullReason, "size") || len(reviewed) != 2 || reviewed[0].Path != "feature.go" || reviewed[1].Path != "new.sh" || reviewed[1].Added != 3000 {
					t.Fatalf("want full PR after rename: since=%q reason=%q files=%d", in.Since, in.FullReason, len(reviewed))
				}
				return
			}
			if in.Anchor == nil || in.Since != previous || len(in.Diff.Reviewed()) != 0 {
				t.Fatalf("unexpected rebase scope: since=%q full=%q", in.Since, in.FullReason)
			}
			excluded := in.Diff.Excluded()
			if tc.blocked && (len(excluded) != 1 || excluded[0].Path != "old.sh" || excluded[0].ExcludedReason != diff.ExclusionSizeLimit) || !tc.blocked && len(excluded) != 0 {
				t.Fatalf("excluded=%v want blocker=%t", excluded, tc.blocked)
			}
		})
	}
}

func TestRebasedDeletionTracksLocationAcrossBaseEdits(t *testing.T) {
	dir := initRepo(t)
	commit := func(subject, text string) string {
		t.Helper()
		writeFile(t, dir, "rules.go", text)
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", subject)
		return gitOutput(t, dir, "rev-parse", "HEAD")
	}
	bulk := strings.Repeat("drop()\n", 3001)
	block := func(name, body string) string {
		return "func " + name + "() {\nbegin()\nfirst()\nsecond()\n" + body + "end()\nlast()\n}\n"
	}
	both := block("a", bulk) + block("b", bulk)
	first := block("a", "") + block("b", bulk)
	second := block("a", bulk) + block("b", "")
	base := commit("base", both)
	previous := commit("delete from a", first)
	for _, tc := range []struct {
		name, upstream, text string
		moved                bool
	}{
		{"moved on unchanged base file", both, second, true},
		{"shift from upstream only", "// upstream\n" + both, "// upstream\n" + first, false},
		{"moved after upstream edit", "// upstream\n" + both, "// upstream\n" + second, true},
		{"different function at original offset", block("b", bulk), block("b", ""), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runGit(t, dir, "checkout", "--detach", base)
			writeFile(t, dir, "other.go", "package other\n")
			tip := commit("advance base", tc.upstream)
			head := commit("rebase", tc.text)
			in, err := committedInput(t.Context(), dir, dir, tip, PROptions{
				PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, BaseSHA: tip, HeadSHA: head,
				Since: previous, SinceMergeBase: base, SinceSizeExcluded: map[string]bool{"rules.go": true},
			})
			if err != nil {
				t.Fatal(err)
			}
			if in.Anchor == nil || len(in.Diff.Reviewed()) != 0 || (len(in.Diff.Excluded()) != 0) != tc.moved {
				t.Fatalf("moved=%t since=%q exclusions=%v", tc.moved, in.Since, in.Diff.Excluded())
			}
		})
	}
}

func TestPureRebaseCanAddAHunkLabel(t *testing.T) {
	dir := initRepo(t)
	commit := func(subject, text string) string {
		t.Helper()
		writeFile(t, dir, "rules.go", text)
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", subject)
		return gitOutput(t, dir, "rev-parse", "HEAD")
	}
	// The old hunk starts on line 1, so there is no preceding label.
	// Git can use the new upstream line as a label for the shifted hunk.
	const before, after = "one()\ntwo()\nthree()\n", "four()\nfive()\nsix()\n"
	const prefix = "package rules\n"
	bulk := strings.Repeat("drop()\n", 3001)
	base := commit("base", before+bulk+after)
	previous := commit("remove block", before+after)
	runGit(t, dir, "checkout", "--detach", base)
	tip := commit("prepend line", prefix+before+bulk+after)
	head := commit("reapply", prefix+before+after)
	in, err := committedInput(t.Context(), dir, dir, tip, PROptions{
		PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, BaseSHA: tip, HeadSHA: head,
		Since: previous, SinceMergeBase: base, SinceSizeExcluded: map[string]bool{"rules.go": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if in.Anchor == nil || len(in.Diff.Files) != 0 {
		t.Fatalf("pure shift reopened an unchanged size exclusion: since=%q changed=%d", in.Since, len(in.Diff.Files))
	}
}

func TestLiveRemovalPriorityBoundaries(t *testing.T) {
	for _, tc := range []struct {
		deleted, added int
		secondary      bool
	}{
		{400, 0, false},
		{401, 40, true},
		{401, 41, false},
		{410, 41, true},
	} {
		code := &diff.File{Path: "z.go", Status: diff.StatusModified, Added: tc.added, Deleted: tc.deleted}
		doc := &diff.File{Path: "a.md", Added: 1}
		set := &diff.Set{Files: []*diff.File{doc, code}}
		limitReviewLines(set, code.ChangedLines())
		if (code.ExcludedReason == diff.ExclusionSizeLimit) != tc.secondary || (doc.ExcludedReason == "") != tc.secondary {
			t.Errorf("+%d -%d: code=%q doc=%q", tc.added, tc.deleted, code.ExcludedReason, doc.ExcludedReason)
		}
	}
}

func TestSizeRecoveryWhenOriginalPathStillHasADeletion(t *testing.T) {
	dir := initRepo(t)
	commit := func(path, content string) string {
		t.Helper()
		writeFile(t, dir, path, content)
		runGit(t, dir, "add", ".")
		runGit(t, dir, "commit", "-m", path)
		return gitOutput(t, dir, "rev-parse", "HEAD")
	}
	base := commit("legacy.go", strings.Repeat("old()\n", 3001))
	rewritten := strings.Repeat("replacement()\n", 3000)
	previous := commit("legacy.go", rewritten+"extra()\n")
	runGit(t, dir, "mv", "legacy.go", "replacement.go")
	head := commit("replacement.go", rewritten)

	// Git sees a rename across pushes but a delete/add against the base.
	opts := PROptions{PR: &PRRef{Owner: "o", Repo: "r", Number: 1}, BaseSHA: base, HeadSHA: head,
		Since: previous, SinceMergeBase: base, SinceSizeExcluded: map[string]bool{"legacy.go": true}}
	in, err := committedInput(t.Context(), dir, dir, base, opts)
	if err != nil {
		t.Fatal(err)
	}
	files := in.Diff.Reviewed()
	if in.Anchor != nil || in.Since != "" || len(files) != 1 || files[0].Path != "replacement.go" || files[0].Added != 3000 {
		t.Errorf("rename lost full replacement: since=%q reviewed=%+v", in.Since, files)
	}
	opts.Since, opts.OriginalHead = "", previous
	opts.GeneratedGlobs = []string{"replacement.go"}
	in, err = committedInput(t.Context(), dir, dir, base, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(in.DeferredSizePaths, []string{"replacement.go"}) {
		t.Errorf("forced review forgot generated replacement: %v", in.DeferredSizePaths)
	}
}
