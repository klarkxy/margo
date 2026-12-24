package tools

import (
	"context"
	"encoding/json"
	"fmt"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/diff"
)

const (
	maxReadDiffPaths      = 16
	readDiffHintMaxListed = 10
	sensitiveDiffReason   = "sensitive path"
	diffCtxCheckInterval  = 256
)

type readDiffArgs struct {
	Paths []string `json:"paths"`
}

type validatedReadDiffPath struct {
	rel      string
	pathNote string
}

type resolvedDiffItem struct {
	req      validatedReadDiffPath
	files    []*diff.File
	excluded string
	missing  bool
}

type diffIndex struct {
	denied         map[string]bool
	byPath         map[string][]*diff.File
	byOldPath      map[string][]*diff.File
	excludedByPath map[string]string
	excludedOld    map[string]string

	availOnce sync.Once
	available []string
}

func (idx *diffIndex) availablePaths() []string {
	idx.availOnce.Do(func() {
		if len(idx.byPath) == 0 {
			return
		}
		avail := make([]string, 0, len(idx.byPath))
		for p := range idx.byPath {
			avail = append(avail, p)
		}
		sort.Strings(avail)
		idx.available = avail
	})
	return idx.available
}

type diffIndexCache struct {
	diff      *diff.Set
	sensitive []string
	mu        sync.Mutex
	idx       *diffIndex
}

func (env Env) withDiffCache() Env {
	if env.diffCache != nil && env.diffCache.diff == env.Diff && slices.Equal(env.diffCache.sensitive, env.SensitivePaths) {
		return env
	}
	env.diffCache = &diffIndexCache{
		diff:      env.Diff,
		sensitive: slices.Clone(env.SensitivePaths),
	}
	return env
}

func (env Env) getDiffIndex(ctx context.Context) (*diffIndex, error) {
	if c := env.diffCache; c != nil && c.diff == env.Diff && slices.Equal(c.sensitive, env.SensitivePaths) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.idx != nil {
			return c.idx, nil
		}
		idx, err := env.buildDiffIndex(ctx)
		if err != nil {
			return nil, err
		}
		c.idx = idx
		return idx, nil
	}
	return env.buildDiffIndex(ctx)
}

func readDiffSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["paths"],"properties":{"paths":{"type":"array","minItems":1,"maxItems":16,"items":{"type":"string"}}}}`)
}

func normalizeDiffPath(raw string) (string, bool) {
	if raw == "" || strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\r\n") {
		return "", false
	}
	slashed := strings.ReplaceAll(raw, "\\", "/")
	if filepath.IsAbs(raw) || pathpkg.IsAbs(slashed) || (len(slashed) > 1 && slashed[1] == ':') || strings.HasPrefix(slashed, "//") {
		return "", false
	}
	clean := pathpkg.Clean(slashed)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func diffExclusionReason(f *diff.File) string {
	if f.ExcludedReason != "" {
		return string(f.ExcludedReason)
	}
	if f.Binary {
		return "binary"
	}
	if f.Generated {
		return "generated"
	}
	if f.Lockfile {
		return "lockfile"
	}
	return ""
}

func sanitizeDiffText(s string) string {
	if strings.IndexByte(s, 0) < 0 {
		return s
	}
	return strings.ReplaceAll(s, "\x00", `\x00`)
}

func (env Env) buildDiffIndex(ctx context.Context) (*diffIndex, error) {
	idx := &diffIndex{
		denied:         make(map[string]bool),
		byPath:         make(map[string][]*diff.File),
		byOldPath:      make(map[string][]*diff.File),
		excludedByPath: make(map[string]string),
		excludedOld:    make(map[string]string),
	}
	if env.Diff == nil {
		return idx, nil
	}

	// First pass: mark every sensitive/denied file (checking both old and new paths).
	for i, f := range env.Diff.Files {
		if i%diffCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if f == nil {
			continue
		}
		newPath, newOK := normalizeDiffPath(f.Path)
		oldPath, oldOK := "", true
		if f.OldPath != "" {
			oldPath, oldOK = normalizeDiffPath(f.OldPath)
		}
		denied := f.ExcludedReason == sensitiveDiffReason ||
			!newOK || env.deniedPath(newPath) ||
			(f.OldPath != "" && (!oldOK || env.deniedPath(oldPath)))
		if denied {
			if newOK {
				idx.denied[sensitivePathKey(newPath)] = true
			}
			if f.OldPath != "" && oldOK {
				idx.denied[sensitivePathKey(oldPath)] = true
			}
		}
	}

	// Second pass: index non-denied files into reviewable vs excluded buckets.
	for i, f := range env.Diff.Files {
		if i%diffCtxCheckInterval == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if f == nil {
			continue
		}
		newPath, newOK := normalizeDiffPath(f.Path)
		oldPath, oldOK := "", true
		if f.OldPath != "" {
			oldPath, oldOK = normalizeDiffPath(f.OldPath)
		}
		if !newOK || !oldOK || idx.denied[sensitivePathKey(newPath)] || (oldPath != "" && idx.denied[sensitivePathKey(oldPath)]) {
			continue
		}
		reason := diffExclusionReason(f)
		if reason != "" {
			if idx.excludedByPath[newPath] == "" {
				idx.excludedByPath[newPath] = reason
			}
			if f.Status == diff.StatusRenamed && oldPath != "" && idx.excludedOld[oldPath] == "" {
				idx.excludedOld[oldPath] = reason
			}
			continue
		}
		idx.byPath[newPath] = append(idx.byPath[newPath], f)
		if f.Status == diff.StatusRenamed && oldPath != "" {
			idx.byOldPath[oldPath] = append(idx.byOldPath[oldPath], f)
		}
	}
	return idx, nil
}

func (env Env) prepareReadDiff(ctx context.Context, raw json.RawMessage) ([]resolvedDiffItem, *diffIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := env.Snapshot.Err(); err != nil {
		return nil, nil, err
	}
	var a readDiffArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, nil, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if len(a.Paths) == 0 {
		return nil, nil, fmt.Errorf("paths must have at least 1 item")
	}
	if len(a.Paths) > maxReadDiffPaths {
		return nil, nil, fmt.Errorf("paths must have at most %d items", maxReadDiffPaths)
	}
	env = env.withSensitivePaths()
	reqs := make([]validatedReadDiffPath, len(a.Paths))
	for i, rawPath := range a.Paths {
		rel, pathNote, err := env.cleanPath(rawPath)
		if err != nil {
			return nil, nil, err
		}
		reqs[i] = validatedReadDiffPath{rel: rel, pathNote: pathNote}
	}

	idx, err := env.getDiffIndex(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, req := range reqs {
		if idx.denied[sensitivePathKey(req.rel)] {
			return nil, nil, policyErrorf("access to %s is denied", req.rel)
		}
	}

	resolved := make([]resolvedDiffItem, len(reqs))
	for i, req := range reqs {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		item := resolvedDiffItem{req: req}
		switch {
		case len(idx.byPath[req.rel]) > 0:
			item.files = idx.byPath[req.rel]
		case idx.excludedByPath[req.rel] != "":
			item.excluded = idx.excludedByPath[req.rel]
		case len(idx.byOldPath[req.rel]) > 0:
			item.files = idx.byOldPath[req.rel]
		case idx.excludedOld[req.rel] != "":
			item.excluded = idx.excludedOld[req.rel]
		default:
			item.missing = true
		}
		resolved[i] = item
	}
	if err := env.Snapshot.Err(); err != nil {
		return nil, nil, err
	}
	return resolved, idx, nil
}

// eachDiffLine streams numbered diff lines matching diff.NumberedFile without
// pre-rendering all files into memory. When maxLineBody > 0, each hunk line's
// text is pre-capped to at most maxLineBody bytes before formatting to bound
// peak allocations on huge single-line hunks.
func eachDiffLine(ctx context.Context, files []*diff.File, maxLineBody int, yield func(line string, bodyClipped bool) bool) error {
	for fi, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fi > 0 {
			if !yield("\n", false) {
				return nil
			}
		}
		header := fmt.Sprintf("=== %s (%s, +%d -%d) ===\n", f.Path, f.DisplayStatus(), f.Added, f.Deleted)
		if !yield(header, false) {
			return nil
		}
		if f.Status == diff.StatusDeleted {
			if !yield("(file deleted; read the old version with read_base_file)\n", false) {
				return nil
			}
			continue
		}
		for _, h := range f.Hunks {
			if err := ctx.Err(); err != nil {
				return err
			}
			if h == nil {
				continue
			}
			var hunkHdr string
			if h.HeadCount == 0 {
				hunkHdr = fmt.Sprintf("@@ head after %d (deletion only) @@\n", h.HeadStart)
			} else {
				hunkHdr = fmt.Sprintf("@@ head %d-%d @@\n", h.HeadStart, h.HeadStart+h.HeadCount-1)
			}
			if !yield(hunkHdr, false) {
				return nil
			}
			for li, l := range h.Lines {
				if li%diffCtxCheckInterval == 0 {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				raw := l.Text
				clipped := false
				if maxLineBody > 0 && len(raw) > maxLineBody {
					raw = raw[:trimIncompleteUTF8(raw, maxLineBody)]
					clipped = true
				}
				text := sanitizeDiffText(raw)
				var formatted string
				switch l.Kind {
				case diff.LineContext:
					formatted = fmt.Sprintf("%5d   %s\n", l.HeadLine, text)
				case diff.LineAdded:
					formatted = fmt.Sprintf("%5d + %s\n", l.HeadLine, text)
				case diff.LineRemoved:
					formatted = fmt.Sprintf("      - %s  [base %d]\n", text, l.BaseLine)
				default:
					continue
				}
				if !yield(formatted, clipped) {
					return nil
				}
			}
		}
	}
	return nil
}

// measureDiffSection computes the rendered byte size of a diff section up to
// limit without allocating the formatted diff text.
func measureDiffSection(ctx context.Context, files []*diff.File, pathNote string, limit int) (int, error) {
	size := 0
	if pathNote != "" {
		size += len(pathNote) + 1
	}
	for fi, f := range files {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if fi > 0 {
			size++
		}
		size += len("=== ") + len(f.Path) + len(" (") + len(f.DisplayStatus()) + len(", +") + digitCount(f.Added) + len(" -") + digitCount(f.Deleted) + len(") ===\n")
		if size >= limit {
			return limit, nil
		}
		if f.Status == diff.StatusDeleted {
			size += len("(file deleted; read the old version with read_base_file)\n")
			if size >= limit {
				return limit, nil
			}
			continue
		}
		for _, h := range f.Hunks {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			if h == nil {
				continue
			}
			if h.HeadCount == 0 {
				size += len("@@ head after ") + digitCount(h.HeadStart) + len(" (deletion only) @@\n")
			} else {
				size += len("@@ head ") + digitCount(h.HeadStart) + 1 + digitCount(h.HeadStart+h.HeadCount-1) + len(" @@\n")
			}
			if size >= limit {
				return limit, nil
			}
			for li, l := range h.Lines {
				if li%diffCtxCheckInterval == 0 {
					if err := ctx.Err(); err != nil {
						return 0, err
					}
				}
				textLen := len(l.Text)
				if nuls := strings.Count(l.Text, "\x00"); nuls > 0 {
					textLen += nuls * 3 // "\x00" (1 byte) -> `\x00` (4 bytes)
				}
				switch l.Kind {
				case diff.LineContext, diff.LineAdded:
					size += max(5, digitCount(l.HeadLine)) + 3 + textLen + 1
				case diff.LineRemoved:
					size += 8 + textLen + len("  [base ") + digitCount(l.BaseLine) + len("]\n")
				}
				if size >= limit {
					return limit, nil
				}
			}
		}
	}
	return size, nil
}

func digitCount(n int) int {
	return len(strconv.Itoa(n))
}

func diffTruncNote(path string) string {
	return fmt.Sprintf("[diff truncated for %s; request fewer paths or use read_file / read_base_file]\n", path)
}

func renderDiffSectionBounded(ctx context.Context, files []*diff.File, pathNote, label string, budget int, complete bool) (string, error) {
	if budget <= 0 {
		return "", nil
	}
	var out strings.Builder
	if complete {
		if pathNote != "" {
			out.WriteString(pathNote)
			out.WriteByte('\n')
		}
		err := eachDiffLine(ctx, files, 0, func(line string, _ bool) bool {
			out.WriteString(line)
			return true
		})
		if err != nil {
			return "", err
		}
		return out.String(), nil
	}

	note := diffTruncNote(label)
	const fallbackNote = "[output truncated]\n"
	if len(note) > budget {
		note = fallbackNote
	}
	if len(note) >= budget {
		return note[:budget], nil
	}
	bodyBudget := budget - len(note)
	if pathNote != "" {
		if len(pathNote)+1 <= bodyBudget {
			out.WriteString(pathNote)
			out.WriteByte('\n')
		} else {
			end := trimIncompleteUTF8(pathNote, bodyBudget)
			out.WriteString(pathNote[:end])
			out.WriteString(note)
			return out.String(), nil
		}
	}
	truncated := false
	err := eachDiffLine(ctx, files, bodyBudget+4, func(line string, bodyClipped bool) bool {
		rem := bodyBudget - out.Len()
		if !bodyClipped && len(line) <= rem {
			out.WriteString(line)
			return true
		}
		truncated = true
		if out.Len() == 0 && rem > 0 {
			end := trimIncompleteUTF8(line, rem)
			if end > 0 {
				out.WriteString(line[:end])
				if !strings.HasSuffix(out.String(), "\n") && out.Len()+1 <= bodyBudget {
					out.WriteByte('\n')
				}
			}
		}
		return false
	})
	if err != nil {
		return "", err
	}
	if truncated {
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			if out.Len()+1+len(note) <= budget {
				out.WriteByte('\n')
			} else {
				trimmed := out.String()
				end := trimIncompleteUTF8(trimmed, max(0, budget-len(note)-1))
				out.Reset()
				out.WriteString(trimmed[:end])
				out.WriteByte('\n')
			}
		}
		out.WriteString(note)
	}
	return out.String(), nil
}

func formatReadDiffNotFound(missing, available []string) string {
	var b strings.Builder
	b.WriteString("Diff not found for: ")
	b.WriteString(strings.Join(missing, ", "))
	b.WriteByte('\n')
	if len(available) == 0 {
		b.WriteString("This review has no available file diffs. Use read_file to inspect files directly.\n")
		return b.String()
	}
	listed := available
	if len(listed) > readDiffHintMaxListed {
		listed = listed[:readDiffHintMaxListed]
	}
	b.WriteString("Diffs exist for: ")
	b.WriteString(strings.Join(listed, ", "))
	if rest := len(available) - len(listed); rest > 0 {
		fmt.Fprintf(&b, " (and %d more)", rest)
	}
	b.WriteString("\nUse one of those paths, or use read_file for files outside the reviewed diff.\n")
	return b.String()
}

func capReadDiffOutput(text string, limit int) string {
	if limit <= 0 {
		limit = 20000
	}
	if len(text) <= limit {
		return text
	}
	const truncSuffix = "\n[output truncated]\n"
	if limit <= len(truncSuffix) {
		return truncSuffix[:limit]
	}
	room := limit - len(truncSuffix)
	if cut, ok := cutLines(text, room); ok && cut != "" {
		return strings.TrimSuffix(cut, "\n") + truncSuffix
	}
	return fitBudget(text, limit)
}

type nativeDiffSection struct {
	text     string
	files    []*diff.File
	pathNote string
	label    string
	isDiff   bool
}

func (env Env) readDiff(ctx context.Context, raw json.RawMessage) (string, error) {
	items, idx, err := env.prepareReadDiff(ctx, raw)
	if err != nil {
		return "", err
	}
	var sections []nativeDiffSection
	var missing []string
	var missingNotes []string
	seenFiles := make(map[*diff.File]bool)
	seenExcluded := make(map[string]bool)
	seenMissing := make(map[string]bool)
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if item.missing {
			if item.req.pathNote != "" {
				missingNotes = append(missingNotes, item.req.pathNote)
			}
			if !seenMissing[item.req.rel] {
				seenMissing[item.req.rel] = true
				missing = append(missing, item.req.rel)
			}
			continue
		}
		if item.excluded != "" {
			if seenExcluded[item.req.rel] {
				continue
			}
			seenExcluded[item.req.rel] = true
			sec := fmt.Sprintf("=== %s (excluded: %s) ===\nDiff omitted because this file is excluded (%s).\n", item.req.rel, item.excluded, item.excluded)
			if item.req.pathNote != "" {
				sec = item.req.pathNote + "\n" + sec
			}
			sections = append(sections, nativeDiffSection{text: sec})
			continue
		}
		var fresh []*diff.File
		for _, f := range item.files {
			if !seenFiles[f] {
				seenFiles[f] = true
				fresh = append(fresh, f)
			}
		}
		if len(fresh) == 0 {
			continue
		}
		sections = append(sections, nativeDiffSection{
			files:    fresh,
			pathNote: item.req.pathNote,
			label:    fresh[0].Path,
			isDiff:   true,
		})
	}
	if len(missing) > 0 {
		sec := notesText(missingNotes) + formatReadDiffNotFound(missing, idx.availablePaths())
		sections = append(sections, nativeDiffSection{text: sec})
	}

	limit := env.cap()
	separators := max(0, len(sections)-1)
	fixedBytes := separators
	var diffIndices []int
	for i, s := range sections {
		if s.isDiff {
			diffIndices = append(diffIndices, i)
		} else {
			fixedBytes += len(s.text)
		}
	}

	if len(diffIndices) > 0 {
		diffBudget := max(0, limit-fixedBytes)
		sizes := make([]int, len(diffIndices))
		for k, secIdx := range diffIndices {
			s := sections[secIdx]
			sz, err := measureDiffSection(ctx, s.files, s.pathNote, diffBudget+1)
			if err != nil {
				return "", err
			}
			sizes[k] = sz
		}
		budgets := waterFillBudgets(sizes, diffBudget)
		for k, secIdx := range diffIndices {
			s := sections[secIdx]
			rendered, err := renderDiffSectionBounded(ctx, s.files, s.pathNote, s.label, budgets[k], sizes[k] <= budgets[k])
			if err != nil {
				return "", err
			}
			sections[secIdx].text = rendered
		}
	}

	parts := make([]string, 0, len(sections))
	for _, s := range sections {
		if s.text != "" {
			parts = append(parts, s.text)
		}
	}
	return capReadDiffOutput(strings.Join(parts, "\n"), limit), nil
}
