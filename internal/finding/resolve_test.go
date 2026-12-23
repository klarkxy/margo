package finding

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func TestResolveLocationDriftedLinesInDiffAndBlankSkipped(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "svc.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 20,
			HeadCount: 7,
			Lines: []diff.Line{
				{Kind: diff.LineContext, HeadLine: 20, Text: "func run(x int) error {"},
				{Kind: diff.LineAdded, HeadLine: 21, Text: "\tif x < 0 {"},
				{Kind: diff.LineAdded, HeadLine: 22, Text: ""},
				{Kind: diff.LineAdded, HeadLine: 23, Text: "\t\treturn errNeg"},
				{Kind: diff.LineAdded, HeadLine: 24, Text: "\t}"},
				{Kind: diff.LineContext, HeadLine: 25, Text: "\treturn nil"},
				{Kind: diff.LineContext, HeadLine: 26, Text: "}"},
			},
		}},
	}}}

	t.Run("exact drifted single line", func(t *testing.T) {
		f := Finding{
			Path:         "svc.go",
			StartLine:    99,
			EndLine:      99,
			ExistingCode: "return errNeg",
		}
		if !ResolveLocation(&f, set, nil) {
			t.Fatal("expected resolution to succeed")
		}
		Anchor(&f, set)
		if !f.Inline || f.StartLine != 23 || f.EndLine != 23 {
			t.Fatalf("got inline=%v %d-%d, want inline=true 23-23", f.Inline, f.StartLine, f.EndLine)
		}
	})

	t.Run("blank-lines-skipped variant", func(t *testing.T) {
		f := Finding{
			Path:         "svc.go",
			StartLine:    50,
			EndLine:      51,
			ExistingCode: "if x < 0 {\n\treturn errNeg\n}",
		}
		if !ResolveLocation(&f, set, nil) {
			t.Fatal("expected blank-line-skipped resolution to succeed")
		}
		Anchor(&f, set)
		if !f.Inline || f.StartLine != 21 || f.EndLine != 24 {
			t.Fatalf("got inline=%v %d-%d, want inline=true 21-24", f.Inline, f.StartLine, f.EndLine)
		}
	})
}

func TestResolveLocationProximityDisambiguationAndAmbiguousTie(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "dup.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{
			{
				HeadStart: 10,
				HeadCount: 3,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 10, Text: "\tif err != nil {"},
					{Kind: diff.LineAdded, HeadLine: 11, Text: "\t\treturn nil"},
					{Kind: diff.LineAdded, HeadLine: 12, Text: "\t}"},
				},
			},
			{
				HeadStart: 30,
				HeadCount: 3,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 30, Text: "\tif err != nil {"},
					{Kind: diff.LineAdded, HeadLine: 31, Text: "\t\treturn nil"},
					{Kind: diff.LineAdded, HeadLine: 32, Text: "\t}"},
				},
			},
		},
	}, {
		Path:   "other.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 5,
			HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 5, Text: "\tif err != nil {"},
			},
		}},
	}}}

	t.Run("picks closest match near second hunk", func(t *testing.T) {
		f := Finding{Path: "dup.go", StartLine: 28, EndLine: 29, ExistingCode: "if err != nil {\n\treturn nil"}
		if !ResolveLocation(&f, set, nil) {
			t.Fatal("expected proximity disambiguation to pick second hunk")
		}
		if f.StartLine != 30 || f.EndLine != 31 {
			t.Fatalf("got %d-%d, want 30-31", f.StartLine, f.EndLine)
		}
	})

	t.Run("picks closest match near first hunk", func(t *testing.T) {
		f := Finding{Path: "dup.go", StartLine: 13, EndLine: 14, ExistingCode: "if err != nil {\n\treturn nil"}
		if !ResolveLocation(&f, set, nil) {
			t.Fatal("expected proximity disambiguation to pick first hunk")
		}
		if f.StartLine != 10 || f.EndLine != 11 {
			t.Fatalf("got %d-%d, want 10-11", f.StartLine, f.EndLine)
		}
	})

	t.Run("equidistant tie leaves finding unmoved and does not relocate", func(t *testing.T) {
		// Distance to line 10 is 10; distance to line 30 is 10.
		f := Finding{Path: "dup.go", StartLine: 20, EndLine: 20, ExistingCode: "if err != nil {"}
		if ResolveLocation(&f, set, nil) {
			t.Fatalf("ambiguous tie should not move finding: %#v", f)
		}
		if f.Path != "dup.go" || f.StartLine != 20 || f.EndLine != 20 {
			t.Fatalf("ambiguous tie mutated finding: %#v", f)
		}
	})
}

