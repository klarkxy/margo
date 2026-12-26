package finding

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

type Kind string

const (
	KindBug         Kind = "bug"
	KindSecurity    Kind = "security"
	KindInvestigate Kind = "investigate"
)

type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityError    Severity = "error"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info"
)

// Canonical maps legacy severity names ("high", "medium", "low") to their
// current four-level equivalents while leaving canonical and unknown values intact.
func (s Severity) Canonical() Severity {
	switch s {
	case SeverityCritical:
		return SeverityCritical
	case SeverityError, "high":
		return SeverityError
	case SeverityWarning, "medium", "low":
		return SeverityWarning
	case SeverityInfo:
		return SeverityInfo
	default:
		return s
	}
}

func (s Severity) Rank() int {
	switch s.Canonical() {
	case SeverityCritical:
		return 4
	case SeverityError:
		return 3
	case SeverityWarning:
		return 2
	case SeverityInfo:
		return 1
	default:
		return 0
	}
}

// Valid reports whether s is one of the four canonical severity levels.
func (s Severity) Valid() bool {
	switch s {
	case SeverityCritical, SeverityError, SeverityWarning, SeverityInfo:
		return true
	default:
		return false
	}
}

// Below reports a known severity ranked lower than threshold. An unknown
// severity or threshold never counts as below, so a missing classification
// keeps its inline comment and a missing threshold falls back to the default.
// Legacy "low" findings remain below a legacy "medium" threshold so historical
// snapshots and in-flight publish reconciliations keep their original folding.
func (s Severity) Below(threshold Severity) bool {
	if threshold == "medium" && s == "low" {
		return true
	}
	cs := s.Canonical()
	ct := threshold.Canonical()
	if !cs.Valid() || !ct.Valid() {
		return false
	}
	return cs.Rank() < ct.Rank()
}

const (
	AssessmentApproved         = "approved"
	AssessmentChangesRequested = "changes-requested"
	AssessmentNeedsDecision    = "needs-decision"
)

type Assessment struct {
	Verdict   string `json:"verdict,omitempty"`
	Summary   string `json:"summary,omitempty"`
	Direction string `json:"direction,omitempty"`
}

func CloneAssessment(a *Assessment) *Assessment {
	if a == nil {
		return nil
	}
	copyVal := *a
	return &copyVal
}

func NormalizeAssessment(a *Assessment) *Assessment {
	if a == nil {
		return nil
	}
	verdict := strings.ToLower(strings.TrimSpace(a.Verdict))
	switch verdict {
	case AssessmentApproved, AssessmentChangesRequested, AssessmentNeedsDecision:
	default:
		verdict = ""
	}
	summary := strings.TrimSpace(strings.ReplaceAll(a.Summary, "\r\n", "\n"))
	direction := strings.TrimSpace(strings.ReplaceAll(a.Direction, "\r\n", "\n"))
	if verdict == "" && summary == "" && direction == "" {
		return nil
	}
	return &Assessment{
		Verdict:   verdict,
		Summary:   summary,
		Direction: direction,
	}
}

type Ref struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Note      string `json:"note"`
}

type Finding struct {
	ID           string   `json:"id"`
	Kind         Kind     `json:"kind"`
	Severity     Severity `json:"severity"`
	Path         string   `json:"path"`
	StartLine    int      `json:"start_line"`
	EndLine      int      `json:"end_line"`
	ExistingCode string   `json:"existing_code,omitempty"`
	Title        string   `json:"title"`
	Scenario     string   `json:"scenario"`
	Evidence     []Ref    `json:"evidence"`
	Example      string   `json:"example,omitempty"`
	Fix          string   `json:"fix,omitempty"`
	Status       string   `json:"status"`
	Inline       bool     `json:"inline"`

	rawStartLine int
	mergedCodes  []string
	sourceGroup  int
}

// CloneFinding returns a deep copy of f with transient unexported deduplication
// fields cleared, matching the persisted JSON representation.
func CloneFinding(f Finding) Finding {
	f.Evidence = slices.Clone(f.Evidence)
	f.rawStartLine = 0
	f.mergedCodes = nil
	f.sourceGroup = 0
	return f
}

