package finding

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	SeverityHigh Severity = "high"
	SeverityLow  Severity = "low"
)

type Ref struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Note      string `json:"note"`
}

type Finding struct {
	ID        string   `json:"id"`
	Kind      Kind     `json:"kind"`
	Severity  Severity `json:"severity"`
	Path      string   `json:"path"`
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`
	Title     string   `json:"title"`
	Scenario  string   `json:"scenario"`
	Evidence  []Ref    `json:"evidence"`
	Example   string   `json:"example,omitempty"`
	Fix       string   `json:"fix,omitempty"`
	Status    string   `json:"status"`
	Inline    bool     `json:"inline"`
}

type Candidate struct {
	ID        string   `json:"id"`
	Kind      Kind     `json:"kind"`
	Severity  Severity `json:"severity"`
	Path      string   `json:"path"`
	StartLine int      `json:"start_line"`
	EndLine   int      `json:"end_line"`
	Title     string   `json:"title"`
	Scenario  string   `json:"scenario"`
	Evidence  []Ref    `json:"evidence"`
	Example   string   `json:"example"`
	Fix       string   `json:"fix"`
	Group     int      `json:"-"`
}

type Verdict struct {
	ID       string   `json:"id"`
	Verdict  string   `json:"verdict"`
	Severity Severity `json:"severity,omitempty"`
	Reason   string   `json:"reason"`
}

func NormalizeTitle(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func Fingerprint(kind Kind, path, title string) string {
	sum := sha1.Sum([]byte(string(kind) + "\x00" + path + "\x00" + NormalizeTitle(title)))
	return hex.EncodeToString(sum[:])[:12]
}

func CandidateToFinding(c Candidate) Finding {
	sev := c.Severity
	if c.Kind == KindInvestigate {
		sev = SeverityLow
	}
	return Finding{
		ID:        Fingerprint(c.Kind, c.Path, c.Title),
		Kind:      c.Kind,
		Severity:  sev,
		Path:      c.Path,
		StartLine: c.StartLine,
		EndLine:   c.EndLine,
		Title:     c.Title,
		Scenario:  c.Scenario,
		Evidence:  append([]Ref(nil), c.Evidence...),
		Example:   c.Example,
		Fix:       c.Fix,
		Status:    "open",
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

func Dedupe(in []Finding) []Finding {
	out := make([]Finding, 0, len(in))
	for _, f := range in {
		merged := false
		for i := range out {
			if out[i].Kind == f.Kind && out[i].Path == f.Path && overlaps(out[i].StartLine, out[i].EndLine, f.StartLine, f.EndLine) {
				if f.Severity == SeverityHigh {
					out[i].Severity = SeverityHigh
				}
				out[i].StartLine = min(out[i].StartLine, f.StartLine)
				out[i].EndLine = max(out[i].EndLine, f.EndLine)
				out[i].Evidence = unionEvidence(out[i].Evidence, f.Evidence)
				out[i].Inline = out[i].Inline || f.Inline
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, f)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Severity != out[j].Severity {
			return out[i].Severity == SeverityHigh
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].StartLine < out[j].StartLine
	})
	return out
}

func unionEvidence(a, b []Ref) []Ref {
	seen := map[string]bool{}
	var out []Ref
	for _, r := range append(append([]Ref(nil), a...), b...) {
		key := fmt.Sprintf("%s:%d:%d:%s", r.Path, r.StartLine, r.EndLine, r.Note)
		if !seen[key] {
			seen[key] = true
			out = append(out, r)
		}
	}
	return out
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

func DecodeVerdicts(raw json.RawMessage) ([]Verdict, error) {
	var payload struct {
		Verdicts []Verdict `json:"verdicts"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload.Verdicts, nil
}