func TestResolveLocationNeverWritesBaseLinesForDeletionOnlyHunk(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "del.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			BaseStart: 80,
			BaseCount: 3,
			HeadStart: 12,
			HeadCount: 0,
			Lines: []diff.Line{
				{Kind: diff.LineRemoved, BaseLine: 80, Text: "oldCheck()"},
				{Kind: diff.LineRemoved, BaseLine: 81, Text: "oldCleanup()"},
				{Kind: diff.LineRemoved, BaseLine: 82, Text: "return errOld"},
			},
		}},
	}, {
		Path:   "other.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 4,
			HeadCount: 1,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 4, Text: "oldCheck()"},
			},
		}},
	}}}

	f := Finding{
		Path:         "del.go",
		StartLine:    12,
		EndLine:      12,
		ExistingCode: "oldCheck()",
	}
	if ResolveLocation(&f, set, nil) {
		t.Fatalf("pure deletion-only hunk must not resolve to base line or relocate: %#v", f)
	}
	Anchor(&f, set)
	if f.Inline {
		t.Fatalf("pure deletion-only hunk must degrade to Inline=false: %#v", f)
	}
	if f.StartLine == 80 || f.EndLine == 80 {
		t.Fatalf("base-side line 80 leaked into Finding: %#v", f)
	}
	if f.Path != "del.go" {
		t.Fatalf("deleted line in del.go was wrongly relocated to %q", f.Path)
	}
}

func TestResolveLocationSnapsRemovedLineToAdjacentSurvivingHeadLine(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "mixed.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			BaseStart: 90,
			BaseCount: 3,
			HeadStart: 15,
			HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineContext, BaseLine: 90, HeadLine: 15, Text: "func guard() {"},
				{Kind: diff.LineRemoved, BaseLine: 91, Text: "\tcheckAuth()"},
				{Kind: diff.LineContext, BaseLine: 92, HeadLine: 16, Text: "\tdoWork()"},
			},
		}},
	}}}

	f := Finding{
		Path:         "mixed.go",
		StartLine:    91,
		EndLine:      91,
		ExistingCode: "checkAuth()",
	}
	if !ResolveLocation(&f, set, nil) {
		t.Fatal("expected removed line in mixed hunk to snap to adjacent surviving head line")
	}
	Anchor(&f, set)
	if !f.Inline || f.StartLine != 16 || f.EndLine != 16 {
		t.Fatalf("got inline=%v %d-%d, want inline=true 16-16 (head side)", f.Inline, f.StartLine, f.EndLine)
	}
}

func TestResolveLocationSafeNormalizationPreservesUnaryOperators(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "math.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 6,
			Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 10, Text: "1"},
				{Kind: diff.LineAdded, HeadLine: 11, Text: "-1"},
				{Kind: diff.LineAdded, HeadLine: 12, Text: "x"},
				{Kind: diff.LineAdded, HeadLine: 13, Text: "+x"},
				{Kind: diff.LineAdded, HeadLine: 14, Text: "---"},
				{Kind: diff.LineAdded, HeadLine: 15, Text: "42 + x"},
			},
		}},
	}}}

	for _, tc := range []struct {
		name string
		code string
		want int
	}{
		{"unary minus", "-1", 11},
		{"unary plus", "+x", 13},
		{"triple dash", "---", 14},
		{"numeric expression", "42 + x", 15},
		{"numbered diff prefix", "   11 + -1", 11},
		{"numbered diff context prefix", "   13   +x", 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Finding{Path: "math.go", StartLine: 1, EndLine: 1, ExistingCode: tc.code}
			if !ResolveLocation(&f, set, nil) {
				t.Fatalf("failed to resolve %q", tc.code)
			}
			if f.StartLine != tc.want || f.EndLine != tc.want {
				t.Fatalf("code %q resolved to %d-%d, want %d", tc.code, f.StartLine, f.EndLine, tc.want)
			}
		})
	}

	t.Run("unary minus does not falsely match positive literal", func(t *testing.T) {
		onlyPositive := &diff.Set{Files: []*diff.File{{
			Path:   "pos.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 5,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 5, Text: "1"},
					{Kind: diff.LineAdded, HeadLine: 6, Text: "x"},
				},
			}},
		}}}
		for _, code := range []string{"-1", "+x", "- 1", "+ x"} {
			f := Finding{Path: "pos.go", StartLine: 99, EndLine: 99, ExistingCode: code}
			if ResolveLocation(&f, onlyPositive, nil) {
				t.Fatalf("%q falsely matched positive code: %#v", code, f)
			}
		}
	})
}

func TestResolveLocationFullHeadFileFallback(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "full.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 1,
			HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineContext, HeadLine: 1, Text: "package p"},
				{Kind: diff.LineAdded, HeadLine: 2, Text: "var changed = true"},
			},
		}},
	}}}
	head := "package p\nvar changed = true\n\nfunc helper() int {\n\treturn 42\n}\n"
	readHead := func(path string) (string, error) {
		if path == "full.go" {
			return head, nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "full.go", StartLine: 100, EndLine: 100, ExistingCode: "return 42"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected full head file match")
	}
	if f.StartLine != 5 || f.EndLine != 5 {
		t.Fatalf("got %d-%d, want 5-5", f.StartLine, f.EndLine)
	}
	Anchor(&f, set)
	if f.Inline {
		t.Fatalf("outside-hunk line should stay non-inline: %#v", f)
	}
}