type Candidate struct {
	ID           string   `json:"id"`
	Kind         Kind     `json:"kind"`
	Severity     Severity `json:"severity"`
	Path         string   `json:"path"`
	StartLine    int      `json:"start_line"`
	EndLine      int      `json:"end_line"`
	ExistingCode string   `json:"existing_code,omitempty"`
	Title        string   `json:"title"`
	Scenario     string   `json:"scenario"`
	Evidence     []Ref    `json:"evidence"`
	Example      string   `json:"example"`
	Fix          string   `json:"fix"`
	Group        int      `json:"-"`
}

func NormalizeTitle(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func NormalizeCode(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// NormalizeCodeForFingerprint normalizes existing_code for drift-resilient
// matching. Numbered-diff prefixes are stripped ONLY when every non-blank line
// matches Margo's aligned numbered-diff format ("%5d + " or "%5d   ") with >=2
// strictly increasing line numbers, so raw numeric expressions such as
// "1 + x\n2 + y" or "1  a\n2  b" are never misclassified or corrupted.
func NormalizeCodeForFingerprint(s string) string {
	lines := parseExistingCode(s)
	if len(lines) == 0 {
		return ""
	}
	if stripped, ok := stripAlignedNumberedDiffLines(lines); ok {
		lines = stripped
	}
	return NormalizeCode(strings.Join(lines, "\n"))
}

func Fingerprint(kind Kind, path, title string) string {
	sum := sha1.Sum([]byte(string(kind) + "\x00" + path + "\x00" + NormalizeTitle(title)))
	return hex.EncodeToString(sum[:])[:12]
}

// CodeFingerprint returns a drift-resilient secondary fingerprint derived from
// kind, path, and normalized existing_code. Returns "" when existingCode
// contains no non-whitespace characters.
func CodeFingerprint(kind Kind, path, existingCode string) string {
	norm := NormalizeCodeForFingerprint(existingCode)
	if norm == "" {
		return ""
	}
	sum := sha1.Sum([]byte(string(kind) + "\x00" + path + "\x00" + norm))
	return hex.EncodeToString(sum[:])[:12]
}

func CandidateToFinding(c Candidate) Finding {
	return Finding{
		ID:           Fingerprint(c.Kind, c.Path, c.Title),
		Kind:         c.Kind,
		Severity:     c.Severity.Canonical(),
		Path:         c.Path,
		StartLine:    c.StartLine,
		EndLine:      c.EndLine,
		ExistingCode: c.ExistingCode,
		Title:        c.Title,
		Scenario:     c.Scenario,
		Evidence:     DedupeEvidence(c.Evidence),
		Example:      c.Example,
		Fix:          c.Fix,
		Status:       "open",
		sourceGroup:  c.Group,
	}
}

func Anchor(f *Finding, set *diff.Set) {
	if f.StartLine < 1 {
		f.StartLine = 1
	}
	if f.EndLine < f.StartLine {
		f.EndLine = f.StartLine
	}
	var file *diff.File
	for _, df := range set.Files {
		if df.Path == f.Path {
			file = df
			break
		}
	}
	if file == nil {
		f.Inline = false
		return
	}
	var selected *diff.Hunk
	firstCommentable := 0
	for _, h := range file.Hunks {
		first, _, count := commentableRange(h, f.StartLine, f.EndLine)
		if count > 0 && (firstCommentable == 0 || first < firstCommentable) {
			firstCommentable = first
			selected = h
		}
	}
	if selected == nil {
		f.Inline = false
		return
	}
	first, last, _ := commentableRange(selected, f.StartLine, f.EndLine)
	if f.rawStartLine == 0 && first > f.StartLine {
		f.rawStartLine = f.StartLine
	}
	f.StartLine = first
	f.EndLine = last
	f.Inline = true
}

func commentableRange(h *diff.Hunk, start, end int) (first, last, count int) {
	for _, line := range h.Lines {
		if line.Kind != diff.LineContext && line.Kind != diff.LineAdded {
			continue
		}
		if line.HeadLine < start || line.HeadLine > end {
			continue
		}
		if count == 0 || line.HeadLine < first {
			first = line.HeadLine
		}
		if line.HeadLine > last {
			last = line.HeadLine
		}
		count++
	}
	return first, last, count
}

func overlaps(aStart, aEnd, bStart, bEnd int) bool {
	return aStart <= bEnd && bStart <= aEnd
}

func sharedAnchorEvidence(a, b []Ref, anchor Finding) (shared, exact bool) {
	if anchor.Path == "" || anchor.StartLine < 1 || anchor.EndLine < anchor.StartLine {
		return false, false
	}
	for _, x := range a {
		if x.Path != anchor.Path || x.StartLine < 1 || x.EndLine < x.StartLine ||
			(x.StartLine != anchor.StartLine && x.StartLine != anchor.rawStartLine) {
			continue
		}
		for _, y := range b {
			if y.Path != anchor.Path || y.StartLine != x.StartLine || y.EndLine < y.StartLine {
				continue
			}
			if x.EndLine == y.EndLine {
				return true, true
			}
			shared = true
		}
	}
	return shared, false
}

func sameCrossFileCause(a, b Finding) bool {
	aShared, aExact := sharedAnchorEvidence(a.Evidence, b.Evidence, a)
	bShared, bExact := sharedAnchorEvidence(b.Evidence, a.Evidence, b)
	return aShared && bShared && (aExact || bExact)
}

func evidenceRichness(f Finding) (refs, noted int) {
	deduped := DedupeEvidence(f.Evidence)
	for _, r := range deduped {
		if strings.TrimSpace(r.Note) != "" {
			noted++
		}
	}
	return len(deduped), noted
}

func compareRichness(a, b Finding) int {
	aRefs, aNoted := evidenceRichness(a)
	bRefs, bNoted := evidenceRichness(b)
	return cmp.Or(cmp.Compare(aRefs, bRefs), cmp.Compare(aNoted, bNoted))
}

func mergeSeparateAnchors(a, b Finding) Finding {
	severity := cmp.Compare(b.Severity.Rank(), a.Severity.Rank())
	richness := compareRichness(b, a)
	if severity > 0 || (severity == 0 && (richness > 0 || (richness == 0 && a.Inline == b.Inline && compareAnchors(b, a) < 0))) {
		a, b = b, a
	}
	prevCode := a.ExistingCode
	a.Evidence = unionEvidence(a.Evidence, b.Evidence)
	related := []Ref{relatedAnchor(b)}
	if b.Inline && !a.Inline {
		related = append(related, relatedAnchor(a))
		a.Path, a.StartLine, a.EndLine, a.Inline = b.Path, b.StartLine, b.EndLine, b.Inline
		a.ExistingCode = b.ExistingCode
		a.rawStartLine = b.rawStartLine
	}
	a.mergedCodes = unionMergedCodes(a.mergedCodes, b.mergedCodes, prevCode, b.ExistingCode, a.ExistingCode)
	for _, ref := range related {
		if !hasNonEmptyEvidenceAt(a.Evidence, ref.Path, ref.StartLine) {
			a.Evidence = unionEvidence(a.Evidence, []Ref{ref})
		}
	}
	return a
}

func compareAnchors(a, b Finding) int {
	return cmp.Or(
		cmp.Compare(a.Path, b.Path),
		cmp.Compare(a.StartLine, b.StartLine),
		cmp.Compare(a.EndLine, b.EndLine),
		cmp.Compare(a.ID, b.ID),
	)
}

func relatedAnchor(f Finding) Ref {
	var parts []string
	for _, text := range []string{f.Title, f.Scenario, f.Example, f.Fix} {
		if line := strings.Join(strings.Fields(text), " "); line != "" {
			parts = append(parts, line)
		}
	}
	return Ref{Path: f.Path, StartLine: f.StartLine, EndLine: f.EndLine, Note: strings.Join(parts, " — ")}
}

func mergeFindings(a, b Finding) Finding {
	if a.Path != b.Path || !overlaps(a.StartLine, a.EndLine, b.StartLine, b.EndLine) {
		return mergeSeparateAnchors(a, b)
	}
	prevCode := a.ExistingCode
	sevCmp := cmp.Compare(b.Severity.Rank(), a.Severity.Rank())
	bHigher := sevCmp > 0 || (sevCmp == 0 && compareRichness(b, a) > 0)
	if bHigher {
		a.ID = b.ID
		a.Severity = b.Severity
		a.Title = b.Title
		a.Scenario = b.Scenario
		a.Example = b.Example
		a.Fix = b.Fix
		if b.ExistingCode != "" {
			a.ExistingCode = b.ExistingCode
		}
	} else if a.ExistingCode == "" && b.ExistingCode != "" {
		a.ExistingCode = b.ExistingCode
	}
	a.mergedCodes = unionMergedCodes(a.mergedCodes, b.mergedCodes, prevCode, b.ExistingCode, a.ExistingCode)
	extendAnchor(&a, b)
	if bHigher {
		a.Evidence = unionEvidence(b.Evidence, a.Evidence)
	} else {
		a.Evidence = unionEvidence(a.Evidence, b.Evidence)
	}
	return a
}

func unionMergedCodes(aExtra, bExtra []string, prevCode, otherCode, primary string) []string {
	primaryNorm := NormalizeCodeForFingerprint(primary)
	seen := map[string]bool{}
	if primaryNorm != "" {
		seen[primaryNorm] = true
	}
	var out []string
	add := func(raw string) {
		norm := NormalizeCodeForFingerprint(raw)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, raw)
	}
	for _, s := range aExtra {
		add(s)
	}
	for _, s := range bExtra {
		add(s)
	}
	add(prevCode)
	add(otherCode)
	return out
}

func extendAnchor(a *Finding, b Finding) {
	if b.StartLine < a.StartLine {
		a.StartLine = b.StartLine
		a.rawStartLine = b.rawStartLine
	}
	a.EndLine = max(a.EndLine, b.EndLine)
	a.Inline = a.Inline || b.Inline
}

func widenAnchor(anchor *Finding, members []Finding) {
	for {
		start, end := anchor.StartLine, anchor.EndLine
		for _, member := range members {
			if member.Path == anchor.Path && overlaps(anchor.StartLine, anchor.EndLine, member.StartLine, member.EndLine) {
				extendAnchor(anchor, member)
			}
		}
		if anchor.StartLine == start && anchor.EndLine == end {
			return
		}
	}
}

func groupHasSourceGroup(members []Finding, sourceGroup int) bool {
	if sourceGroup <= 0 {
		return false
	}
	for _, m := range members {
		if m.sourceGroup == sourceGroup {
			return true
		}
	}
	return false
}

func groupsShareSourceGroup(a, b []Finding) bool {
	for _, ma := range a {
		if ma.sourceGroup > 0 && groupHasSourceGroup(b, ma.sourceGroup) {
			return true
		}
	}
	return false
}

func Dedupe(in []Finding) []Finding {
	type group struct {
		finding Finding
		members []Finding
	}
	groups := make([]group, 0, len(in))
	for _, f := range in {
		type matchKind uint8
		const (
			matchNone matchKind = iota
			matchSemantic
			matchStructural
		)
		matches := make([]matchKind, len(groups))
		primary := -1
		for i, g := range groups {
			if g.finding.Kind != f.Kind {
				continue
			}
			if slices.ContainsFunc(g.members, func(member Finding) bool {
				if member.Path == f.Path {
					return overlaps(member.StartLine, member.EndLine, f.StartLine, f.EndLine)
				}
				return sameCrossFileCause(member, f)
			}) {
				matches[i] = matchStructural
				if primary == -1 || matches[primary] != matchStructural {
					primary = i
				}
				continue
			}
			if !groupHasSourceGroup(g.members, f.sourceGroup) && slices.ContainsFunc(g.members, func(member Finding) bool {
				return member.Path == f.Path && sameSemanticCause(member, f)
			}) {
				matches[i] = matchSemantic
				if primary == -1 {
					primary = i
				}
			}
		}
		if primary == -1 {
			groups = append(groups, group{finding: f, members: []Finding{f}})
			continue
		}
		groups[primary].finding = mergeFindings(groups[primary].finding, f)
		groups[primary].members = append(groups[primary].members, f)
		primaryStructural := matches[primary] == matchStructural

		kept := make([]group, 0, len(groups))
		targetIdx := -1
		for i, g := range groups {
			if i == primary {
				targetIdx = len(kept)
				kept = append(kept, g)
				continue
			}
			if matches[i] == matchNone {
				kept = append(kept, g)
				continue
			}
			// Never transitively collapse two groups that share a same-direction
			// member unless BOTH links to f are structural.
			if (!primaryStructural || matches[i] != matchStructural) && groupsShareSourceGroup(groups[primary].members, g.members) {
				kept = append(kept, g)
				continue
			}
			groups[primary].finding = mergeFindings(groups[primary].finding, g.finding)
			groups[primary].members = append(groups[primary].members, g.members...)
			if targetIdx >= 0 {
				kept[targetIdx] = groups[primary]
			}
		}
		groups = kept
	}
	out := make([]Finding, 0, len(groups))
	for _, g := range groups {
		widenAnchor(&g.finding, g.members)
		out = append(out, g.finding)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity.Rank() != out[j].Severity.Rank() {
			return out[i].Severity.Rank() > out[j].Severity.Rank()
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].StartLine < out[j].StartLine
	})
	return out
}

