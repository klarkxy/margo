package plan

import (
	"path"
	"regexp"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

const (
	maxEvidenceFileBytes = 256 << 10
	maxEvidenceBytes     = 4 << 20
	maxEvidenceFiles     = 256
	maxEvidenceNames     = 512
	maxEvidenceFanout    = 8
)

type changeSide uint8

const (
	addedSide changeSide = 1 << iota
	removedSide
)

type nameOccurrence struct {
	index int
	side  changeSide
}

type fileProfile struct {
	ext         string
	commentOnly bool
	allowNames  bool
	configHint  string
	rawBytes    int
}

var changedName = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]{3,63}\b`)

func rawDiffBytes(f *diff.File) int {
	if f == nil {
		return 0
	}
	total := len(f.Path) + len(f.OldPath) + 32
	for _, h := range f.Hunks {
		total += 24
		for _, l := range h.Lines {
			total += len(l.Text) + 8
		}
	}
	return total
}

func profileFile(f *diff.File) fileProfile {
	clean := path.Clean(strings.ReplaceAll(f.Path, "\\", "/"))
	ext := strings.ToLower(path.Ext(path.Base(clean)))
	info := fileProfile{
		ext:      ext,
		rawBytes: rawDiffBytes(f),
	}
	summary, allowNames := changeSummary(f)
	info.allowNames = allowNames
	if summary == commentOnlySummary {
		info.commentOnly = true
	} else if summary != "" {
		info.configHint = summary
	}
	return info
}

func isJSTSExt(ext string) bool {
	switch ext {
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

func isSchemaExt(ext string) bool {
	switch ext {
	case ".proto", ".graphql", ".gql", ".sql", ".thrift", ".fbs":
		return true
	}
	return false
}

func usefulSymbol(name string) bool {
	switch strings.ToLower(name) {
	case "func", "function", "class", "interface", "struct", "return", "switch", "case", "else", "catch", "while",
		"type", "const", "import", "export", "public", "private", "static", "self", "this", "super", "null", "none",
		"true", "false", "string", "object", "list", "array", "optional", "error", "context", "diff", "template",
		"request", "response", "result", "value", "name", "data", "args", "init", "main", "test", "apply", "groups",
		"candidates", "content", "builder", "writestring", "containsfunc", "contains", "mustcompile", "sort", "nil",
		"bool", "byte", "rune", "uint", "int64", "int32", "uint64", "uint32", "float64", "float32", "from", "with",
		"default", "break", "continue", "defer", "range", "select", "package", "async", "await", "yield", "throw",
		"finally", "extends", "implements", "override", "virtual", "final", "abstract", "protected", "internal",
		"readonly", "mut", "impl", "trait", "enum", "match", "where", "union":
		return false
	}
	return true
}

type lexState struct {
	inBlock    bool
	tripleChar byte
	inBacktick bool
}

func supportsBacktickString(ext string) bool {
	return ext == ".go" || isJSTSExt(ext)
}

func supportsTripleQuote(ext string) bool {
	switch ext {
	case ".py", ".pyi", ".java", ".kt", ".kts", ".scala", ".swift", ".cs":
		return true
	}
	return false
}

func supportsSlashComments(ext string) bool {
	return commentPrefix(ext) == "//" || ext == ".proto" || ext == ".thrift" || ext == ".fbs"
}

func supportsHashComments(ext string) bool {
	return commentPrefix(ext) == "#" || ext == ".graphql" || ext == ".gql"
}

func stripCommentsAndStrings(line, ext string, st *lexState) string {
	slashComments := supportsSlashComments(ext)
	hashComments := supportsHashComments(ext)
	sqlComments := ext == ".sql"
	backtickStrings := supportsBacktickString(ext)
	tripleQuotes := supportsTripleQuote(ext)

	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if st.inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				break
			}
			st.inBlock = false
			i += end + 2
			b.WriteByte(' ')
			continue
		}
		if st.tripleChar != 0 {
			delim := string([]byte{st.tripleChar, st.tripleChar, st.tripleChar})
			end := strings.Index(line[i:], delim)
			if end < 0 {
				break
			}
			st.tripleChar = 0
			i += end + 3
			b.WriteByte(' ')
			continue
		}
		if st.inBacktick {
			end := strings.IndexByte(line[i:], '`')
			if end < 0 {
				break
			}
			st.inBacktick = false
			i += end + 1
			b.WriteByte(' ')
			continue
		}

		ch := line[i]
		if slashComments && ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				st.inBlock = true
				i += 2
				b.WriteByte(' ')
				continue
			}
		}
		if sqlComments && ch == '-' && i+1 < len(line) && line[i+1] == '-' {
			break
		}
		if sqlComments && ch == '/' && i+1 < len(line) && line[i+1] == '*' {
			st.inBlock = true
			i += 2
			b.WriteByte(' ')
			continue
		}
		if hashComments && ch == '#' {
			break
		}
		if tripleQuotes && (ch == '"' || ch == '\'') && i+2 < len(line) && line[i+1] == ch && line[i+2] == ch {
			st.tripleChar = ch
			i += 3
			b.WriteByte(' ')
			continue
		}
		if backtickStrings && ch == '`' {
			st.inBacktick = true
			i++
			b.WriteByte(' ')
			continue
		}
		if ch == '"' || ch == '\'' {
			if ch == '\'' && ext == ".rs" {
				// Avoid consuming Rust lifetime annotations like 'a as char literals.
				closeIdx := -1
				for j := i + 1; j < len(line) && j <= i+4; j++ {
					if line[j] == '\\' {
						j++
						continue
					}
					if line[j] == '\'' {
						closeIdx = j
						break
					}
				}
				if closeIdx < 0 {
					b.WriteByte(' ')
					i++
					continue
				}
				b.WriteByte(' ')
				i = closeIdx + 1
				continue
			}
			quote := ch
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == quote {
					i++
					break
				}
				i++
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func changedNames(f *diff.File, ext string) map[string]changeSide {
	names := make(map[string]changeSide)
	for _, h := range f.Hunks {
		var baseState, headState lexState
		for _, line := range h.Lines {
			if len(line.Text) > 4096 {
				continue
			}
			if line.Kind == diff.LineContext {
				_ = stripCommentsAndStrings(line.Text, ext, &baseState)
				_ = stripCommentsAndStrings(line.Text, ext, &headState)
				continue
			}
			side := addedSide
			st := &headState
			if line.Kind == diff.LineRemoved {
				side = removedSide
				st = &baseState
			}
			code := strings.TrimSpace(stripCommentsAndStrings(line.Text, ext, st))
			if code == "" {
				continue
			}
			for _, span := range changedName.FindAllStringIndex(code, -1) {
				name := code[span[0]:span[1]]
				if !usefulSymbol(name) {
					continue
				}
				tail := strings.TrimLeft(code[span[1]:], " \t")
				if !strings.ContainsAny(name, "_ABCDEFGHIJKLMNOPQRSTUVWXYZ") && !strings.HasPrefix(tail, "(") {
					continue
				}
				if len(names) < maxEvidenceNames || names[name] != 0 {
					names[name] |= side
				}
			}
		}
	}
	return names
}

func buildPostings(files []*diff.File, profiles []fileProfile) map[string][]nameOccurrence {
	if len(files) > maxEvidenceFiles {
		return nil
	}
	postings := make(map[string][]nameOccurrence)
	remaining := maxEvidenceBytes
	for idx, f := range files {
		if f.Binary || f.Status == diff.StatusDeleted || !profiles[idx].allowNames {
			continue
		}
		if profiles[idx].rawBytes > maxEvidenceFileBytes {
			continue
		}
		remaining -= profiles[idx].rawBytes
		if remaining < 0 {
			return nil
		}
		names := changedNames(f, profiles[idx].ext)
		for name, side := range names {
			if len(postings[name]) <= maxEvidenceFanout {
				postings[name] = append(postings[name], nameOccurrence{index: idx, side: side})
			}
		}
	}
	return postings
}