func TestRelocateAcrossFilesUniqueAndAmbiguous(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "wrong.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "unrelated()"}},
			}},
		},
		{
			Path:   "unique.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 40,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 40, Text: "token := uniqueSecretCall()"},
					{Kind: diff.LineAdded, HeadLine: 41, Text: "sharedHelper()"},
				},
			}},
		},
		{
			Path:   "second.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 10,
				HeadCount: 1,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 10, Text: "sharedHelper()"},
				},
			}},
		},
		{
			Path:           "secret.env",
			Status:         diff.StatusModified,
			ExcludedReason: "sensitive path",
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "SECRET=1"}},
			}},
		},
	}}

	t.Run("relocates on unique match and updates default fingerprint", func(t *testing.T) {
		f := CandidateToFinding(Candidate{
			Kind:         KindBug,
			Severity:     SeverityError,
			Path:         "wrong.go",
			StartLine:    40,
			EndLine:      40,
			ExistingCode: "token := uniqueSecretCall()",
			Title:        "Token leak",
		})
		if !ResolveLocation(&f, set, nil) {
			t.Fatal("expected unique cross-file relocation")
		}
		Anchor(&f, set)
		if !f.Inline || f.Path != "unique.go" || f.StartLine != 40 || f.EndLine != 40 {
			t.Fatalf("unexpected relocated finding: %#v", f)
		}
		wantID := Fingerprint(KindBug, "unique.go", "Token leak")
		if f.ID != wantID {
			t.Fatalf("ID = %q, want %q", f.ID, wantID)
		}
	})

	t.Run("does not relocate when multiple files match", func(t *testing.T) {
		f := Finding{
			ID:           "keep-id",
			Kind:         KindBug,
			Path:         "wrong.go",
			StartLine:    1,
			EndLine:      1,
			ExistingCode: "sharedHelper()",
		}
		if ResolveLocation(&f, set, nil) {
			t.Fatalf("ambiguous cross-file match should not relocate: %#v", f)
		}
		if f.Path != "wrong.go" || f.ID != "keep-id" {
			t.Fatalf("finding mutated on ambiguous cross-file match: %#v", f)
		}
		Anchor(&f, set)
		if !f.Inline || f.Path != "wrong.go" || f.StartLine != 1 {
			t.Fatalf("fallback Anchor did not run on original path: %#v", f)
		}
	})

	t.Run("does not relocate into excluded sensitive file", func(t *testing.T) {
		f := Finding{Path: "wrong.go", StartLine: 1, EndLine: 1, ExistingCode: "SECRET=1"}
		if ResolveLocation(&f, set, nil) {
			t.Fatalf("must not relocate into excluded file: %#v", f)
		}
		if f.Path != "wrong.go" {
			t.Fatalf("path changed to %q", f.Path)
		}
	})
}

