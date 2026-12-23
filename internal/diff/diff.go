package diff

import (
	"bytes"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type Status string

const (
	StatusAdded    Status = "added"
	StatusDeleted  Status = "deleted"
	StatusModified Status = "modified"
	StatusRenamed  Status = "renamed"
	StatusCopied   Status = "copied"
)

type LineKind byte

const (
	LineContext LineKind = ' '
	LineAdded   LineKind = '+'
	LineRemoved LineKind = '-'
)

type Line struct {
	Kind     LineKind
	Text     string
	HeadLine int
	BaseLine int
	NoEOL    bool
}

type Hunk struct {
	BaseStart int
	BaseCount int
	HeadStart int
	HeadCount int
	Section   string
	Lines     []Line
}

type ExclusionReason string

const (
	ExclusionSizeLimit   ExclusionReason = "size limit"
	ExclusionAgentFailed ExclusionReason = "agent failed"
	ExclusionGroupLimit  ExclusionReason = "group limit"
	ExclusionTimedOut    ExclusionReason = "timed out"
	ExclusionGenerated   ExclusionReason = "generated"
)

func (r ExclusionReason) BlocksApproval() bool {
	return r == ExclusionSizeLimit || r == ExclusionAgentFailed || r == ExclusionGroupLimit || r == ExclusionTimedOut
}

type File struct {
	Path           string
	OldPath        string
	Status         Status
	Added          int
	Deleted        int
	Binary         bool
	Generated      bool
	Lockfile       bool
	ExcludedReason ExclusionReason
	Hunks          []*Hunk
}

type Set struct {
	Files []*File
}

var hunkHeader = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@(.*)$`)

func Parse(data []byte) (*Set, error) {
	s := &Set{}
	rawLines := bytes.Split(data, []byte{'\n'})
	lines := make([]string, 0, len(rawLines))
	for _, raw := range rawLines {
		lines = append(lines, string(raw))
	}
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for i := 0; i < len(lines); {
		if !strings.HasPrefix(lines[i], "diff --git ") {
			i++
			continue
		}
		start := i
		i++
		for i < len(lines) && !strings.HasPrefix(lines[i], "diff --git ") {
			i++
		}
		f, err := parseFile(lines[start:i])
		if err != nil {
			return nil, fmt.Errorf("parse diff section starting at line %d: %w", start+1, err)
		}
		if f != nil {
			if n := len(s.Files); n > 0 && canMergeTypeChange(s.Files[n-1], f) {
				mergeTypeChange(s.Files[n-1], f)
			} else {
				s.Files = append(s.Files, f)
			}
		}
	}
	return s, nil
}

func canMergeTypeChange(prev, curr *File) bool {
	return prev.Status == StatusDeleted &&
		curr.Status == StatusAdded &&
		!prev.Binary &&
		!curr.Binary &&
		prev.Path != "" &&
		prev.Path == curr.Path &&
		prev.OldPath == "" &&
		curr.OldPath == ""
}

func mergeTypeChange(dst, added *File) {
	dst.Status = StatusModified
	dst.Added += added.Added
	dst.Deleted += added.Deleted
	dst.Hunks = append(dst.Hunks, added.Hunks...)
}

func parseFile(lines []string) (*File, error) {
	f := &File{Status: StatusModified}
	fileHeader, crlf := strings.CutSuffix(lines[0], "\r")
	oldPath, newPath := parseDiffGitPaths(fileHeader)
	var remainingBase, remainingHead int
	var h *Hunk
	for _, raw := range lines[1:] {
		line := strings.TrimSuffix(raw, "\r")
		if strings.HasPrefix(line, "@@ ") {
			if m := hunkHeader.FindStringSubmatch(line); m != nil {
				h = &Hunk{
					BaseStart: atoiDefault(m[1], 0),
					BaseCount: atoiDefault(m[2], 1),
					HeadStart: atoiDefault(m[3], 0),
					HeadCount: atoiDefault(m[4], 1),
					Section:   m[5],
				}
				f.Hunks = append(f.Hunks, h)
				remainingBase, remainingHead = h.BaseCount, h.HeadCount
				continue
			}
		}
		if h != nil && line == `\ No newline at end of file` {
			if len(h.Lines) > 0 {
				h.Lines[len(h.Lines)-1].NoEOL = true
			}
			continue
		}
		if h != nil {
			if remainingBase == 0 && remainingHead == 0 {
				continue
			}
			if crlf {
				raw = line
			}
			if raw == "" {
				raw = " "
			}
			kind := LineKind(raw[0])
			switch kind {
			case LineContext:
				if remainingBase <= 0 || remainingHead <= 0 {
					return nil, fmt.Errorf("context line exceeds hunk counts: %q", raw)
				}
				remainingBase--
				remainingHead--
			case LineAdded:
				if remainingHead <= 0 {
					return nil, fmt.Errorf("added line exceeds hunk head count: %q", raw)
				}
				remainingHead--
				f.Added++
			case LineRemoved:
				if remainingBase <= 0 {
					return nil, fmt.Errorf("removed line exceeds hunk base count: %q", raw)
				}
				remainingBase--
				f.Deleted++
			default:
				return nil, fmt.Errorf("invalid hunk line: %q", raw)
			}
			h.Lines = append(h.Lines, Line{Kind: kind, Text: raw[1:]})
			continue
		}
		if strings.HasPrefix(line, "old mode ") || strings.HasPrefix(line, "new mode ") || strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "similarity index ") || strings.HasPrefix(line, "dissimilarity index ") {
			continue
		}
		if strings.HasPrefix(line, "new file mode ") {
			f.Status = StatusAdded
			continue
		}
		if strings.HasPrefix(line, "deleted file mode ") {
			f.Status = StatusDeleted
			continue
		}
		if strings.HasPrefix(line, "rename from ") {
			f.OldPath = decodeGitPath(strings.TrimPrefix(line, "rename from "))
			f.Status = StatusRenamed
			continue
		}
		if strings.HasPrefix(line, "rename to ") {
			f.Path = decodeGitPath(strings.TrimPrefix(line, "rename to "))
			f.Status = StatusRenamed
			continue
		}
		if strings.HasPrefix(line, "copy from ") {
			f.OldPath = decodeGitPath(strings.TrimPrefix(line, "copy from "))
			f.Status = StatusCopied
			continue
		}
		if strings.HasPrefix(line, "copy to ") {
			f.Path = decodeGitPath(strings.TrimPrefix(line, "copy to "))
			f.Status = StatusCopied
			continue
		}
		if strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch") {
			f.Binary = true
			continue
		}
		if strings.HasPrefix(line, "--- ") {
			p := parseFileHeaderPath(strings.TrimPrefix(line, "--- "))
			if p == "/dev/null" {
				if f.Status == StatusModified {
					f.Status = StatusAdded
				}
			} else {
				oldPath = strings.TrimPrefix(p, "a/")
			}
			continue
		}
		if strings.HasPrefix(line, "+++ ") {
			p := parseFileHeaderPath(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				if f.Status == StatusModified {
					f.Status = StatusDeleted
				}
			} else {
				newPath = strings.TrimPrefix(p, "b/")
			}
			continue
		}
	}
	if remainingBase != 0 || remainingHead != 0 {
		return nil, fmt.Errorf("truncated hunk: %d base lines and %d head lines missing", remainingBase, remainingHead)
	}
	assignLineNumbers(f)
	if f.Path == "" {
		if f.Status == StatusDeleted {
			f.Path = oldPath
		} else {
			f.Path = newPath
		}
	}
	if f.OldPath == "" && (f.Status == StatusRenamed || f.Status == StatusCopied) {
		f.OldPath = oldPath
	}
	if f.Status == "" {
		f.Status = StatusModified
	}
	return f, nil
}

func parseDiffGitPaths(line string) (string, string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	var oldPath, newPath string
	if quoted, ok := gitQuotedPrefix(rest); ok {
		oldPath, newPath = quoted, strings.TrimPrefix(rest[len(quoted):], " ")
	} else if old, new, ok := strings.Cut(rest, ` "b/`); ok {
		oldPath, newPath = old, `"b/`+new
	} else if mid := len(rest) / 2; strings.HasPrefix(rest, "a/") && mid >= 2 && strings.HasPrefix(rest[mid:], " b/") && rest[2:mid] == rest[mid+3:] {
		// Same-path headers can contain " b/" within the path itself.
		oldPath, newPath = rest[:mid], rest[mid+1:]
	} else if old, new, ok := strings.Cut(rest, " b/"); ok {
		oldPath, newPath = old, "b/"+new
	}
	return strings.TrimPrefix(decodeGitPath(oldPath), "a/"), strings.TrimPrefix(decodeGitPath(newPath), "b/")
}

