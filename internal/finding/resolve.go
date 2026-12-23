package finding

import (
	"errors"
	"os"
	"regexp"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

// HeadFileReader reads the head-side full text of a repository-relative path.
// It returns os.ErrNotExist when the file is absent (or non-text/deleted), and
// another non-nil error when reading fails so callers can distinguish missing
// files from read failures.
type HeadFileReader func(path string) (string, error)

type numberedLine struct {
	num  int
	text string
}

type lineSpan struct {
	start int
	end   int
}

type matchMode int

const (
	matchExactTrimmed matchMode = iota
	matchNormSpace
)

type matchStatus int

const (
	matchNotFound matchStatus = iota
	matchResolved
	matchAmbiguous
	matchDeletionOnly
)

// numberedDiffPrefixRe matches Margo's numbered diff prefixes:
//   - added lines:   "   10 + code" (one space, '+', optional space)
//   - context lines: "   10   code" (2-3 spaces, without consuming a unary '+' in code)
//
// It never strips bare unary +/- operators from ordinary source lines.
var numberedDiffPrefixRe = regexp.MustCompile(`^[ \t]*[0-9]+(?:[ \t]\+[ \t]?|[ \t]{2,3})`)

// ResolveLocation uses f.ExistingCode to refine f.StartLine and f.EndLine on
// the head side (RIGHT) and, if needed, relocate f.Path across changed files
// when exactly one other changed file matches. It never writes base-side line
// numbers into StartLine/EndLine. When resolution does not yield a unique head
// match, f is left unchanged so callers can fall back to Anchor.
func ResolveLocation(f *Finding, set *diff.Set, readHead HeadFileReader) bool {
	if f == nil || set == nil {
		return false
	}
	target := parseExistingCode(f.ExistingCode)
	if len(target) == 0 {
		return false
	}

	file := findDiffFile(set, f.Path)

	// 1. Search head-side diff hunks (context + added lines only) in f.Path.
	if file != nil && file.Status != diff.StatusDeleted && !file.Binary {
		matches := findMatchesInDiffFile(file, target)
		if span, status := pickClosestMatch(matches, f.StartLine); status == matchResolved {
			setResolvedSpan(f, span)
			return true
		} else if status == matchAmbiguous {
			return false
		}
	}

	// 2. Check removed lines in f.Path BEFORE full-head search so a deleted
	// snippet in a diff hunk snaps to an adjacent surviving head line (or
	// degrades to Inline=false for deletion-only hunks) instead of jumping to
	// an unrelated identical line elsewhere in the file.
	if file != nil && !file.Binary {
		span, status := resolveRemovedInDiffFile(file, target, f.StartLine)
		switch status {
		case matchResolved:
			setResolvedSpan(f, span)
			return true
		case matchAmbiguous, matchDeletionOnly:
			return false
		}
	}

	// 3. Search full head file text in f.Path.
	var nonCommentableSpan *lineSpan
	if readHead != nil && f.Path != "" && (file == nil || (file.Status != diff.StatusDeleted && !file.Binary && file.ExcludedReason == "")) {
		if content, err := readHead(f.Path); err == nil {
			matches := findMatchesInHeadContent(content, target)
			if span, status := pickClosestMatch(matches, f.StartLine); status == matchResolved {
				if file != nil && hasCommentableOverlap(file, span) {
					setResolvedSpan(f, span)
					return true
				}
				// Non-commentable full-head hit (outside diff hunks or in an
				// unedited file): give unique cross-file relocation a chance
				// first before keeping this off-diff location.
				s := span
				nonCommentableSpan = &s
			} else if status == matchAmbiguous && file != nil {
				return false
			}
		}
	}

	// 4. Relocate across other changed files only on a unique file match.
	if RelocateAcrossFiles(f, set, readHead) {
		return true
	}

	if nonCommentableSpan != nil {
		setResolvedSpan(f, *nonCommentableSpan)
		return true
	}
	return false
}

// RelocateAcrossFiles searches other changed files in set for f.ExistingCode
// on the head side (diff hunks and full head file when readHead is provided).
// It updates f.Path, f.StartLine, and f.EndLine only when every eligible file
// can be inspected without read failure, exactly one other changed file
// matches, and the match position inside that file is unambiguous.
func RelocateAcrossFiles(f *Finding, set *diff.Set, readHead HeadFileReader) bool {
	if f == nil || set == nil {
		return false
	}
	target := parseExistingCode(f.ExistingCode)
	if len(target) == 0 {
		return false
	}

	type fileMatch struct {
		path    string
		matches []lineSpan
	}

	var matched []fileMatch
	for _, df := range set.Files {
		if !eligibleRelocationFile(df, f.Path) {
			continue
		}
		if diffMatches := findMatchesInDiffFile(df, target); len(diffMatches) > 0 {
			matched = append(matched, fileMatch{path: df.Path, matches: diffMatches})
			if len(matched) > 1 {
				return false
			}
			continue
		}
		if readHead == nil {
			continue
		}
		content, err := readHead(df.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// Abort relocation when an eligible file cannot be read, since
			// partial coverage cannot prove cross-file uniqueness.
			return false
		}
		if headMatches := findMatchesInHeadContent(content, target); len(headMatches) > 0 {
			matched = append(matched, fileMatch{path: df.Path, matches: headMatches})
			if len(matched) > 1 {
				return false
			}
		}
	}
	if len(matched) != 1 {
		return false
	}
	span, status := pickClosestMatch(matched[0].matches, f.StartLine)
	if status != matchResolved {
		return false
	}
	applyRelocation(f, matched[0].path, span)
	return true
}

func eligibleRelocationFile(df *diff.File, currentPath string) bool {
	return df != nil &&
		df.Path != "" &&
		df.Path != currentPath &&
		df.Status != diff.StatusDeleted &&
		!df.Binary &&
		df.ExcludedReason == ""
}

func setResolvedSpan(f *Finding, span lineSpan) {
	if f.rawStartLine == 0 && f.StartLine > 0 && span.start != f.StartLine {
		f.rawStartLine = f.StartLine
	}
	f.StartLine = span.start
	f.EndLine = span.end
}

func applyRelocation(f *Finding, newPath string, span lineSpan) {
	oldPath := f.Path
	oldDefaultID := Fingerprint(f.Kind, oldPath, f.Title)
	f.Path = newPath
	f.StartLine = span.start
	f.EndLine = span.end
	f.rawStartLine = 0
	if f.ID == "" || f.ID == oldDefaultID {
		f.ID = Fingerprint(f.Kind, newPath, f.Title)
	}
}

func hasCommentableOverlap(file *diff.File, span lineSpan) bool {
	if file == nil {
		return false
	}
	for _, h := range file.Hunks {
		if h == nil {
			continue
		}
		if _, _, count := commentableRange(h, span.start, span.end); count > 0 {
			return true
		}
	}
	return false
}

func findDiffFile(set *diff.Set, path string) *diff.File {
	if set == nil || path == "" {
		return nil
	}
	for _, df := range set.Files {
		if df != nil && df.Path == path {
			return df
		}
	}
	return nil
}

func parseExistingCode(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	if start >= end {
		return nil
	}
	return lines[start:end]
}

func stripNumberedDiffLines(target []string) ([]string, bool) {
	nonBlank := 0
	matched := 0
	for _, line := range target {
		if strings.TrimSpace(line) == "" {
			continue
		}
		nonBlank++
		if numberedDiffPrefixRe.MatchString(line) {
			matched++
		}
	}
	if nonBlank == 0 || matched != nonBlank {
		return nil, false
	}
	out := make([]string, len(target))
	hasContent := false
	for i, line := range target {
		if strings.TrimSpace(line) == "" {
			continue
		}
		loc := numberedDiffPrefixRe.FindStringIndex(line)
		if loc != nil {
			out[i] = line[loc[1]:]
		} else {
			out[i] = line
		}
		if strings.TrimSpace(out[i]) != "" {
			hasContent = true
		}
	}
	if !hasContent {
		return nil, false
	}
	return out, true
}

func findMatchesInDiffFile(file *diff.File, target []string) []lineSpan {
	if file == nil || file.Status == diff.StatusDeleted || file.Binary || len(target) == 0 {
		return nil
	}
	hunks := make([][]numberedLine, 0, len(file.Hunks))
	for _, h := range file.Hunks {
		if h == nil {
			continue
		}
		lines := make([]numberedLine, 0, len(h.Lines))
		for _, l := range h.Lines {
			if (l.Kind == diff.LineContext || l.Kind == diff.LineAdded) && l.HeadLine >= 1 {
				lines = append(lines, numberedLine{num: l.HeadLine, text: l.Text})
			}
		}
		if len(lines) > 0 {
			hunks = append(hunks, lines)
		}
	}
	if len(hunks) == 0 {
		return nil
	}
	return findMatchesAcrossSequences(hunks, target, true)
}

func findMatchesInHeadContent(content string, target []string) []lineSpan {
	if content == "" || len(target) == 0 {
		return nil
	}
	norm := strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	norm = strings.TrimSuffix(norm, "\n")
	rawLines := strings.Split(norm, "\n")
	seq := make([]numberedLine, len(rawLines))
	for i, text := range rawLines {
		seq[i] = numberedLine{num: i + 1, text: text}
	}
	return findMatchesAcrossSequences([][]numberedLine{seq}, target, false)
}

func findMatchesAcrossSequences(seqs [][]numberedLine, target []string, allowNumberedDiff bool) []lineSpan {
	type tier struct {
		lines     []string
		mode      matchMode
		skipBlank bool
	}
	tiers := []tier{
		{lines: target, mode: matchExactTrimmed, skipBlank: false},
		{lines: target, mode: matchExactTrimmed, skipBlank: true},
		{lines: target, mode: matchNormSpace, skipBlank: false},
		{lines: target, mode: matchNormSpace, skipBlank: true},
	}
	if allowNumberedDiff {
		if stripped, ok := stripNumberedDiffLines(target); ok {
			tiers = append(tiers,
				tier{lines: stripped, mode: matchExactTrimmed, skipBlank: false},
				tier{lines: stripped, mode: matchExactTrimmed, skipBlank: true},
				tier{lines: stripped, mode: matchNormSpace, skipBlank: false},
				tier{lines: stripped, mode: matchNormSpace, skipBlank: true},
			)
		}
	}
	for _, t := range tiers {
		var all []lineSpan
		for _, seq := range seqs {
			all = append(all, findConsecutiveMatches(seq, t.lines, t.mode, t.skipBlank)...)
		}
		if len(all) > 0 {
			return dedupeSpans(all)
		}
	}
	return nil
}

func findConsecutiveMatches(haystack []numberedLine, target []string, mode matchMode, skipBlank bool) []lineSpan {
	want := target
	cand := haystack
	if skipBlank {
		want = make([]string, 0, len(target))
		for _, line := range target {
			if strings.TrimSpace(line) != "" {
				want = append(want, line)
			}
		}
		cand = make([]numberedLine, 0, len(haystack))
		for _, line := range haystack {
			if strings.TrimSpace(line.text) != "" {
				cand = append(cand, line)
			}
		}
	}
	if len(want) == 0 || len(cand) < len(want) {
		return nil
	}
	var out []lineSpan
	limit := len(cand) - len(want)
	for i := 0; i <= limit; i++ {
		matched := true
		for j := range want {
			if !linesEqual(cand[i+j].text, want[j], mode) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, lineSpan{
				start: cand[i].num,
				end:   cand[i+len(want)-1].num,
			})
		}
	}
	return out
}

