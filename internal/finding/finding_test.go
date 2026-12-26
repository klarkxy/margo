package finding

import (
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func testSet() *diff.Set {
	return &diff.Set{Files: []*diff.File{{
		Path: "x.go",
		Hunks: []*diff.Hunk{{
			HeadStart: 10,
			HeadCount: 5,
			Lines: []diff.Line{
				{Kind: diff.LineContext, HeadLine: 10},
				{Kind: diff.LineAdded, HeadLine: 11},
				{Kind: diff.LineAdded, HeadLine: 12},
				{Kind: diff.LineContext, HeadLine: 13},
				{Kind: diff.LineContext, HeadLine: 14},
			},
		}},
	}}}
}

func TestSeverityRank(t *testing.T) {
	tests := []struct {
		severity Severity
		want     int
		valid    bool
		canon    Severity
	}{
		{SeverityCritical, 4, true, SeverityCritical},
		{SeverityError, 3, true, SeverityError},
		{SeverityWarning, 2, true, SeverityWarning},
		{SeverityInfo, 1, true, SeverityInfo},
		{Severity("high"), 3, false, SeverityError},
		{Severity("medium"), 2, false, SeverityWarning},
		{Severity("low"), 2, false, SeverityWarning},
		{"", 0, false, ""},
		{Severity("unknown"), 0, false, Severity("unknown")},
	}
	for _, tc := range tests {
		if got := tc.severity.Rank(); got != tc.want {
			t.Errorf("Severity(%q).Rank()=%d want %d", tc.severity, got, tc.want)
		}
		if got := tc.severity.Valid(); got != tc.valid {
			t.Errorf("Severity(%q).Valid()=%v want %v", tc.severity, got, tc.valid)
		}
		if got := tc.severity.Canonical(); got != tc.canon {
			t.Errorf("Severity(%q).Canonical()=%q want %q", tc.severity, got, tc.canon)
		}
	}
	if !Severity("low").Below(Severity("medium")) {
		t.Errorf(`Severity("low").Below(Severity("medium")) = false, want true`)
	}
	if Severity("medium").Below(Severity("medium")) {
		t.Errorf(`Severity("medium").Below(Severity("medium")) = true, want false`)
	}
	if Severity("low").Below(SeverityWarning) {
		t.Errorf(`Severity("low").Below(SeverityWarning) = true, want false`)
	}
}

func TestAnchorInsidePartialAndOutside(t *testing.T) {
	set := testSet()
	inside := Finding{Path: "x.go", StartLine: 11, EndLine: 12}
	Anchor(&inside, set)
	if !inside.Inline || inside.StartLine != 11 || inside.EndLine != 12 {
		t.Fatalf("inside range not inline: %#v", inside)
	}
	partial := Finding{Path: "x.go", StartLine: 8, EndLine: 12}
	Anchor(&partial, set)
	if !partial.Inline || partial.StartLine != 10 || partial.EndLine != 12 {
		t.Fatalf("partial range not shrunk: %#v", partial)
	}
	outside := Finding{Path: "x.go", StartLine: 30, EndLine: 32}
	Anchor(&outside, set)
	if outside.Inline {
		t.Fatalf("outside range became inline: %#v", outside)
	}
}

func TestDedupeMergesOverlappingSameKindAndPath(t *testing.T) {
	a := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 12, Title: "a", Evidence: []Ref{{Path: "x.go", StartLine: 1, EndLine: 1, Note: "a"}}}
	b := Finding{Kind: KindBug, Severity: SeverityError, Path: "x.go", StartLine: 12, EndLine: 14, Title: "b", Evidence: []Ref{{Path: "x.go", StartLine: 2, EndLine: 2, Note: "b"}}}
	c := Finding{Kind: KindSecurity, Severity: SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 12, Title: "c"}
	out := Dedupe([]Finding{a, b, c})
	if len(out) != 2 {
		t.Fatalf("got %d findings", len(out))
	}
	var merged Finding
	for _, f := range out {
		if f.Kind == KindBug {
			merged = f
		}
	}
	if merged.Severity != SeverityError || merged.StartLine != 10 || merged.EndLine != 14 || len(merged.Evidence) != 2 {
		t.Fatalf("bad merge: %#v", merged)
	}
}

