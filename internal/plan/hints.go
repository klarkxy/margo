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
	multilineDelimiter = regexp.MustCompile(`/\*|\*/|"""|\x27{3}|R"\(|r#"|<<[-~]?[A-Za-z_'"\x60]`)
	jsonKey            = regexp.MustCompile(`^\s*\{?\s*"([a-zA-Z_][a-zA-Z0-9_.-]{0,63})"\s*:`)
	yamlKey            = regexp.MustCompile(`^(\s*)(?:"([a-zA-Z_][a-zA-Z0-9_.-]{0,63})"|'([a-zA-Z_][a-zA-Z0-9_.-]{0,63})'|([a-zA-Z_][a-zA-Z0-9_.-]{0,63}))\s*:(.*)$`)
	yamlBlockScalar    = regexp.MustCompile(`^\s*[|>][+-]?[0-9]*(?:\s+#.*)?$`)
	pyMagicDirective   = regexp.MustCompile(`(?i)\b(?:coding|encoding)\s*[:=]|\btype\s*:|\b(?:pyright|mypy)\s*:|\bpyre-`)
	rbMagicDirective   = regexp.MustCompile(`(?i)\b(?:coding|encoding)\s*[:=]|\b(?:frozen_string_literal|shareable_constant_value|warn_indent|typed)\s*:`)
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
	case ".py", ".pyi":
		return pyMagicDirective.MatchString(text)
	case ".rb":
		return rbMagicDirective.MatchString(text)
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
	case ".rs":
		// Rust doc comments can carry executable doctests.
		return strings.HasPrefix(text, "///") || strings.HasPrefix(text, "//!")
	}
	return false
}

// IsCommentOnly reports whether a file's diff provably consists solely of
// ordinary single-line comments (excluding compiler, runtime, type-checker,
// and doctest directives, and requiring continuous context from line 1 so
// lines inside unseen multiline strings or block comments are never misclassified).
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

func leadingIndent(s string) int {
	n := 0
	for n < len(s) && (s[n] == ' ' || s[n] == '\t') {
		n++
	}
	return n
}

func matchYAMLKey(line string) (key string, indent int, isBlock bool, ok bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "-") {
		return "", 0, false, false
	}
	m := yamlKey.FindStringSubmatch(line)
	if m == nil {
		return "", 0, false, false
	}
	indent = len(m[1])
	for _, cand := range m[2:5] {
		if cand != "" {
			key = cand
			break
		}
	}
	if key == "" {
		return "", 0, false, false
	}
	return key, indent, yamlBlockScalar.MatchString(m[5]), true
}

func changeSummary(f *diff.File) (summary string, allowNames bool) {
	if f == nil || f.Binary || f.Status == diff.StatusDeleted || len(f.Hunks) == 0 {
		return "", false
	}
	ext := strings.ToLower(path.Ext(path.Base(strings.ReplaceAll(f.Path, "\\", "/"))))
	isJSON := ext == ".json"
	isYAML := ext == ".yaml" || ext == ".yml"
	prefix := commentPrefix(ext)
	schema := isSchemaExt(ext)
	if !isJSON && !isYAML && prefix == "" && !schema {
		return "", false
	}
	allowNames = prefix != "" || schema
	commentSafe := prefix != ""
	var keys []string
	comments, other := false, false

	// Continuity from line 1 guarantees no unseen multiline string or block
	// comment opened before a hunk.
	oldNext, newNext := 1, 1
	continuous := true
	for _, h := range f.Hunks {
		if max(1, h.BaseStart) != oldNext || max(1, h.HeadStart) != newNext {
			continuous = false
		}
		oldNext = max(1, h.BaseStart) + h.BaseCount
		newNext = max(1, h.HeadStart) + h.HeadCount

		baseBlockIndent, headBlockIndent := -1, -1
		for _, line := range h.Lines {
			if len(line.Text) > 4096 {
				return "", false
			}
			if commentSafe && (multilineDelimiter.MatchString(line.Text) || strings.Count(line.Text, "`")%2 != 0) {
				commentSafe = false
			}
			if isYAML {
				trimmed := strings.TrimSpace(line.Text)
				ind := leadingIndent(line.Text)
				updateBlock := func(blockIndent *int) bool {
					if *blockIndent >= 0 {
						if trimmed == "" || ind > *blockIndent {
							return true
						}
						*blockIndent = -1
					}
					return false
				}
				switch line.Kind {
				case diff.LineContext:
					inBase := updateBlock(&baseBlockIndent)
					inHead := updateBlock(&headBlockIndent)
					if !inBase || !inHead {
						if _, kInd, isBlk, ok := matchYAMLKey(line.Text); ok && isBlk {
							if !inBase {
								baseBlockIndent = kInd
							}
							if !inHead {
								headBlockIndent = kInd
							}
						}
					}
					continue
				case diff.LineRemoved:
					if updateBlock(&baseBlockIndent) {
						continue
					}
					if k, kInd, isBlk, ok := matchYAMLKey(line.Text); ok {
						if isBlk {
							baseBlockIndent = kInd
						}
						if len(keys) < maxConfigKeys && !slices.Contains(keys, k) {
							keys = append(keys, k)
						}
					}
					continue
				case diff.LineAdded:
					if updateBlock(&headBlockIndent) {
						continue
					}
					if k, kInd, isBlk, ok := matchYAMLKey(line.Text); ok {
						if isBlk {
							headBlockIndent = kInd
						}
						if len(keys) < maxConfigKeys && !slices.Contains(keys, k) {
							keys = append(keys, k)
						}
					}
					continue
				}
			}
			if line.Kind == diff.LineContext {
				continue
			}
			if isJSON {
				if m := jsonKey.FindStringSubmatch(line.Text); m != nil && len(keys) < maxConfigKeys && !slices.Contains(keys, m[1]) {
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
	if f.Status != diff.StatusRenamed && continuous && commentSafe && comments && !other {
		return commentOnlySummary, false
	}
	if len(keys) > 0 {
		return "Changed config keys: " + strings.Join(keys, ", "), false
	}
	return "", allowNames
}

func sanitizeHintPath(p string) string {
	var b strings.Builder
	b.Grow(len(p))
	for _, r := range p {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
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
		p := sanitizeHintPath(files[occ.index].Path)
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

	// Compute lightweight profiles without building full numbered diff strings
	// or affinity edges.
	profiles := make([]fileProfile, len(sorted))
	var migrations, configKeys, commentOnly, coordinated, shared []string
	for i, f := range sorted {
		info := profileFile(f, false)
		profiles[i] = info
		safePath := sanitizeHintPath(f.Path)
		if info.commentOnly {
			commentOnly = append(commentOnly, fmt.Sprintf("- [%s] %s", safePath, commentOnlySummary))
		} else if info.configHint != "" {
			configKeys = append(configKeys, fmt.Sprintf("- [%s] %s", safePath, info.configHint))
		}
	}

	postings, _ := buildPostings(sorted, profiles)
	for _, row := range sharedChanges(postings) {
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