func TestFilterKnownDriftResilientFingerprintAndRenames(t *testing.T) {
	known := []Finding{
		{
			ID:           Fingerprint(KindBug, "old/auth.go", "Missing nil check on session"),
			Kind:         KindBug,
			Path:         "old/auth.go",
			StartLine:    12,
			EndLine:      13,
			ExistingCode: "if session.User == nil {\n\treturn ErrAuth\n}",
			Title:        "Missing nil check on session",
		},
		{
			ID:        Fingerprint(KindBug, "old/legacy.go", "Old title stays identical"),
			Kind:      KindBug,
			Path:      "old/legacy.go",
			StartLine: 5,
			EndLine:   5,
			Title:     "Old title stays identical",
		},
	}

	diffSet := &diff.Set{Files: []*diff.File{
		{Status: diff.StatusRenamed, OldPath: "old/auth.go", Path: "new/auth.go"},
		{Status: diff.StatusRenamed, OldPath: "old/legacy.go", Path: "new/legacy.go"},
	}}

	t.Run("same path with reworded title and whitespace drift in existing_code", func(t *testing.T) {
		found := []Finding{{
			ID:           Fingerprint(KindBug, "old/auth.go", "Session dereference panics when user is nil"),
			Kind:         KindBug,
			Path:         "old/auth.go",
			StartLine:    13,
			EndLine:      14,
			ExistingCode: "  if   session.User == nil {  return ErrAuth  } ",
			Title:        "Session dereference panics when user is nil",
		}}
		if got := FilterKnown(found, known); len(got) != 0 {
			t.Fatalf("expected drift-resilient secondary fingerprint to filter known finding, got %#v", got)
		}
	})

	t.Run("renamed path with reworded title and existing_code", func(t *testing.T) {
		found := []Finding{{
			ID:           Fingerprint(KindBug, "new/auth.go", "Completely reworded title"),
			Kind:         KindBug,
			Path:         "new/auth.go",
			StartLine:    14,
			EndLine:      15,
			ExistingCode: "if session.User == nil { return ErrAuth }",
			Title:        "Completely reworded title",
		}}
		if got := FilterKnownWithDiff(found, known, diffSet); len(got) != 0 {
			t.Fatalf("expected rename-aware secondary fingerprint to filter known finding, got %#v", got)
		}
	})

	t.Run("renamed path with same title and no existing_code", func(t *testing.T) {
		found := []Finding{{
			ID:    Fingerprint(KindBug, "new/legacy.go", "Old title stays identical"),
			Kind:  KindBug,
			Path:  "new/legacy.go",
			Title: "Old title stays identical",
		}}
		if got := FilterKnownWithDiff(found, known, diffSet); len(got) != 0 {
			t.Fatalf("expected rename-aware title fingerprint to filter known finding, got %#v", got)
		}
	})

	t.Run("different kind with identical existing_code is not filtered", func(t *testing.T) {
		found := []Finding{{
			ID:           Fingerprint(KindSecurity, "new/auth.go", "Auth bypass"),
			Kind:         KindSecurity,
			Path:         "new/auth.go",
			ExistingCode: "if session.User == nil { return ErrAuth }",
			Title:        "Auth bypass",
		}}
		if got := FilterKnownWithDiff(found, known, diffSet); len(got) != 1 {
			t.Fatalf("different kind should not be filtered: %#v", got)
		}
	})

	t.Run("different existing_code on same file is not filtered", func(t *testing.T) {
		found := []Finding{{
			ID:           Fingerprint(KindBug, "new/auth.go", "Another bug"),
			Kind:         KindBug,
			Path:         "new/auth.go",
			ExistingCode: "if token == \"\" { return ErrToken }",
			Title:        "Another bug",
		}}
		if got := FilterKnownWithDiff(found, known, diffSet); len(got) != 1 {
			t.Fatalf("distinct existing_code should not be filtered: %#v", got)
		}
	})

	t.Run("file swap rename cycle maps old path to head path accurately", func(t *testing.T) {
		swapDiff := &diff.Set{Files: []*diff.File{
			{Status: diff.StatusRenamed, OldPath: "a.go", Path: "b.go"},
			{Status: diff.StatusRenamed, OldPath: "b.go", Path: "a.go"},
		}}
		swapKnown := []Finding{{
			ID:           Fingerprint(KindBug, "a.go", "Bug in original a"),
			Kind:         KindBug,
			Path:         "a.go",
			StartLine:    20,
			EndLine:      20,
			ExistingCode: "return brokenA()",
			Title:        "Bug in original a",
		}}
		foundAtHeadB := []Finding{{
			ID:           Fingerprint(KindBug, "b.go", "Reworded bug now in b"),
			Kind:         KindBug,
			Path:         "b.go",
			StartLine:    21,
			EndLine:      21,
			ExistingCode: "return brokenA()",
			Title:        "Reworded bug now in b",
		}}
		if got := FilterKnownWithDiff(foundAtHeadB, swapKnown, swapDiff); len(got) != 0 {
			t.Fatalf("swapped file rename failed to filter known finding: %#v", got)
		}
	})

	t.Run("1:1 common snippet at distant line with different title is NOT dropped", func(t *testing.T) {
		singleKnown := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Swallowed open error"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    10,
			EndLine:      10,
			ExistingCode: "return nil",
			Title:        "Swallowed open error",
		}}
		singleFound := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Swallowed close error"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    80,
			EndLine:      80,
			ExistingCode: "return nil",
			Title:        "Swallowed close error",
		}}
		if got := FilterKnown(singleFound, singleKnown); len(got) != 1 {
			t.Fatalf("1:1 common snippet at distant line should not be dropped: %#v", got)
		}
	})

	t.Run("raw numeric expressions are not stripped as numbered diff lines in CodeFingerprint", func(t *testing.T) {
		if CodeFingerprint(KindBug, "x.go", "1 + 2") == CodeFingerprint(KindBug, "x.go", "2") {
			t.Fatal("1 + 2 collided with 2 in CodeFingerprint")
		}
		if CodeFingerprint(KindBug, "x.go", "1 + x") == CodeFingerprint(KindBug, "x.go", "x") {
			t.Fatal("1 + x collided with x in CodeFingerprint")
		}
		if CodeFingerprint(KindBug, "x.go", "1 + x\n2 + y") == CodeFingerprint(KindBug, "x.go", "x\ny") {
			t.Fatal("multi-line 1 + x / 2 + y collided with x / y in CodeFingerprint")
		}
		if CodeFingerprint(KindBug, "x.go", "1  a\n2  b") == CodeFingerprint(KindBug, "x.go", "a\nb") {
			t.Fatal("multi-line 1  a / 2  b collided with a / b in CodeFingerprint")
		}
	})

	t.Run("single diff snapshot does not multi-hop unrelated renames a->b and b->c", func(t *testing.T) {
		oneDiff := &diff.Set{Files: []*diff.File{
			{Status: diff.StatusRenamed, OldPath: "a.go", Path: "b.go"},
			{Status: diff.StatusRenamed, OldPath: "b.go", Path: "c.go"},
		}}
		knownA := []Finding{{
			ID:           Fingerprint(KindBug, "a.go", "Bug in a"),
			Kind:         KindBug,
			Path:         "a.go",
			StartLine:    10,
			EndLine:      10,
			ExistingCode: "doSomethingUnique()",
			Title:        "Bug in a",
		}}
		foundInC := []Finding{{
			ID:           Fingerprint(KindBug, "c.go", "Reworded in c"),
			Kind:         KindBug,
			Path:         "c.go",
			StartLine:    10,
			EndLine:      10,
			ExistingCode: "doSomethingUnique()",
			Title:        "Reworded in c",
		}}
		if got := FilterKnownWithDiff(foundInC, knownA, oneDiff); len(got) != 1 {
			t.Fatalf("single-diff renames a->b and b->c wrongly chained a->c: %#v", got)
		}
	})

	t.Run("sub-snippet containment requires whole normalized lines not identifier or negation substring", func(t *testing.T) {
		knownNeg := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Missing check"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    10,
			EndLine:      10,
			ExistingCode: "!valid(user.ID)",
			Title:        "Missing check",
		}}
		foundPos := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Inverted check"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    10,
			EndLine:      10,
			ExistingCode: "valid(user.ID)",
			Title:        "Inverted check",
		}}
		if got := FilterKnown(foundPos, knownNeg); len(got) != 1 {
			t.Fatalf("negated snippet !valid(user.ID) wrongly matched valid(user.ID): %#v", got)
		}

		knownPre := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Precheck bug"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    20,
			EndLine:      20,
			ExistingCode: "precheckAuth(ctx)",
			Title:        "Precheck bug",
		}}
		foundSub := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Auth bug"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    20,
			EndLine:      20,
			ExistingCode: "checkAuth(ctx)",
			Title:        "Auth bug",
		}}
		if got := FilterKnown(foundSub, knownPre); len(got) != 1 {
			t.Fatalf("identifier substring checkAuth(ctx) wrongly matched precheckAuth(ctx): %#v", got)
		}
	})

	t.Run("reused path across Anchor and Diff preserves both rename edges", func(t *testing.T) {
		anchor := &diff.Set{Files: []*diff.File{{Status: diff.StatusRenamed, OldPath: "a.go", Path: "b.go"}}}
		inc := &diff.Set{Files: []*diff.File{{Status: diff.StatusRenamed, OldPath: "a.go", Path: "c.go"}}}
		knownOldA := []Finding{{
			ID:           Fingerprint(KindBug, "a.go", "Original bug"),
			Kind:         KindBug,
			Path:         "a.go",
			StartLine:    5,
			EndLine:      5,
			ExistingCode: "failFast()",
			Title:        "Original bug",
		}}
		foundInB := []Finding{{
			ID:           Fingerprint(KindBug, "b.go", "Reworded bug"),
			Kind:         KindBug,
			Path:         "b.go",
			StartLine:    5,
			EndLine:      5,
			ExistingCode: "failFast()",
			Title:        "Reworded bug",
		}}
		if got := FilterKnownWithDiff(foundInB, knownOldA, anchor, inc); len(got) != 0 {
			t.Fatalf("incremental rename overwrote Anchor rename edge a.go -> b.go: %#v", got)
		}
	})

	t.Run("merged widened finding preserves member ExistingCode for FilterKnown", func(t *testing.T) {
		a := Finding{Kind: KindBug, Severity: SeverityError, Path: "x.go", StartLine: 10, EndLine: 12, ExistingCode: "x := load()", Title: "load nil"}
		b := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 12, EndLine: 14, ExistingCode: "use(x.Field)", Title: "deref"}
		merged := Dedupe([]Finding{a, b})
		knownSecond := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "old deref title"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    13,
			EndLine:      14,
			ExistingCode: "use(x.Field)",
			Title:        "old deref title",
		}}
		if got := FilterKnown(merged, knownSecond); len(got) != 0 {
			t.Fatalf("merged finding lost member ExistingCode during FilterKnown: %#v", got)
		}
	})

	t.Run("numbered diff prefix stripped in CodeFingerprint across line shifts", func(t *testing.T) {
		k1 := CodeFingerprint(KindBug, "x.go", "   10 + if err != nil {\n   11 + \treturn err\n   12 + }")
		k2 := CodeFingerprint(KindBug, "x.go", "   42 + if err != nil {\n   43 + \treturn err\n   44 + }")
		k3 := CodeFingerprint(KindBug, "x.go", "if err != nil { return err }")
		if k1 == "" || k1 != k2 || k1 != k3 {
			t.Fatalf("numbered diff fingerprints diverged: %q vs %q vs %q", k1, k2, k3)
		}
	})

	t.Run("ambiguous common existing_code in one file does not filter distinct finding", func(t *testing.T) {
		knownDup := []Finding{
			{
				ID:           Fingerprint(KindBug, "x.go", "Swallowed error on open"),
				Kind:         KindBug,
				Path:         "x.go",
				StartLine:    10,
				EndLine:      10,
				ExistingCode: "return nil",
				Title:        "Swallowed error on open",
			},
		}
		foundBoth := []Finding{
			{
				ID:           Fingerprint(KindBug, "x.go", "Reworded open error"),
				Kind:         KindBug,
				Path:         "x.go",
				StartLine:    10,
				EndLine:      10,
				ExistingCode: "return nil",
				Title:        "Reworded open error",
			},
			{
				ID:           Fingerprint(KindBug, "x.go", "Swallowed error on close"),
				Kind:         KindBug,
				Path:         "x.go",
				StartLine:    80,
				EndLine:      80,
				ExistingCode: "return nil",
				Title:        "Swallowed error on close",
			},
		}
		got := FilterKnown(foundBoth, knownDup)
		if len(got) != 1 || got[0].StartLine != 80 {
			t.Fatalf("expected only distinct line-80 finding to survive, got %#v", got)
		}

		// Two known findings with same common snippet do not suppress a new 3rd location.
		twoKnown := append(knownDup, Finding{
			ID:           Fingerprint(KindBug, "x.go", "Swallowed error on write"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    40,
			EndLine:      40,
			ExistingCode: "return nil",
			Title:        "Swallowed error on write",
		})
		thirdNew := []Finding{{
			ID:           Fingerprint(KindBug, "x.go", "Swallowed error on flush"),
			Kind:         KindBug,
			Path:         "x.go",
			StartLine:    120,
			EndLine:      120,
			ExistingCode: "return nil",
			Title:        "Swallowed error on flush",
		}}
		if got := FilterKnown(thirdNew, twoKnown); len(got) != 1 {
			t.Fatalf("multi-known common snippet falsely filtered distinct finding: %#v", got)
		}
	})
}