func TestDedupePR8HiddenAuthorRoles(t *testing.T) {
	const model = "internal/tray/model.go"
	const dashboard = "internal/tray/view_dashboard.go"
	const service = "internal/serve/serve.go"

	modelReport := Finding{
		ID: "28a333da4659", Kind: KindBug, Severity: SeverityError, Inline: true,
		Path: model, StartLine: 771, EndLine: 774,
		Title: "已保存的作者关联角色在芯片上不可见，关掉可见芯片也关不掉",
		Evidence: []Ref{
			{model, 771, 771, "knownRoles 只有 OWNER、MEMBER、COLLABORATOR、CONTRIBUTOR"},
			{model, 794, 809, "toggleCSVRole 保留其它角色"},
			{model, 830, 845, "newConfigForm 把全部 authors 拼进 WatchAuthors"},
			{model, 914, 942, "splitCSV 整串写回 cfg.Watch.Authors"},
			{dashboard, 384, 392, "观察列表只为 knownRoles 画芯片"},
			{service, 225, 274, "authorAllowed 按完整 authors 列表判断"},
		},
	}
	dashboardReport := Finding{
		ID: "d72aa4c9799f", Kind: KindBug, Severity: SeverityWarning, Inline: true,
		Path: dashboard, StartLine: 384, EndLine: 394,
		Title:    "四个角色芯片之外的 author association 不会显示，但保存后仍然生效",
		Scenario: "保存时会保留隐藏角色，\n轮询仍按它们放行。",
		Fix:      "允许删除已有的隐藏角色。",
		Evidence: []Ref{
			{dashboard, 384, 394, "只遍历 knownRoles 画可切换芯片"},
			{model, 771, 771, "knownRoles 只有这四个角色"},
			{model, 794, 809, "toggleCSVRole 只增删被点的角色"},
			{service, 225, 230, "authorAllowed 对每一项做大小写不敏感匹配"},
		},
	}

	for _, tc := range []struct {
		name   string
		first  Finding
		second Finding
	}{
		{"higher severity first", modelReport, dashboardReport},
		{"higher severity second", dashboardReport, modelReport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Dedupe([]Finding{tc.first, tc.second})
			if len(out) != 1 {
				t.Fatalf("got %d findings, want one", len(out))
			}
			got := out[0]
			if got.ID != modelReport.ID || got.Severity != modelReport.Severity || got.Title != modelReport.Title ||
				got.Path != modelReport.Path || got.StartLine != modelReport.StartLine || got.EndLine != modelReport.EndLine || !got.Inline {
				t.Fatalf("higher severity finding changed: %#v", got)
			}
			wantEvidence := []Ref{
				{model, 771, 771, "knownRoles 只有 OWNER、MEMBER、COLLABORATOR、CONTRIBUTOR"},
				{model, 794, 809, "toggleCSVRole 保留其它角色"},
				{model, 830, 845, "newConfigForm 把全部 authors 拼进 WatchAuthors"},
				{model, 914, 942, "splitCSV 整串写回 cfg.Watch.Authors"},
				{dashboard, 384, 392, "观察列表只为 knownRoles 画芯片"},
				{service, 225, 274, "authorAllowed 按完整 authors 列表判断"},
				{dashboard, 384, 394, "只遍历 knownRoles 画可切换芯片"},
				{service, 225, 230, "authorAllowed 对每一项做大小写不敏感匹配"},
			}
			if !slices.Equal(got.Evidence, wantEvidence) {
				t.Errorf("deduplicated evidence mismatch:\ngot:  %#v\nwant: %#v", got.Evidence, wantEvidence)
			}
		})
	}

	t.Run("overlap with an earlier member after the anchor moves", func(t *testing.T) {
		third := Finding{
			Kind: KindBug, Severity: SeverityWarning, Path: dashboard, StartLine: 393, EndLine: 396,
			Title: "Hidden roles stay active",
		}
		out := Dedupe([]Finding{dashboardReport, modelReport, third})
		if len(out) != 1 {
			t.Fatalf("got %d findings, want one", len(out))
		}
		got := out[0]
		if got.ID != modelReport.ID || got.Path != model || got.StartLine != modelReport.StartLine || got.EndLine != modelReport.EndLine {
			t.Fatalf("higher severity anchor changed: %#v", got)
		}
		ref := Ref{Path: third.Path, StartLine: third.StartLine, EndLine: third.EndLine, Note: third.Title}
		if !slices.Contains(got.Evidence, ref) {
			t.Errorf("missing the third finding's location: %#v", got.Evidence)
		}
	})

	for _, tc := range []struct {
		name   string
		change func(*Finding)
	}{
		{"same title alone", func(f *Finding) { f.Title, f.Evidence = modelReport.Title, nil }},
		{"shared code outside the dashboard anchor", func(f *Finding) { f.StartLine, f.EndLine = 396, 398 }},
		{"no exact shared evidence at either anchor", func(f *Finding) {
			f.Evidence = slices.Clone(f.Evidence)
			f.Evidence[1].EndLine = 772
		}},
		{"different kind", func(f *Finding) { f.Kind = KindSecurity }},
		{"distinct nearby issue", func(f *Finding) {
			f.Path, f.StartLine, f.EndLine, f.Title, f.Evidence = model, 775, 776, "Chip text ignores translations", nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := dashboardReport
			tc.change(&other)
			if out := Dedupe([]Finding{modelReport, other}); len(out) != 2 {
				t.Fatalf("distinct findings were merged: %#v", out)
			}
		})
	}
}

