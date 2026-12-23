package plan

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

const (
	// DefaultHintMaxBytes caps deterministic change hints to roughly <= 600 tokens.
	DefaultHintMaxBytes = 1800

	commentOnlySummary = "Comment-only change"
	hintsHeader        = "Automated change hints (verify in code):\n"
	maxEvidenceRows    = 24
	maxSharedNames     = 3
	maxConfigKeys      = 5
)

var (
	multilineDelimiter = regexp.MustCompile(`/\*|\*/|"""|\x27{3}`)
	jsonKey            = regexp.MustCompile(`^\s*\{?\s*"([a-zA-Z_][a-zA-Z0-9_]{0,63})"\s*:`)
	encodingDirective  = regexp.MustCompile(`(?i)\b(?:coding|encoding)\s*[:=]|\bfrozen_string_literal\s*:`)
	yamlKey            = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]{0,63})\s*:`)
)

func commentPrefix(ext string) string {
	switch ext {
	case ".go", ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts",
		".java", ".kt", ".kts", ".cs", ".php", ".rs", ".swift", ".scala",
		".c", ".cc", ".cpp", ".cxx", ".h", ".hh", ".hpp", ".hxx", ".mm":
		return "//"
	case ".py", ".pyi", ".rb":
		return "#"
	}
	return ""
}

func commentDirective(text, ext string) bool {
	if strings.HasPrefix(text, "#!") {
		return true
	}
	switch ext {
	case ".py", ".pyi", ".rb":
		return encodingDirective.MatchString(text)
	case ".go":
		body := strings.TrimSpace(strings.TrimPrefix(text, "//"))
		return strings.HasPrefix(text, "//go:") ||
			strings.HasPrefix(text, "//line ") ||
			strings.HasPrefix(text, "//export ") ||
			strings.HasPrefix(body, "#cgo") ||
			strings.HasPrefix(body, "+build")
	case ".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs":
		body := strings.TrimSpace(strings.TrimLeft(text, "/"))
		return strings.HasPrefix(body, "@ts-") ||
			(strings.HasPrefix(text, "///") && strings.HasPrefix(body, "<"))
	}
	return false
}

// IsCommentOnly reports whether a file's diff consists solely of ordinary
// single-line comments (excluding compiler, runtime, and type-checker directives).
func IsCommentOnly(f *diff.File) bool {
	if f == nil {
		return false
	}
	summary, _ := changeSummary(f)
	return summary == commentOnlySummary
}

func isItemCommentOnly(item Item) bool {
	if item.File == nil {
		return false
	}
	if item.Hunks == nil {
		return IsCommentOnly(item.File)
	}
	hunks := make([]*diff.Hunk, 0, len(item.Hunks))
	for _, idx := range item.Hunks {
		if idx >= 0 && idx < len(item.File.Hunks) {
			hunks = append(hunks, item.File.Hunks[idx])
		}
	}
	sub := *item.File
	sub.Hunks = hunks
	return IsCommentOnly(&sub)
}

func changeSummary(f *diff.File) (summary string, allowNames bool) {
	if f == nil || f.Binary || f.Status == diff.StatusDeleted || len(f.Hunks) == 0 {
		return "", false
	}
	ext := strings.ToLower(path.Ext(path.Base(strings.ReplaceAll(f.Path, "\\", "/"))))
	var key *regexp.Regexp
	switch ext {
	case ".json":
		key = jsonKey
	case ".yaml", ".yml":
		key = yamlKey
	}
	prefix := commentPrefix(ext)
	schema := isSchemaExt(ext)
	if key == nil && prefix == "" && !schema {
		return "", false
	}
	allowNames = prefix != "" || schema
	var keys []string
	comments, other := false, false
	for _, h := range f.Hunks {
		for _, line := range h.Lines {
			if len(line.Text) > 4096 {
				return "", false
			}
			if allowNames && (multilineDelimiter.MatchString(line.Text) || strings.Count(line.Text, "`")%2 != 0) {
				allowNames = false
			}
			if line.Kind == diff.LineContext {
				continue
			}
			if key != nil {
				if m := key.FindStringSubmatch(line.Text); m != nil && len(keys) < maxConfigKeys && !slices.Contains(keys, m[1]) {
					keys = append(keys, m[1])
				}
				continue
			}
			if prefix == "" {
				continue
			}
			text := strings.TrimSpace(line.Text)
			if text == "" {
				continue
			}
			if strings.HasPrefix(text, prefix) && !commentDirective(text, ext) {
				comments = true
			} else {
				other = true
			}
		}
	}
	if f.Status != diff.StatusRenamed && comments && !other && allowNames {
		return commentOnlySummary, false
	}
	if len(keys) > 0 {
		return "Changed config keys: " + strings.Join(keys, ", "), false
	}
	return "", allowNames
}