func TestResolveLocationPrioritizesRemovedOverFullHead(t *testing.T) {
	t.Run("deletion-only hunk does not jump to unrelated identical head line", func(t *testing.T) {
		set := &diff.Set{Files: []*diff.File{{
			Path:   "del.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				BaseStart: 50,
				BaseCount: 1,
				HeadStart: 10,
				HeadCount: 0,
				Lines: []diff.Line{
					{Kind: diff.LineRemoved, BaseLine: 50, Text: "cleanup()"},
				},
			}},
		}}}
		readHead := func(path string) (string, error) {
			if path == "del.go" {
				return "package p\nfunc other() {\n\tcleanup()\n}\n", nil
			}
			return "", os.ErrNotExist
		}
		f := Finding{Path: "del.go", StartLine: 10, EndLine: 10, ExistingCode: "cleanup()"}
		if ResolveLocation(&f, set, readHead) {
			t.Fatalf("deletion-only hunk should not resolve to unrelated head line: %#v", f)
		}
		Anchor(&f, set)
		if f.Inline || f.StartLine != 10 {
			t.Fatalf("expected non-inline at 10, got %#v", f)
		}
	})

	t.Run("mixed hunk snaps removed line to adjacent surviving head line instead of unrelated head line", func(t *testing.T) {
		set := &diff.Set{Files: []*diff.File{{
			Path:   "mixed.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 15,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineContext, BaseLine: 15, HeadLine: 15, Text: "func a() {"},
					{Kind: diff.LineRemoved, BaseLine: 16, Text: "\tcleanup()"},
					{Kind: diff.LineContext, BaseLine: 17, HeadLine: 16, Text: "}"},
				},
			}},
		}}}
		readHead := func(path string) (string, error) {
			if path == "mixed.go" {
				return "package p\nfunc unrelated() {\n\tcleanup()\n}\n", nil
			}
			return "", os.ErrNotExist
		}
		f := Finding{Path: "mixed.go", StartLine: 16, EndLine: 16, ExistingCode: "cleanup()"}
		if !ResolveLocation(&f, set, readHead) {
			t.Fatal("expected mixed-hunk removed line to snap to surviving head line")
		}
		if f.StartLine != 16 || f.EndLine != 16 {
			t.Fatalf("got %d-%d, want 16-16", f.StartLine, f.EndLine)
		}
	})
}