func TestAnchorThenDedupeMatchesOriginalAndClippedEvidenceStarts(t *testing.T) {
	set := testSet()
	set.Files = append(set.Files, &diff.File{Path: "y.go", Hunks: []*diff.Hunk{{
		Lines: []diff.Line{{Kind: diff.LineAdded, HeadLine: 22}},
	}}})
	evidence := []Ref{
		{Path: "x.go", StartLine: 8, EndLine: 12},
		{Path: "y.go", StartLine: 22, EndLine: 22},
	}
	input := []Finding{
		{Kind: KindBug, Severity: SeverityError, Path: "x.go", StartLine: 8, EndLine: 12, Evidence: evidence},
		{Kind: KindBug, Severity: SeverityWarning, Path: "y.go", StartLine: 20, EndLine: 22, Evidence: evidence},
	}
	for i := range input {
		Anchor(&input[i], set)
	}
	if input[0].StartLine != 10 || input[1].StartLine != 22 {
		t.Fatalf("fixture did not clip both anchors: %#v", input)
	}
	out := Dedupe(input)
	if len(out) != 1 || out[0].Path != "x.go" || out[0].StartLine != 10 || !out[0].Inline {
		t.Fatalf("clipped findings were not deduplicated at the inline anchor: %#v", out)
	}
}

func TestDedupeBreaksAnchorTiesDeterministicallyAndKeepsExample(t *testing.T) {
	evidence := []Ref{
		{Path: "a.go", StartLine: 10, EndLine: 12},
		{Path: "b.go", StartLine: 20, EndLine: 22},
	}
	a := Finding{ID: "a", Kind: KindBug, Severity: SeverityWarning, Inline: true, Path: "a.go", StartLine: 10, EndLine: 12, Evidence: evidence}
	b := Finding{ID: "b", Kind: KindBug, Severity: SeverityWarning, Inline: true, Path: "b.go", StartLine: 20, EndLine: 22,
		Title: "Triggers twice", Example: "Submit\nthe same request twice.", Evidence: evidence}
	ref := Ref{Path: b.Path, StartLine: b.StartLine, EndLine: b.EndLine, Note: "Triggers twice — Submit the same request twice."}
	for _, input := range [][]Finding{{a, b}, {b, a}} {
		out := Dedupe(input)
		if len(out) != 1 || out[0].Path != a.Path || out[0].ID != a.ID {
			t.Fatalf("tie did not select the first path: %#v", out)
		}
		if !slices.Contains(out[0].Evidence, ref) {
			t.Errorf("missing the absorbed finding's example: %#v", out[0].Evidence)
		}
	}
}

