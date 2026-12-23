package finding

import (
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
	readHead := func(path string) (string, bool) {
		if path == "full.go" {
			return head, true
		}
		return "", false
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
			Severity:     SeverityHigh,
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
			ExistingCode: "return brokenA()",
			Title:        "Bug in original a",
		}}
		foundAtHeadB := []Finding{{
			ID:           Fingerprint(KindBug, "b.go", "Reworded bug now in b"),
			Kind:         KindBug,
			Path:         "b.go",
			ExistingCode: "return brokenA()",
			Title:        "Reworded bug now in b",
		}}
		if got := FilterKnownWithDiff(foundAtHeadB, swapKnown, swapDiff); len(got) != 0 {
			t.Fatalf("swapped file rename failed to filter known finding: %#v", got)
		}
	})
}