func TestResolveLocationPreservesRawStartLineForCrossFileDedupe(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "a.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 20,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 20, Text: "x := load()"},
					{Kind: diff.LineAdded, HeadLine: 21, Text: "use(x)"},
				},
			}},
		},
		{
			Path:   "b.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 40,
				HeadCount: 1,
				Lines: []diff.Line{
					{Kind: diff.LineAdded, HeadLine: 40, Text: "save(x)"},
				},
			}},
		},
	}}
	evidence := []Ref{
		{Path: "a.go", StartLine: 18, EndLine: 20},
		{Path: "b.go", StartLine: 40, EndLine: 40},
	}
	a := Finding{Kind: KindBug, Severity: SeverityError, Path: "a.go", StartLine: 18, EndLine: 20, ExistingCode: "x := load()", Evidence: evidence}
	b := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "b.go", StartLine: 40, EndLine: 40, Evidence: evidence}
	ResolveLocation(&a, set, nil)
	Anchor(&a, set)
	Anchor(&b, set)
	if a.StartLine != 20 || a.rawStartLine != 18 {
		t.Fatalf("expected rawStartLine=18 preserved after ResolveLocation, got start=%d raw=%d", a.StartLine, a.rawStartLine)
	}
	if out := Dedupe([]Finding{a, b}); len(out) != 1 {
		t.Fatalf("cross-file dedupe failed after ResolveLocation moved start_line: %#v", out)
	}
}

func TestResolveLocationWrongPathInUneditedFileStillRelocates(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "edited.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 10, Text: "targetCall()"}},
		}},
	}}}
	readHead := func(path string) (string, error) {
		switch path {
		case "unedited.go":
			return "package p\nfunc old() {\n\ttargetCall()\n}\n", nil
		case "edited.go":
			return "package p\n\n\n\n\n\n\n\n\n\ttargetCall()\n", nil
		default:
			return "", os.ErrNotExist
		}
	}
	f := Finding{Path: "unedited.go", StartLine: 10, EndLine: 10, ExistingCode: "targetCall()"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected relocation to edited.go")
	}
	Anchor(&f, set)
	if !f.Inline || f.Path != "edited.go" || f.StartLine != 10 {
		t.Fatalf("wrong-path unedited full-head hit blocked relocation: %#v", f)
	}
}