func TestDedupePreservesInlineAnchorOverHigherSeverityNonInline(t *testing.T) {
	const dashboard = "internal/tray/view_dashboard.go"
	const service = "internal/serve/serve.go"
	evidence := []Ref{
		{Path: dashboard, StartLine: 384, EndLine: 394},
		{Path: service, StartLine: 225, EndLine: 230},
	}
	inline := Finding{
		Kind: KindBug, Severity: SeverityWarning, Inline: true, Path: dashboard, StartLine: 384, EndLine: 394,
		Title: "Hidden dashboard roles remain active", Evidence: evidence,
	}
	overlap := Finding{
		Kind: KindBug, Severity: SeverityWarning, Inline: true, Path: dashboard, StartLine: 390, EndLine: 396,
		Title: "Hidden roles cannot be toggled",
	}
	nonInline := Finding{
		ID: "high", Kind: KindBug, Severity: SeverityError, Path: service, StartLine: 225, EndLine: 230,
		Title: "Hidden roles bypass the dashboard filter", Scenario: "Polling still accepts hidden roles.", Evidence: evidence,
	}
	out := Dedupe([]Finding{inline, overlap, nonInline})
	if len(out) != 1 {
		t.Fatalf("got %d findings, want one", len(out))
	}
	got := out[0]
	if got.Path != dashboard || !got.Inline || got.StartLine != 384 || got.EndLine != 396 {
		t.Fatalf("inline dashboard union was lost: %#v", got)
	}
	if got.ID != nonInline.ID || got.Severity != nonInline.Severity || got.Title != nonInline.Title || got.Scenario != nonInline.Scenario {
		t.Errorf("higher-severity content was lost: %#v", got)
	}
	ref := Ref{Path: service, StartLine: 225, EndLine: 230, Note: nonInline.Title + " — " + nonInline.Scenario}
	if !slices.Contains(got.Evidence, ref) {
		t.Errorf("non-inline service location was lost: %#v", got.Evidence)
	}
}

func TestDedupeFoldsGroupsMatchedByALaterBridge(t *testing.T) {
	aRef := Ref{Path: "a.go", StartLine: 10, EndLine: 12}
	bRef := Ref{Path: "b.go", StartLine: 50, EndLine: 52}
	cRef := Ref{Path: "c.go", StartLine: 80, EndLine: 82}
	a := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "a.go", StartLine: 10, EndLine: 12, Title: "A", Evidence: []Ref{aRef, bRef}}
	b := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "b.go", StartLine: 50, EndLine: 52, Title: "B", Evidence: []Ref{aRef, bRef, cRef}}
	c := Finding{ID: "high", Kind: KindBug, Severity: SeverityError, Path: "c.go", StartLine: 80, EndLine: 82, Title: "C", Evidence: []Ref{bRef, cRef}}
	out := Dedupe([]Finding{a, c, b})
	if len(out) != 1 {
		t.Fatalf("got %d findings, want one", len(out))
	}
	got := out[0]
	if got.ID != c.ID || got.Severity != c.Severity || got.Path != c.Path {
		t.Errorf("higher-severity group was lost: %#v", got)
	}
	if len(got.Evidence) != 3 {
		t.Fatalf("expected 3 deduplicated evidence entries, got %#v", got.Evidence)
	}
	for _, want := range []Ref{
		{Path: "a.go", StartLine: 10, EndLine: 12, Note: "A"},
		{Path: "b.go", StartLine: 50, EndLine: 52, Note: "B"},
		cRef,
	} {
		if !slices.Contains(got.Evidence, want) {
			t.Errorf("missing evidence %#v in %#v", want, got.Evidence)
		}
	}

	later := Finding{Kind: KindBug, Path: "c.go", StartLine: 82, EndLine: 84}
	if out := Dedupe([]Finding{a, c, b, later}); len(out) != 1 || out[0].EndLine != 84 {
		t.Fatalf("later overlap with a folded member was lost: %#v", out)
	}
}

