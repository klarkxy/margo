package tools

import (
	"context"
	"encoding/json"
	"fmt"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/diff"
)

const (
	maxReadDiffPaths      = 16
	readDiffHintMaxListed = 10
	sensitiveDiffReason   = "sensitive path"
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
	available      []string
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

func hasDiffNUL(f *diff.File) bool {
	for _, h := range f.Hunks {
		if h == nil {
			continue
		}
		for _, l := range h.Lines {
			if strings.ContainsRune(l.Text, 0) {
				return true
			}
		}
	}
	return false
}

func (env Env) buildDiffIndex() diffIndex {
	idx := diffIndex{
		denied:         make(map[string]bool),
		byPath:         make(map[string][]*diff.File),
		byOldPath:      make(map[string][]*diff.File),
		excludedByPath: make(map[string]string),
		excludedOld:    make(map[string]string),
	}
	if env.Diff == nil {
		return idx
	}

	// First pass: mark every sensitive/denied file (both old and new paths).
	for _, f := range env.Diff.Files {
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
	for _, f := range env.Diff.Files {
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
		if reason == "" && hasDiffNUL(f) {
			reason = "binary"
		}
		if reason != "" {
			if idx.excludedByPath[newPath] == "" {
				idx.excludedByPath[newPath] = reason
			}
			if oldPath != "" && idx.excludedOld[oldPath] == "" {
				idx.excludedOld[oldPath] = reason
			}
			continue
		}
		idx.byPath[newPath] = append(idx.byPath[newPath], f)
		if oldPath != "" {
			idx.byOldPath[oldPath] = append(idx.byOldPath[oldPath], f)
		}
	}

	if len(idx.byPath) > 0 {
		idx.available = make([]string, 0, len(idx.byPath))
		for p := range idx.byPath {
			idx.available = append(idx.available, p)
		}
		sort.Strings(idx.available)
	}
	return idx
}

func (env Env) prepareReadDiff(ctx context.Context, raw json.RawMessage) ([]resolvedDiffItem, diffIndex, error) {
	if err := ctx.Err(); err != nil {
		return nil, diffIndex{}, err
	}
	if err := env.Snapshot.Err(); err != nil {
		return nil, diffIndex{}, err
	}
	var a readDiffArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, diffIndex{}, fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	if len(a.Paths) == 0 {
		return nil, diffIndex{}, fmt.Errorf("paths must have at least 1 item")
	}
	if len(a.Paths) > maxReadDiffPaths {
		return nil, diffIndex{}, fmt.Errorf("paths must have at most %d items", maxReadDiffPaths)
	}
	env = env.withSensitivePaths()
	reqs := make([]validatedReadDiffPath, len(a.Paths))
	for i, rawPath := range a.Paths {
		rel, pathNote, err := env.cleanPath(rawPath)
		if err != nil {
			return nil, diffIndex{}, err
		}
		reqs[i] = validatedReadDiffPath{rel: rel, pathNote: pathNote}
	}

	idx := env.buildDiffIndex()
	for _, req := range reqs {
		if idx.denied[sensitivePathKey(req.rel)] {
			return nil, diffIndex{}, policyErrorf("access to %s is denied", req.rel)
		}
	}

	resolved := make([]resolvedDiffItem, len(reqs))
	for i, req := range reqs {
		if err := ctx.Err(); err != nil {
			return nil, diffIndex{}, err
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
		return nil, diffIndex{}, err
	}
	return resolved, idx, nil
}

func renderDiffFiles(files []*diff.File) string {
	if len(files) == 1 {
		return diff.NumberedFile(files[0], nil)
	}
	parts := make([]string, 0, len(files))
	for _, f := range files {
		parts = append(parts, diff.NumberedFile(f, nil))
	}
	return strings.Join(parts, "\n")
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

func (env Env) readDiff(ctx context.Context, raw json.RawMessage) (string, error) {
	items, idx, err := env.prepareReadDiff(ctx, raw)
	if err != nil {
		return "", err
	}
	var sections []string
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
			sections = append(sections, sec)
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
		sec := renderDiffFiles(fresh)
		if item.req.pathNote != "" {
			sec = item.req.pathNote + "\n" + sec
		}
		sections = append(sections, sec)
	}
	if len(missing) > 0 {
		sec := notesText(missingNotes) + formatReadDiffNotFound(missing, idx.available)
		sections = append(sections, sec)
	}
	return capReadDiffOutput(strings.Join(sections, "\n"), env.cap()), nil
}

type readDiffBlock struct {
	OK        bool    `json:"ok"`
	Path      string  `json:"path"`
	OldPath   string  `json:"old_path,omitempty"`
	Status    string  `json:"status,omitempty"`
	Added     int     `json:"added,omitempty"`
	Deleted   int     `json:"deleted,omitempty"`
	Text      *string `json:"text,omitempty"`
	Truncated bool    `json:"truncated"`
	Clipped   bool    `json:"text_clipped,omitempty"`
	Error     string  `json:"error,omitempty"`
	Reason    string  `json:"reason,omitempty"`
}

type readDiffPage struct {
	Items          []readDiffBlock `json:"items"`
	Truncated      bool            `json:"truncated"`
	AvailablePaths []string        `json:"available_paths,omitempty"`
	AvailableMore  int             `json:"available_more,omitempty"`
	Hint           string          `json:"hint,omitempty"`
}

func (env Env) readDiffJSON(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	items, idx, err := env.prepareReadDiff(ctx, raw)
	if err != nil {
		return nil, err
	}
	page := readDiffPage{Items: make([]readDiffBlock, len(items))}
	texts := make([]string, len(items))
	anyMissing := false
	okCount := 0
	for i, item := range items {
		b := &page.Items[i]
		b.Path = item.req.rel
		if item.missing {
			b.Error = "not_found"
			anyMissing = true
			continue
		}
		if item.excluded != "" {
			b.Error = "excluded"
			b.Reason = item.excluded
			continue
		}
		primary := item.files[0]
		added, deleted := 0, 0
		for _, f := range item.files {
			added += f.Added
			deleted += f.Deleted
		}
		b.OK = true
		b.Path = primary.Path
		b.OldPath = primary.OldPath
		b.Status = string(primary.Status)
		b.Added = added
		b.Deleted = deleted
		b.Text = new(string)
		texts[i] = renderDiffFiles(item.files)
		okCount++
	}
	if anyMissing {
		if len(idx.available) > 0 {
			listed := idx.available
			if len(listed) > readDiffHintMaxListed {
				page.AvailableMore = len(listed) - readDiffHintMaxListed
				listed = listed[:readDiffHintMaxListed]
			}
			page.AvailablePaths = listed
			page.Hint = "Use one of available_paths, or read_file for files outside the reviewed diff."
		} else {
			page.Hint = "This review has no available file diffs. Use read_file to inspect files directly."
		}
	}

	limit := env.cap()
	envelope, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	if len(envelope) > limit {
		if len(page.AvailablePaths) > 0 || page.AvailableMore > 0 || page.Hint != "" {
			page.AvailablePaths = nil
			page.AvailableMore = 0
			page.Hint = ""
			page.Truncated = true
			envelope, err = json.Marshal(page)
			if err != nil {
				return nil, err
			}
		}
		if len(envelope) > limit {
			return nil, agent.ErrReadBudget
		}
	}

	remaining := limit - len(envelope)
	okLeft := okCount
	for i := range page.Items {
		if !page.Items[i].OK {
			continue
		}
		b := &page.Items[i]
		before, _ := json.Marshal(b)
		share := remaining / okLeft
		fillDiffBlock(ctx, b, texts[i], share)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		after, _ := json.Marshal(b)
		remaining -= len(after) - len(before)
		okLeft--
		page.Truncated = page.Truncated || b.Truncated
	}

	data, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, agent.ErrReadBudget
	}
	return data, nil
}

func jsonStringBodyLen(s string) int {
	encoded, _ := json.Marshal(s)
	return len(encoded) - 2
}

func fillDiffBlock(ctx context.Context, b *readDiffBlock, fullText string, budget int) {
	if fullText == "" {
		*b.Text = ""
		return
	}
	if jsonStringBodyLen(fullText) <= budget {
		*b.Text = fullText
		return
	}
	var out strings.Builder
	used := 0
	shown := 0
	for line := range strings.Lines(fullText) {
		if ctx.Err() != nil {
			return
		}
		cost := jsonStringBodyLen(line)
		if used+cost <= budget {
			out.WriteString(line)
			used += cost
			shown++
			continue
		}
		if shown > 0 {
			b.Truncated = true
			break
		}
		b.Truncated = true
		b.Clipped = true
		// Adding ,"text_clipped":true costs 21 bytes while flipping truncated saves 1 byte.
		clipRoom := budget - 21
		if clipRoom > 0 {
			lo, hi := 0, min(len(line), clipRoom)
			best := ""
			for lo <= hi {
				mid := (lo + hi) / 2
				prefix := line[:trimIncompleteUTF8(line, mid)]
				if jsonStringBodyLen(prefix) <= clipRoom {
					best = prefix
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			out.WriteString(best)
		}
		break
	}
	*b.Text = out.String()
}