type sharedChange struct {
	pattern string
	files   []nameOccurrence
	names   []string
}

func sharedChanges(postings map[string][]nameOccurrence) []sharedChange {
	patterns := make(map[string]sharedChange)
	for name, occs := range postings {
		if len(occs) < 2 || len(occs) > maxEvidenceFanout {
			continue
		}
		if !slices.ContainsFunc(occs, func(f nameOccurrence) bool { return f.side != addedSide|removedSide }) {
			continue
		}
		key := changePattern(occs)
		row := patterns[key]
		row.pattern = key
		row.files = occs
		row.names = append(row.names, name)
		patterns[key] = row
	}
	rows := make([]sharedChange, 0, len(patterns))
	for _, row := range patterns {
		slices.Sort(row.names)
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(left, right sharedChange) int {
		if len(left.names) != len(right.names) {
			return len(right.names) - len(left.names)
		}
		if len(left.files) != len(right.files) {
			return len(left.files) - len(right.files)
		}
		return strings.Compare(left.pattern, right.pattern)
	})
	return rows[:min(len(rows), maxEvidenceRows)]
}

func changePattern(occs []nameOccurrence) string {
	var b strings.Builder
	for _, f := range occs {
		fmt.Fprintf(&b, " %c%d", " +-~"[f.side], f.index)
	}
	return b.String()
}

type hintCategory uint8

const (
	hintMigration hintCategory = iota
	hintCoordinated
	hintShared
)

func formatSharedRow(files []*diff.File, row sharedChange) (string, hintCategory) {
	var paths, added, removed []string
	for _, occ := range row.files {
		p := files[occ.index].Path
		paths = append(paths, p)
		switch occ.side {
		case addedSide:
			added = append(added, p)
		case removedSide:
			removed = append(removed, p)
		}
	}
	names := row.names[:min(len(row.names), maxSharedNames)]
	joined := strings.Join(names, ", ")
	switch {
	case len(removed) == 1 && len(added) == 1 && len(paths) == 2:
		return fmt.Sprintf("- [%s -> %s] Possible migration: %s", removed[0], added[0], joined), hintMigration
	case len(removed) == len(paths):
		return fmt.Sprintf("- [%s] Removed: %s", strings.Join(paths, ", "), joined), hintCoordinated
	case len(added) == len(paths):
		return fmt.Sprintf("- [%s] Added: %s", strings.Join(paths, ", "), joined), hintCoordinated
	default:
		return fmt.Sprintf("- [%s] Shared: %s", strings.Join(paths, ", "), joined), hintShared
	}
}

// ChangeHints deterministically emits a byte-capped summary of detected
// cross-file symbol migrations, changed JSON/YAML config keys, comment-only
// flags, and coordinated symbol changes. Returns "" when no hints apply.
func ChangeHints(files []*diff.File, maxBytes int) string {
	if len(files) == 0 || len(files) > maxEvidenceFiles {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = DefaultHintMaxBytes
	}
	sorted := append([]*diff.File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	analysis := analyzeFiles(sorted)
	var migrations, configKeys, commentOnly, coordinated, shared []string

	for i, f := range sorted {
		info := analysis.profiles[i]
		if info.commentOnly {
			commentOnly = append(commentOnly, fmt.Sprintf("- [%s] %s", f.Path, commentOnlySummary))
		} else if info.configHint != "" {
			configKeys = append(configKeys, fmt.Sprintf("- [%s] %s", f.Path, info.configHint))
		}
	}

	for _, row := range sharedChanges(analysis.postings) {
		line, cat := formatSharedRow(sorted, row)
		switch cat {
		case hintMigration:
			migrations = append(migrations, line)
		case hintCoordinated:
			coordinated = append(coordinated, line)
		default:
			shared = append(shared, line)
		}
	}

	ordered := make([]string, 0, len(migrations)+len(configKeys)+len(commentOnly)+len(coordinated)+len(shared))
	ordered = append(ordered, migrations...)
	ordered = append(ordered, configKeys...)
	ordered = append(ordered, commentOnly...)
	ordered = append(ordered, coordinated...)
	ordered = append(ordered, shared...)
	if len(ordered) == 0 {
		return ""
	}

	var kept []string
	used := len(hintsHeader)
	for _, line := range ordered {
		if len(kept) >= maxEvidenceRows {
			break
		}
		extra := len(line)
		if len(kept) > 0 {
			extra++ // newline separator
		}
		if used+extra > maxBytes {
			continue
		}
		kept = append(kept, line)
		used += extra
	}
	if len(kept) == 0 {
		return ""
	}
	return hintsHeader + strings.Join(kept, "\n")
}