func parseFileHeaderPath(path string) string {
	if quoted, ok := gitQuotedPrefix(path); ok {
		return decodeGitPath(quoted)
	}
	path, _, _ = strings.Cut(path, "\t")
	return path
}

func gitQuotedPrefix(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' {
		return "", false
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return s[:i+1], true
		}
	}
	return "", false
}

// decodeGitPath decodes Git's C-style quoted pathnames at the byte level so
// octal-escaped or raw non-UTF-8 filename bytes are preserved intact.
func decodeGitPath(p string) string {
	if len(p) < 2 || p[0] != '"' || p[len(p)-1] != '"' {
		return p
	}
	raw := p[1 : len(p)-1]
	buf := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || i+1 >= len(raw) {
			buf = append(buf, raw[i])
			continue
		}
		i++
		switch raw[i] {
		case 'a':
			buf = append(buf, '\a')
		case 'b':
			buf = append(buf, '\b')
		case 'f':
			buf = append(buf, '\f')
		case 'n':
			buf = append(buf, '\n')
		case 'r':
			buf = append(buf, '\r')
		case 't':
			buf = append(buf, '\t')
		case 'v':
			buf = append(buf, '\v')
		case '\\', '"':
			buf = append(buf, raw[i])
		default:
			if raw[i] >= '0' && raw[i] <= '3' && i+2 < len(raw) &&
				raw[i+1] >= '0' && raw[i+1] <= '7' &&
				raw[i+2] >= '0' && raw[i+2] <= '7' {
				val := (raw[i]-'0')<<6 | (raw[i+1]-'0')<<3 | (raw[i+2] - '0')
				buf = append(buf, val)
				i += 2
				continue
			}
			buf = append(buf, '\\', raw[i])
		}
	}
	return string(buf)
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