func normalizedRefRange(r Ref) (path string, start, end int) {
	path = strings.TrimSpace(r.Path)
	start, end = r.StartLine, r.EndLine
	if end < start {
		if end <= 0 {
			end = start
		} else {
			start, end = end, start
		}
	}
	if start <= 0 && end > 0 {
		start = end
	}
	return path, start, end
}

func hasNonEmptyEvidenceAt(refs []Ref, path string, startLine int) bool {
	targetPath := strings.TrimSpace(path)
	if targetPath == "" || startLine <= 0 {
		return false
	}
	for _, r := range refs {
		rp, rs, _ := normalizedRefRange(r)
		if rp == targetPath && rs == startLine && strings.TrimSpace(r.Note) != "" {
			return true
		}
	}
	return false
}

// DedupeEvidence deduplicates evidence references by normalized (Path, StartLine, EndLine),
// keeping the first non-empty Note when duplicates refer to the same location.
func DedupeEvidence(refs []Ref) []Ref {
	if len(refs) == 0 {
		return nil
	}
	index := make(map[string]int, len(refs))
	out := make([]Ref, 0, len(refs))
	for _, r := range refs {
		path, start, end := normalizedRefRange(r)
		var key string
		if path == "" && start <= 0 && end <= 0 {
			key = "note:" + strings.TrimSpace(r.Note)
		} else {
			key = fmt.Sprintf("%s:%d:%d", path, start, end)
		}
		if idx, exists := index[key]; exists {
			if strings.TrimSpace(out[idx].Note) == "" && strings.TrimSpace(r.Note) != "" {
				out[idx].Note = r.Note
				if out[idx].EndLine < out[idx].StartLine && end >= start {
					out[idx].StartLine, out[idx].EndLine = start, end
				}
			}
			continue
		}
		index[key] = len(out)
		out = append(out, r)
	}
	return out
}