func TestRelocateAcrossFilesChecksAllChangedFilesAndAbortsOnReadError(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "a.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 10,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 10, Text: "needle()"}},
			}},
		},
		{
			Path:   "b.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "otherChange()"}},
			}},
		},
	}}

	t.Run("does not relocate when another changed file matches in full head", func(t *testing.T) {
		readHead := func(path string) (string, error) {
			if path == "b.go" {
				return "package p\nfunc f() {\n\tneedle()\n}\n", nil
			}
			return "", os.ErrNotExist
		}
		f := Finding{Path: "wrong.go", StartLine: 10, EndLine: 10, ExistingCode: "needle()"}
		if RelocateAcrossFiles(&f, set, readHead) {
			t.Fatalf("should treat diff+full-head cross-file match as ambiguous: %#v", f)
		}
		if f.Path != "wrong.go" {
			t.Fatalf("path mutated to %q", f.Path)
		}
	})

	t.Run("aborts relocation when reading another eligible file fails", func(t *testing.T) {
		readHead := func(path string) (string, error) {
			if path == "b.go" {
				return "", errors.New("i/o timeout")
			}
			return "", os.ErrNotExist
		}
		f := Finding{Path: "wrong.go", StartLine: 10, EndLine: 10, ExistingCode: "needle()"}
		if RelocateAcrossFiles(&f, set, readHead) {
			t.Fatalf("should abort relocation on readHead error: %#v", f)
		}
		if f.Path != "wrong.go" {
			t.Fatalf("path mutated to %q", f.Path)
		}
	})
}

func TestResolveLocationCloserOffHunkMatchNotHijackedByDistantDiff(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "svc.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 100,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 100, Text: "\treturn nil"}},
		}},
	}}}
	head := "package p\nfunc early() error {\n\tif bad {\n\t\treturn nil\n\t}\n\treturn errBad\n}\n"
	readHead := func(path string) (string, error) {
		if path == "svc.go" {
			return head, nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "svc.go", StartLine: 4, EndLine: 4, ExistingCode: "return nil"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected resolution to succeed")
	}
	if f.StartLine != 4 || f.EndLine != 4 {
		t.Fatalf("distant diff line 100 hijacked closer off-hunk match at line 4: got %d-%d", f.StartLine, f.EndLine)
	}
}

func TestResolveLocationEditedTargetOffHunkMatchNotStolenByOtherFile(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "a.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "package p"}},
			}},
		},
		{
			Path:   "b.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 20,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 20, Text: "sharedCall()"}},
			}},
		},
	}}
	readHead := func(path string) (string, error) {
		if path == "a.go" {
			return "package p\n\nfunc inA() {\n\tsharedCall()\n}\n", nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "a.go", StartLine: 4, EndLine: 4, ExistingCode: "sharedCall()"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected resolution in a.go")
	}
	Anchor(&f, set)
	if f.Path != "a.go" || f.StartLine != 4 || f.Inline {
		t.Fatalf("edited target file match was stolen or mis-anchored: %#v", f)
	}
}

func TestResolveLocationRawNumericExpressionNotOverriddenByDiffPrefixStrip(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "calc.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 10, Text: "2"}},
		}},
	}}}
	readHead := func(path string) (string, error) {
		if path == "calc.go" {
			return "package p\nvar a = (\n1 + 2\n)\n", nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "calc.go", StartLine: 3, EndLine: 3, ExistingCode: "1 + 2"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected full-head match for 1 + 2")
	}
	if f.StartLine != 3 || f.EndLine != 3 {
		t.Fatalf("1 + 2 was hijacked by diff line 10 ('2'): got %d-%d", f.StartLine, f.EndLine)
	}
}

func TestResolveLocationUneditedAmbiguousFullHeadDoesNotRelocate(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "edited.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 10, Text: "return nil"}},
		}},
	}}}
	readHead := func(path string) (string, error) {
		if path == "unedited.go" {
			// Two equidistant occurrences at lines 2 and 6 around start_line=4.
			return "package p\nreturn nil\n\n\n\nreturn nil\n", nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "unedited.go", StartLine: 4, EndLine: 4, ExistingCode: "return nil"}
	if ResolveLocation(&f, set, readHead) {
		t.Fatalf("ambiguous full-head match in unedited.go should not relocate: %#v", f)
	}
	if f.Path != "unedited.go" {
		t.Fatalf("ambiguous unedited.go finding relocated to %q", f.Path)
	}
}

func TestResolveLocationCloserFullHeadBeatsDistantRemovedLine(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "svc.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 80,
			HeadCount: 2,
			Lines: []diff.Line{
				{Kind: diff.LineContext, BaseLine: 80, HeadLine: 80, Text: "func late() {"},
				{Kind: diff.LineRemoved, BaseLine: 81, Text: "\tcleanup()"},
				{Kind: diff.LineContext, BaseLine: 82, HeadLine: 81, Text: "}"},
			},
		}},
	}}}
	readHead := func(path string) (string, error) {
		if path == "svc.go" {
			return "package p\nfunc early() {\n\tcleanup()\n}\n", nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "svc.go", StartLine: 3, EndLine: 3, ExistingCode: "cleanup()"}
	if !ResolveLocation(&f, set, readHead) {
		t.Fatal("expected exact closer full-head match at line 3")
	}
	if f.StartLine != 3 || f.EndLine != 3 {
		t.Fatalf("distant removed hunk at 81 overrode closer full-head line 3: got %d-%d", f.StartLine, f.EndLine)
	}
}

