package diff

import (
	"bytes"
	"cmp"
	"fmt"
	"regexp"
	"slices"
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
	OldMode        string
	NewMode        string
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
	dst.NewMode = added.NewMode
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
		if mode, ok := strings.CutPrefix(line, "old mode "); ok {
			f.OldMode = mode
			continue
		}
		if mode, ok := strings.CutPrefix(line, "new mode "); ok {
			f.NewMode = mode
			continue
		}
		if strings.HasPrefix(line, "index ") || strings.HasPrefix(line, "similarity index ") || strings.HasPrefix(line, "dissimilarity index ") {
			continue
		}
		if mode, ok := strings.CutPrefix(line, "new file mode "); ok {
			f.NewMode = mode
			f.Status = StatusAdded
			continue
		}
		if mode, ok := strings.CutPrefix(line, "deleted file mode "); ok {
			f.OldMode = mode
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
	slices.SortFunc(s.Files, func(a, b *File) int { return cmp.Compare(a.Path, b.Path) })
}

func (s *Set) Reviewed() []*File {
	var out []*File
	for _, f := range s.Files {
		if f.ExcludedReason == "" {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b *File) int { return cmp.Compare(a.Path, b.Path) })
	return out
}

func (s *Set) Excluded() []*File {
	var out []*File
	for _, f := range s.Files {
		if f.ExcludedReason != "" {
			out = append(out, f)
		}
	}
	slices.SortFunc(out, func(a, b *File) int { return cmp.Compare(a.Path, b.Path) })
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
	h.Lines = make([]Line, 0, strings.Count(text, "\n")+1)
	for line := range strings.SplitSeq(text, "\n") {
		f.Added++
		h.Lines = append(h.Lines, Line{Kind: LineAdded, Text: strings.TrimSuffix(line, "\r"), HeadLine: f.Added})
	}
	h.HeadCount = len(h.Lines)
	f.Hunks = append(f.Hunks, h)
	return f
}

const deletedNote = "(file deleted; read the old version with read_base_file)\n"

func decimalBytes(n int) int {
	var buf [24]byte
	return len(strconv.AppendInt(buf[:0], int64(n), 10))
}

// NumberedHeaderSize includes the deletion notice for a deleted file.
func (f *File) NumberedHeaderSize() int {
	n := len("=== ") + len(f.Path) + len(" (") + len(f.DisplayStatus()) + len(", +") + decimalBytes(f.Added) + len(" -") + decimalBytes(f.Deleted) + len(") ===\n")
	if f.Status == StatusDeleted {
		n += len(deletedNote)
	}
	return n
}

func (h *Hunk) NumberedHeaderSize() int {
	if h.HeadCount == 0 {
		return len("@@ head after ") + decimalBytes(h.HeadStart) + len(" (deletion only) @@\n")
	}
	return len("@@ head ") + decimalBytes(h.HeadStart) + 1 + decimalBytes(h.HeadStart+h.HeadCount-1) + len(" @@\n")
}

func (l Line) NumberedSize() int {
	switch l.Kind {
	case LineContext, LineAdded:
		width := 5
		if l.HeadLine < 0 || l.HeadLine >= 100000 {
			width = max(width, decimalBytes(l.HeadLine))
		}
		return width + 3 + len(l.Text) + 1
	case LineRemoved:
		return len("      - ") + len(l.Text) + len("  [base ") + decimalBytes(l.BaseLine) + len("]\n")
	}
	return 0
}

// NumberedSize measures the exact output of NumberedFile(f, nil) without
// formatting or copying the contents of files that will be folded.
func (f *File) NumberedSize() int {
	return f.numberedSize(nil)
}

// NumberedOffsets returns the byte boundaries of the hunks in NumberedFile.
// The first offset is the header length, the last is the full file length.
func (f *File) NumberedOffsets() []int {
	n := len(f.Hunks)
	if f.Status == StatusDeleted {
		n = 0
	}
	offsets := make([]int, n+1)
	offsets[n] = f.numberedSize(offsets)
	return offsets
}

func (f *File) numberedSize(offsets []int) int {
	n := f.NumberedHeaderSize()
	if f.Status == StatusDeleted {
		return n
	}
	for i, h := range f.Hunks {
		if offsets != nil {
			offsets[i] = n
		}
		if h == nil {
			continue
		}
		n += h.NumberedHeaderSize()
		for _, l := range h.Lines {
			n += l.NumberedSize()
		}
	}
	return n
}

func NumberedFile(f *File, hunkIndexes []int) string {
	var b strings.Builder
	AppendNumberedFile(&b, f, hunkIndexes)
	return b.String()
}

// AppendNumberedFile writes all hunks (nil indexes) or just the selected
// hunks to a shared output buffer in the requested order.
func AppendNumberedFile(b *strings.Builder, f *File, hunkIndexes []int) {
	fmt.Fprintf(b, "=== %s (%s, +%d -%d) ===\n", f.Path, f.DisplayStatus(), f.Added, f.Deleted)
	if f.Status == StatusDeleted {
		b.WriteString(deletedNote)
		return
	}
	writeHunk := func(idx int) {
		h := f.Hunks[idx]
		if h == nil {
			return
		}
		if h.HeadCount == 0 {
			fmt.Fprintf(b, "@@ head after %d (deletion only) @@\n", h.HeadStart)
		} else {
			fmt.Fprintf(b, "@@ head %d-%d @@\n", h.HeadStart, h.HeadStart+h.HeadCount-1)
		}
		var buf [24]byte
		for _, l := range h.Lines {
			switch l.Kind {
			case LineContext, LineAdded:
				num := strconv.AppendInt(buf[:0], int64(l.HeadLine), 10)
				if len(num) < 5 {
					b.WriteString("     "[:5-len(num)])
				}
				b.Write(num)
				if l.Kind == LineAdded {
					b.WriteString(" + ")
				} else {
					b.WriteString("   ")
				}
				b.WriteString(l.Text)
				b.WriteByte('\n')
			case LineRemoved:
				b.WriteString("      - ")
				b.WriteString(l.Text)
				b.WriteString("  [base ")
				b.Write(strconv.AppendInt(buf[:0], int64(l.BaseLine), 10))
				b.WriteString("]\n")
			}
		}
	}
	if hunkIndexes == nil {
		for i := range f.Hunks {
			writeHunk(i)
		}
	} else {
		for _, i := range hunkIndexes {
			if i >= 0 && i < len(f.Hunks) {
				writeHunk(i)
			}
		}
	}
}

func Numbered(files []*File) string {
	var b strings.Builder
	for i, f := range files {
		if i != 0 {
			b.WriteByte('\n')
		}
		AppendNumberedFile(&b, f, nil)
	}
	return b.String()
}