func unionEvidence(a, b []Ref) []Ref {
	combined := make([]Ref, 0, len(a)+len(b))
	combined = append(combined, a...)
	combined = append(combined, b...)
	return DedupeEvidence(combined)
}

func DecodeFindingsReport(raw json.RawMessage) ([]Candidate, *Assessment, error) {
	var payload struct {
		Findings   []Candidate `json:"findings"`
		Assessment *Assessment `json:"assessment,omitempty"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, nil, err
	}
	return payload.Findings, NormalizeAssessment(payload.Assessment), nil
}

func DecodeFindings(raw json.RawMessage) ([]Candidate, error) {
	var payload struct {
		Findings []Candidate `json:"findings"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload.Findings, nil
}

const (
	RecheckResolved = "resolved"
	RecheckOpen     = "open"
	RecheckUnclear  = "unclear"
	RecheckRebutted = "rebutted"
)

type Recheck struct {
	ID        string   `json:"id"`
	Status    string   `json:"status"`
	Note      string   `json:"note,omitempty"`
	Kind      Kind     `json:"kind"`
	Severity  Severity `json:"severity,omitempty"`
	Title     string   `json:"title"`
	Path      string   `json:"path"`
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`

	// ExecutionFailed marks a synthetic unclear result after a failed agent run.
	ExecutionFailed bool `json:"execution_failed,omitempty"`
}

func BaseID(id string) string {
	i := strings.LastIndexByte(id, '-')
	if i < 0 || i == len(id)-1 {
		return id
	}
	for _, c := range id[i+1:] {
		if c < '0' || c > '9' {
			return id
		}
	}
	return id[:i]
}

// RenameMap builds an old-path -> new-path mapping from one or more diff sets.
func RenameMap(sets ...*diff.Set) map[string]string {
	var renames map[string]string
	for _, set := range sets {
		if set == nil {
			continue
		}
		for _, f := range set.Files {
			if f == nil || f.Status != diff.StatusRenamed || f.OldPath == "" || f.Path == "" || f.OldPath == f.Path {
				continue
			}
			if renames == nil {
				renames = make(map[string]string)
			}
			renames[f.OldPath] = f.Path
		}
	}
	return renames
}

// renameMapsPerSet preserves one rename map per diff set so reused paths across
// snapshots (for example incremental Diff vs full-PR Anchor) do not overwrite
// each other's rename edges.
func renameMapsPerSet(sets ...*diff.Set) []map[string]string {
	var maps []map[string]string
	for _, set := range sets {
		if m := RenameMap(set); len(m) > 0 {
			maps = append(maps, m)
		}
	}
	return maps
}

// resolveSingleHopRename looks up at most one rename hop within a single diff
// snapshot so unrelated renames (a->b and b->c in one snapshot) are never
// chained together.
func resolveSingleHopRename(path string, renames map[string]string) string {
	if path == "" || len(renames) == 0 {
		return path
	}
	if next, ok := renames[path]; ok && next != "" {
		return next
	}
	return path
}

func resolveRenamePaths(path string, renameSets []map[string]string) []string {
	if path == "" {
		return nil
	}
	if len(renameSets) == 0 {
		return []string{path}
	}
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	// Apply at most one rename hop per snapshot independently, plus ordered
	// single-hop composition across chronologically ordered snapshots without
	// multi-hop chaining inside any single snapshot.
	for _, m := range renameSets {
		add(resolveSingleHopRename(path, m))
	}
	cur := path
	visited := map[string]bool{cur: true}
	for _, m := range renameSets {
		next := resolveSingleHopRename(cur, m)
		if next != "" && !visited[next] {
			visited[next] = true
			cur = next
			add(cur)
		}
	}
	return out
}

func FilterKnown(found, known []Finding) []Finding {
	return filterKnownWithRenameSets(found, known, nil)
}

func FilterKnownWithDiff(found, known []Finding, sets ...*diff.Set) []Finding {
	return filterKnownWithRenameSets(found, known, renameMapsPerSet(sets...))
}

func FilterKnownWithRenames(found, known []Finding, renames map[string]string) []Finding {
	if len(renames) == 0 {
		return filterKnownWithRenameSets(found, known, nil)
	}
	return filterKnownWithRenameSets(found, known, []map[string]string{renames})
}

const knownCodeLineDriftLimit = 5

type normalizedSnippet struct {
	full  string
	lines []string
}

func normalizeSnippet(raw string) (normalizedSnippet, bool) {
	lines := parseExistingCode(raw)
	if len(lines) == 0 {
		return normalizedSnippet{}, false
	}
	if stripped, ok := stripAlignedNumberedDiffLines(lines); ok {
		lines = stripped
	}
	normLines := make([]string, 0, len(lines))
	for _, line := range lines {
		if n := NormalizeCode(line); n != "" {
			normLines = append(normLines, n)
		}
	}
	if len(normLines) == 0 {
		return normalizedSnippet{}, false
	}
	return normalizedSnippet{
		full:  strings.Join(normLines, " "),
		lines: normLines,
	}, true
}

func findingSnippets(f Finding) []normalizedSnippet {
	var out []normalizedSnippet
	seen := map[string]bool{}
	add := func(raw string) {
		snip, ok := normalizeSnippet(raw)
		if !ok || seen[snip.full] {
			return
		}
		seen[snip.full] = true
		out = append(out, snip)
	}
	add(f.ExistingCode)
	for _, extra := range f.mergedCodes {
		add(extra)
	}
	return out
}

func filterKnownWithRenameSets(found, known []Finding, renameSets []map[string]string) []Finding {
	if len(known) == 0 {
		return found
	}
	knownBaseIDs := make(map[string]bool, len(known))
	type kindPath struct {
		kind Kind
		path string
	}
	knownByKindPath := make(map[kindPath][]Finding, len(known))
	var knownRenamedTitleKeys map[string]bool
	if len(renameSets) > 0 {
		knownRenamedTitleKeys = make(map[string]bool, len(known))
	}
	for _, b := range known {
		if id := BaseID(b.ID); id != "" {
			knownBaseIDs[id] = true
		}
		for _, mapped := range resolveRenamePaths(b.Path, renameSets) {
			if len(findingSnippets(b)) > 0 {
				kp := kindPath{kind: b.Kind, path: mapped}
				knownByKindPath[kp] = append(knownByKindPath[kp], b)
			}
			if knownRenamedTitleKeys != nil && b.Kind != "" && mapped != "" && b.Title != "" {
				knownRenamedTitleKeys[Fingerprint(b.Kind, mapped, b.Title)] = true
			}
		}
	}
	out := found[:0]
	for _, a := range found {
		if id := BaseID(a.ID); id != "" && knownBaseIDs[id] {
			continue
		}
		// Found findings are already at HEAD paths; compare directly against
		// forward-mapped known paths and always require line or title
		// disambiguation (even for 1:1 snippet matches) so two distinct issues
		// sharing a common line like "return nil" are never conflated.
		if aSnips := findingSnippets(a); len(aSnips) > 0 {
			if candidates := knownByKindPath[kindPath{kind: a.Kind, path: a.Path}]; len(candidates) > 0 {
				if matchesKnownCode(a, aSnips, candidates) {
					continue
				}
			}
		}
		if knownRenamedTitleKeys != nil && a.Kind != "" && a.Path != "" && a.Title != "" &&
			knownRenamedTitleKeys[Fingerprint(a.Kind, a.Path, a.Title)] {
			continue
		}
		out = append(out, a)
	}
	return out
}

func matchesKnownCode(a Finding, aSnips []normalizedSnippet, candidates []Finding) bool {
	normTitle := NormalizeTitle(a.Title)
	aEnd := max(a.StartLine, a.EndLine)
	for _, b := range candidates {
		bSnips := findingSnippets(b)
		if !snippetsMatch(aSnips, bSnips) {
			continue
		}
		if normTitle != "" && normTitle == NormalizeTitle(b.Title) {
			return true
		}
		if a.StartLine > 0 && b.StartLine > 0 &&
			spanDistance(a.StartLine, aEnd, b.StartLine, max(b.StartLine, b.EndLine)) <= knownCodeLineDriftLimit {
			return true
		}
	}
	return false
}

func snippetsMatch(aSnips, bSnips []normalizedSnippet) bool {
	for _, ac := range aSnips {
		for _, bc := range bSnips {
			if ac.full == bc.full {
				return true
			}
			// Allow whole-line contiguous containment for merged/widened spans
			// without matching inside identifiers or after unary negation.
			if containsNormalizedLines(ac, bc) || containsNormalizedLines(bc, ac) {
				return true
			}
		}
	}
	return false
}

func containsNormalizedLines(longer, shorter normalizedSnippet) bool {
	if len(shorter.lines) == 0 || len(shorter.lines) > len(longer.lines) || len(shorter.full) < 12 {
		return false
	}
	limit := len(longer.lines) - len(shorter.lines)
	for i := 0; i <= limit; i++ {
		if slices.Equal(longer.lines[i:i+len(shorter.lines)], shorter.lines) {
			return true
		}
	}
	return false
}

func spanDistance(aStart, aEnd, bStart, bEnd int) int {
	if overlaps(aStart, aEnd, bStart, bEnd) {
		return 0
	}
	if aEnd < bStart {
		return bStart - aEnd
	}
	return aStart - bEnd
}