func assignLineNumbers(f *File) {
	for _, h := range f.Hunks {
		base, head := h.BaseStart, h.HeadStart
		for i := range h.Lines {
			l := &h.Lines[i]
			switch l.Kind {
			case LineContext:
				l.BaseLine = base
				l.HeadLine = head
				base++
				head++
			case LineAdded:
				l.HeadLine = head
				head++
			case LineRemoved:
				l.BaseLine = base
				base++
			}
		}
	}
}

func (s *Set) Sort() {
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Path < s.Files[j].Path })
}

func (s *Set) Reviewed() []*File {
	var out []*File
	for _, f := range s.Files {
		if f.ExcludedReason == "" {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (s *Set) Excluded() []*File {
	var out []*File
	for _, f := range s.Files {
		if f.ExcludedReason != "" {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func (f *File) ChangedLines() int { return f.Added + f.Deleted }

func (f *File) DisplayStatus() string {
	switch f.Status {
	case StatusRenamed:
		return "renamed from " + f.OldPath
	case StatusCopied:
		return "copied from " + f.OldPath
	default:
		return string(f.Status)
	}
}

func IsBinaryData(data []byte) bool {
	if len(data) > 8192 {
		data = data[:8192]
	}
	return bytes.IndexByte(data, 0) >= 0
}

func NewAddedFile(path string, data []byte) *File {
	f := &File{Path: path, Status: StatusAdded}
	if IsBinaryData(data) {
		f.Binary = true
		return f
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return f
	}
	h := &Hunk{BaseStart: 0, BaseCount: 0, HeadStart: 1}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		h.Lines = append(h.Lines, Line{Kind: LineAdded, Text: strings.TrimSuffix(line, "\r"), HeadLine: i + 1})
		f.Added++
	}
	h.HeadCount = len(lines)
	f.Hunks = append(f.Hunks, h)
	return f
}

func NumberedFile(f *File, hunkIndexes []int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== %s (%s, +%d -%d) ===\n", f.Path, f.DisplayStatus(), f.Added, f.Deleted)
	if f.Status == StatusDeleted {
		b.WriteString("(file deleted; read the old version with read_base_file)\n")
		return b.String()
	}
	writeHunks := func(idx int) {
		h := f.Hunks[idx]
		if h.HeadCount == 0 {
			fmt.Fprintf(&b, "@@ head after %d (deletion only) @@\n", h.HeadStart)
		} else {
			end := h.HeadStart + h.HeadCount - 1
			fmt.Fprintf(&b, "@@ head %d-%d @@\n", h.HeadStart, end)
		}
		for _, l := range h.Lines {
			switch l.Kind {
			case LineContext:
				fmt.Fprintf(&b, "%5d   %s\n", l.HeadLine, l.Text)
			case LineAdded:
				fmt.Fprintf(&b, "%5d + %s\n", l.HeadLine, l.Text)
			case LineRemoved:
				fmt.Fprintf(&b, "      - %s  [base %d]\n", l.Text, l.BaseLine)
			}
		}
	}
	if hunkIndexes == nil {
		for i := range f.Hunks {
			writeHunks(i)
		}
	} else {
		for _, i := range hunkIndexes {
			if i >= 0 && i < len(f.Hunks) {
				writeHunks(i)
			}
		}
	}
	return b.String()
}

func Numbered(files []*File) string {
	var b strings.Builder
	for _, f := range files {
		b.WriteString(NumberedFile(f, nil))
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func NumberedItems(items []ItemRef) string {
	var b strings.Builder
	for _, item := range items {
		b.WriteString(NumberedFile(item.File, item.Hunks))
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

type ItemRef struct {
	File  *File
	Hunks []int
}