func linesEqual(cand, want string, mode matchMode) bool {
	switch mode {
	case matchExactTrimmed:
		return strings.TrimSpace(cand) == strings.TrimSpace(want)
	case matchNormSpace:
		return NormalizeCode(cand) == NormalizeCode(want)
	default:
		return false
	}
}

func resolveRemovedInDiffFile(file *diff.File, target []string, hintLine int) (lineSpan, matchStatus) {
	if file == nil || len(target) == 0 {
		return lineSpan{}, matchNotFound
	}
	var snapped []lineSpan
	matchedDeletionOnly := false
	for _, h := range file.Hunks {
		if h == nil || len(h.Lines) == 0 {
			continue
		}
		var runs [][]numberedLine
		var cur []numberedLine
		for idx, l := range h.Lines {
			if l.Kind == diff.LineRemoved {
				// Use hunk-local index (idx+1), never l.BaseLine.
				cur = append(cur, numberedLine{num: idx + 1, text: l.Text})
			} else if len(cur) > 0 {
				runs = append(runs, cur)
				cur = nil
			}
		}
		if len(cur) > 0 {
			runs = append(runs, cur)
		}
		if len(runs) == 0 {
			continue
		}
		matches := findMatchesAcrossSequences(runs, target, false)
		if len(matches) == 0 {
			continue
		}
		for _, m := range matches {
			startIdx := m.start - 1
			endIdx := m.end - 1
			if headLine := adjacentSurvivingHeadLine(h, startIdx, endIdx); headLine > 0 {
				snapped = append(snapped, lineSpan{start: headLine, end: headLine})
			} else {
				matchedDeletionOnly = true
			}
		}
	}
	snapped = dedupeSpans(snapped)
	if len(snapped) > 0 {
		return pickClosestMatch(snapped, hintLine)
	}
	if matchedDeletionOnly {
		return lineSpan{}, matchDeletionOnly
	}
	return lineSpan{}, matchNotFound
}