func TestDedupeWidensWinningAnchorAcrossFoldedMembers(t *testing.T) {
	evidence := []Ref{
		{Path: "a.go", StartLine: 10, EndLine: 12},
		{Path: "c.go", StartLine: 90, EndLine: 100},
	}
	a := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "a.go", StartLine: 10, EndLine: 12, Inline: true, Evidence: evidence}
	c := Finding{ID: "high", Kind: KindBug, Severity: SeverityError, Path: "c.go", StartLine: 80, EndLine: 90, Inline: true}
	f := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "c.go", StartLine: 90, EndLine: 100, Inline: true, Evidence: evidence}

	tail := Finding{Kind: KindBug, Severity: SeverityWarning, Path: "c.go", StartLine: 100, EndLine: 110, Inline: true,
		Evidence: []Ref{evidence[0], {Path: "c.go", StartLine: 100, EndLine: 110}}}
	withTail := a
	withTail.Evidence = append(slices.Clone(evidence), tail.Evidence[1])

	for _, tc := range []struct {
		name string
		in   []Finding
		end  int
	}{
		{"later bridge on the winning path", []Finding{a, c, f}, 100},
		{"earlier member reached through the bridge", []Finding{withTail, tail, c, f}, 110},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := Dedupe(tc.in)
			if len(out) != 1 || out[0].ID != c.ID || !out[0].Inline ||
				out[0].Path != c.Path || out[0].StartLine != c.StartLine || out[0].EndLine != tc.end {
				t.Fatalf("want one inline finding at c.go:80-%d, got %#v", tc.end, out)
			}
		})
	}
}

func TestDedupeDoesNotMatchEvidenceInsideAnUnrelatedAnchor(t *testing.T) {
	evidence := []Ref{
		{Path: "a.go", StartLine: 30, EndLine: 32},
		{Path: "b.go", StartLine: 100, EndLine: 102},
	}
	a := Finding{Kind: KindBug, Path: "a.go", StartLine: 10, EndLine: 40, Title: "Updates skip validation", Evidence: evidence}
	b := Finding{Kind: KindBug, Path: "b.go", StartLine: 100, EndLine: 102, Title: "Deletes use a stale value", Evidence: evidence}
	if out := Dedupe([]Finding{a, b}); len(out) != 2 {
		t.Fatalf("distinct findings were merged: %#v", out)
	}
}

func TestDedupeKeepsHighestSeverity(t *testing.T) {
	tests := []struct {
		name   string
		first  Severity
		second Severity
		want   Severity
	}{
		{name: "warning then critical", first: SeverityWarning, second: SeverityCritical, want: SeverityCritical},
		{name: "critical then warning", first: SeverityCritical, second: SeverityWarning, want: SeverityCritical},
		{name: "info then warning", first: SeverityInfo, second: SeverityWarning, want: SeverityWarning},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := Finding{Kind: KindBug, Severity: tc.first, Path: "x.go", StartLine: 10, EndLine: 12, Title: "a"}
			b := Finding{Kind: KindBug, Severity: tc.second, Path: "x.go", StartLine: 12, EndLine: 14, Title: "b"}
			out := Dedupe([]Finding{a, b})
			if len(out) != 1 {
				t.Fatalf("got %d findings", len(out))
			}
			if out[0].Severity != tc.want {
				t.Fatalf("merged severity %q want %q", out[0].Severity, tc.want)
			}
		})
	}
}

func TestDedupeSortsBySeverityRank(t *testing.T) {
	out := Dedupe([]Finding{
		{Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 20, EndLine: 20},
		{Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 1, EndLine: 1},
		{Kind: KindBug, Severity: SeverityInfo, Path: "x.go", StartLine: 40, EndLine: 40},
		{Kind: KindBug, Severity: SeverityError, Path: "x.go", StartLine: 10, EndLine: 10},
	})
	want := []Severity{SeverityCritical, SeverityError, SeverityWarning, SeverityInfo}
	if len(out) != len(want) {
		t.Fatalf("got %d findings", len(out))
	}
	for i, severity := range want {
		if out[i].Severity != severity {
			t.Fatalf("out[%d].Severity=%q want %q (full order %#v)", i, out[i].Severity, severity, out)
		}
	}
}