func TestRelocateAcrossFilesMergesFullHeadAndDiffForProximity(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "target.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{{
			HeadStart: 100,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 100, Text: "uniqueCall()"}},
		}},
	}}}
	readHead := func(path string) (string, error) {
		if path == "target.go" {
			return "package p\nfunc top() {\n\tuniqueCall()\n}\n", nil
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "wrong.go", StartLine: 3, EndLine: 3, ExistingCode: "uniqueCall()"}
	if !RelocateAcrossFiles(&f, set, readHead) {
		t.Fatal("expected relocation to target.go")
	}
	if f.Path != "target.go" || f.StartLine != 3 || f.EndLine != 3 {
		t.Fatalf("expected closer full-head line 3 over distant diff line 100, got %#v", f)
	}
}

func TestResolveLocationCloserPureDeletionBeatsDistantMixedHunk(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:   "del.go",
		Status: diff.StatusModified,
		Hunks: []*diff.Hunk{
			{
				BaseStart: 10,
				BaseCount: 1,
				HeadStart: 10,
				HeadCount: 0,
				Lines:     []diff.Line{{Kind: diff.LineRemoved, BaseLine: 10, Text: "oldGuard()"}},
			},
			{
				BaseStart: 80,
				BaseCount: 3,
				HeadStart: 80,
				HeadCount: 2,
				Lines: []diff.Line{
					{Kind: diff.LineContext, BaseLine: 80, HeadLine: 80, Text: "func late() {"},
					{Kind: diff.LineRemoved, BaseLine: 81, Text: "oldGuard()"},
					{Kind: diff.LineContext, BaseLine: 82, HeadLine: 81, Text: "}"},
				},
			},
		},
	}}}
	f := Finding{Path: "del.go", StartLine: 10, EndLine: 10, ExistingCode: "oldGuard()"}
	if ResolveLocation(&f, set, nil) {
		t.Fatalf("closer pure-deletion hunk at 10 should prevent snapping to distant mixed hunk at 81: %#v", f)
	}
	Anchor(&f, set)
	if f.Inline || f.StartLine != 10 {
		t.Fatalf("expected Inline=false at 10, got %#v", f)
	}
}

func TestResolveLocationReadErrorOnChangedPathFallsBackWithoutRelocating(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "a.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "package p"}},
			}},
		},
		{
			Path:   "b.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 5,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 5, Text: "needle()"}},
			}},
		},
	}}
	readHead := func(path string) (string, error) {
		if path == "a.go" {
			return "", errors.New("temporary i/o error")
		}
		return "", os.ErrNotExist
	}
	f := Finding{Path: "a.go", StartLine: 1, EndLine: 1, ExistingCode: "needle()"}
	if ResolveLocation(&f, set, readHead) {
		t.Fatalf("non-ErrNotExist error on f.Path must fall back instead of relocating: %#v", f)
	}
	if f.Path != "a.go" {
		t.Fatalf("f.Path relocated to %q despite read error on original changed path", f.Path)
	}
}

func TestRelocateAcrossFilesIgnoresSubmodulesAndEISDIR(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{
		{
			Path:   "vendor/submod",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines: []diff.Line{
					{Kind: diff.LineRemoved, BaseLine: 1, Text: "Subproject commit 1111111111111111111111111111111111111111"},
					{Kind: diff.LineAdded, HeadLine: 1, Text: "Subproject commit 2222222222222222222222222222222222222222"},
				},
			}},
		},
		{
			Path:   "dirlink",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 1,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 1, Text: "something"}},
			}},
		},
		{
			Path:   "target.go",
			Status: diff.StatusModified,
			Hunks: []*diff.Hunk{{
				HeadStart: 12,
				HeadCount: 1,
				Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 12, Text: "relocateMe()"}},
			}},
		},
	}}
	readHead := func(path string) (string, error) {
		switch path {
		case "vendor/submod":
			return "", errors.New("should not read submodule gitlink")
		case "dirlink":
			return "", &os.PathError{Op: "read", Path: path, Err: syscall.EISDIR}
		default:
			return "", os.ErrNotExist
		}
	}
	f := Finding{Path: "wrong.go", StartLine: 12, EndLine: 12, ExistingCode: "relocateMe()"}
	if !RelocateAcrossFiles(&f, set, readHead) {
		t.Fatal("submodule/EISDIR entries must not abort cross-file relocation")
	}
	if f.Path != "target.go" || f.StartLine != 12 {
		t.Fatalf("unexpected relocation result: %#v", f)
	}
}

func TestResolveLocationSkipsExcludedFiles(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path:           "go.sum",
		Status:         diff.StatusModified,
		Lockfile:       true,
		ExcludedReason: diff.ExclusionReason("lockfile"),
		Hunks: []*diff.Hunk{{
			HeadStart: 5,
			HeadCount: 1,
			Lines:     []diff.Line{{Kind: diff.LineAdded, HeadLine: 5, Text: "github.com/foo/bar v1.0.0 h1:abc"}},
		}},
	}}}
	f := Finding{Path: "go.sum", StartLine: 1, EndLine: 1, ExistingCode: "github.com/foo/bar v1.0.0 h1:abc"}
	if ResolveLocation(&f, set, nil) {
		t.Fatalf("ResolveLocation must not snap onto excluded lockfile hunk: %#v", f)
	}
	if f.StartLine != 1 {
		t.Fatalf("expected StartLine unchanged at 1, got %d", f.StartLine)
	}
}