func adjacentSurvivingHeadLine(h *diff.Hunk, startIdx, endIdx int) int {
	if h == nil {
		return 0
	}
	for i := endIdx + 1; i < len(h.Lines); i++ {
		l := h.Lines[i]
		if (l.Kind == diff.LineContext || l.Kind == diff.LineAdded) && l.HeadLine >= 1 {
			return l.HeadLine
		}
	}
	for i := startIdx - 1; i >= 0; i-- {
		l := h.Lines[i]
		if (l.Kind == diff.LineContext || l.Kind == diff.LineAdded) && l.HeadLine >= 1 {
			return l.HeadLine
		}
	}
	return 0
}

func dedupeSpans(spans []lineSpan) []lineSpan {
	if len(spans) <= 1 {
		return spans
	}
	seen := make(map[lineSpan]bool, len(spans))
	out := make([]lineSpan, 0, len(spans))
	for _, s := range spans {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func pickClosestMatch(matches []lineSpan, hintLine int) (lineSpan, matchStatus) {
	switch len(matches) {
	case 0:
		return lineSpan{}, matchNotFound
	case 1:
		return matches[0], matchResolved
	}
	if hintLine <= 0 {
		return lineSpan{}, matchAmbiguous
	}
	best := matches[0]
	bestDist := absInt(best.start - hintLine)
	ties := 1
	for _, m := range matches[1:] {
		d := absInt(m.start - hintLine)
		if d < bestDist {
			best = m
			bestDist = d
			ties = 1
		} else if d == bestDist {
			ties++
		}
	}
	if ties > 1 {
		return lineSpan{}, matchAmbiguous
	}
	return best, matchResolved
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