func TestAnchorShrinksRangeToFirstHunk(t *testing.T) {
	set := &diff.Set{Files: []*diff.File{{
		Path: "x.go",
		Hunks: []*diff.Hunk{
			{Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 11},
				{Kind: diff.LineAdded, HeadLine: 12},
			}},
			{Lines: []diff.Line{
				{Kind: diff.LineAdded, HeadLine: 20},
				{Kind: diff.LineAdded, HeadLine: 21},
			}},
		},
	}}}
	spanning := Finding{Path: "x.go", StartLine: 11, EndLine: 21}
	Anchor(&spanning, set)
	if !spanning.Inline || spanning.StartLine != 11 || spanning.EndLine != 12 {
		t.Fatalf("spanning range not shrunk to first hunk: %#v", spanning)
	}
	insideSecond := Finding{Path: "x.go", StartLine: 20, EndLine: 21}
	Anchor(&insideSecond, set)
	if !insideSecond.Inline || insideSecond.StartLine != 20 || insideSecond.EndLine != 21 {
		t.Fatalf("range inside second hunk changed: %#v", insideSecond)
	}
	gap := Finding{Path: "x.go", StartLine: 15, EndLine: 16}
	Anchor(&gap, set)
	if gap.Inline {
		t.Fatalf("gap range became inline: %#v", gap)
	}
}

func TestDedupeAdoptsHigherSeverityContent(t *testing.T) {
	lighter := Finding{
		Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 12,
		ID: Fingerprint(KindBug, "x.go", "extra log line"), Title: "extra log line", Scenario: "logs too much",
	}
	heavier := Finding{
		Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 12, EndLine: 14,
		ID: Fingerprint(KindBug, "x.go", "data loss on write failure"), Title: "data loss on write failure",
		Scenario: "writes silently drop user data", Example: "write fails", Fix: "check the error",
	}
	out := Dedupe([]Finding{lighter, heavier})
	if len(out) != 1 {
		t.Fatalf("got %d findings", len(out))
	}
	merged := out[0]
	if merged.Title != heavier.Title || merged.Scenario != heavier.Scenario || merged.Example != heavier.Example || merged.Fix != heavier.Fix {
		t.Fatalf("merged content not adopted from the higher severity finding: %#v", merged)
	}
	if merged.ID != heavier.ID {
		t.Fatalf("merged ID %q, want fingerprint of the adopted title %q", merged.ID, heavier.ID)
	}
	if merged.StartLine != 10 || merged.EndLine != 14 {
		t.Fatalf("merged range %d-%d, want union 10-14", merged.StartLine, merged.EndLine)
	}
}

func TestDedupeKeepsFirstContentWhenSeverityIsNotHigher(t *testing.T) {
	heavier := Finding{
		Kind: KindBug, Severity: SeverityCritical, Path: "x.go", StartLine: 10, EndLine: 12,
		ID: Fingerprint(KindBug, "x.go", "heavy"), Title: "heavy",
	}
	lighter := Finding{
		Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 12, EndLine: 14,
		ID: Fingerprint(KindBug, "x.go", "light"), Title: "light",
	}
	out := Dedupe([]Finding{heavier, lighter})
	if len(out) != 1 {
		t.Fatalf("got %d findings", len(out))
	}
	if out[0].Title != "heavy" || out[0].ID != heavier.ID {
		t.Fatalf("merged content changed without a higher rank: %#v", out[0])
	}
}

func TestBaseID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0123456789ab", "0123456789ab"},
		{"0123456789ab-2", "0123456789ab"},
		{"0123456789ab-12", "0123456789ab"},
		{"0123456789ab-", "0123456789ab-"},
		{"0123456789ab-2a", "0123456789ab-2a"},
		{"", ""},
	} {
		if got := BaseID(tc.in); got != tc.want {
			t.Errorf("BaseID(%q)=%q want %q", tc.in, got, tc.want)
		}
	}
}

func TestCandidateToFindingDeduplicatesEvidence(t *testing.T) {
	f := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "a.go",
		StartLine: 10,
		EndLine:   12,
		Title:     "dup evidence",
		Evidence: []Ref{
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: ""},
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: "first non-empty note"},
			{Path: "a.go", StartLine: 10, EndLine: 12, Note: "duplicate phrasing"},
			{Path: "b.go", StartLine: 20, EndLine: 0, Note: "single line"},
			{Path: "b.go", StartLine: 20, EndLine: 20, Note: "same single line"},
			{Path: "", StartLine: 0, EndLine: 0, Note: "general note 1"},
			{Path: "", StartLine: 0, EndLine: 0, Note: "general note 2"},
			{Path: "", StartLine: 0, EndLine: 0, Note: "general note 1"},
		},
	})
	want := []Ref{
		{Path: "a.go", StartLine: 10, EndLine: 12, Note: "first non-empty note"},
		{Path: "b.go", StartLine: 20, EndLine: 0, Note: "single line"},
		{Path: "", StartLine: 0, EndLine: 0, Note: "general note 1"},
		{Path: "", StartLine: 0, EndLine: 0, Note: "general note 2"},
	}
	if !slices.Equal(f.Evidence, want) {
		t.Fatalf("Evidence = %#v, want %#v", f.Evidence, want)
	}
}

func TestDedupeOverlappingFindingsDeduplicatesSharedEvidence(t *testing.T) {
	low := Finding{
		Kind: KindBug, Severity: SeverityWarning, Path: "x.go", StartLine: 10, EndLine: 12, Title: "low",
		Evidence: []Ref{
			{Path: "x.go", StartLine: 10, EndLine: 12, Note: "low note"},
			{Path: "y.go", StartLine: 5, EndLine: 5, Note: "only in low"},
		},
	}
	high := Finding{
		Kind: KindBug, Severity: SeverityError, Path: "x.go", StartLine: 11, EndLine: 14, Title: "high",
		Evidence: []Ref{
			{Path: "x.go", StartLine: 10, EndLine: 12, Note: "high note"},
		},
	}
	for _, in := range [][]Finding{{low, high}, {high, low}} {
		out := Dedupe(in)
		if len(out) != 1 {
			t.Fatalf("got %d findings, want 1", len(out))
		}
		want := []Ref{
			{Path: "x.go", StartLine: 10, EndLine: 12, Note: "high note"},
			{Path: "y.go", StartLine: 5, EndLine: 5, Note: "only in low"},
		}
		if !slices.Equal(out[0].Evidence, want) {
			t.Fatalf("Evidence = %#v, want %#v", out[0].Evidence, want)
		}
	}
}

func TestCloneFindingClearsTransientFields(t *testing.T) {
	orig := Finding{
		ID:           "f1",
		Kind:         KindBug,
		Severity:     SeverityError,
		Path:         "a.go",
		StartLine:    10,
		EndLine:      14,
		ExistingCode: "cfg := load()",
		Title:        "Load fails on nil",
		Evidence:     []Ref{{Path: "a.go", StartLine: 10, EndLine: 12, Note: "orig"}},
		rawStartLine: 9,
		mergedCodes:  []string{"use(cfg.Field)"},
		sourceGroup:  2,
	}
	cloned := CloneFinding(orig)
	if cloned.rawStartLine != 0 {
		t.Fatalf("rawStartLine = %d, want 0", cloned.rawStartLine)
	}
	if cloned.mergedCodes != nil {
		t.Fatalf("mergedCodes = %#v, want nil", cloned.mergedCodes)
	}
	if cloned.sourceGroup != 0 {
		t.Fatalf("sourceGroup = %d, want 0", cloned.sourceGroup)
	}
	cloned.Evidence[0].Note = "mutated"
	if orig.Evidence[0].Note != "orig" {
		t.Fatalf("mutating cloned Evidence affected original: %q", orig.Evidence[0].Note)
	}
}
