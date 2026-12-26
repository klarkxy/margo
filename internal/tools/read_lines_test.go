package tools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestSplitLinesPreservesCRLFSemantics(t *testing.T) {
	for _, head := range []string{"", "\n", "\r\n", "\r\r", "a\r\nb\n", "中文\r\n\r"} {
		for _, tail := range []string{"", "\n", "\r", "\r\n", "\nlast\r", "\r\r\n\r\n"} {
			text := head + tail
			var want []string
			if text != "" {
				want = strings.Split(strings.TrimSuffix(strings.ReplaceAll(text, "\r\n", "\n"), "\n"), "\n")
			}
			if got := splitLines(text); !slices.Equal(got, want) {
				t.Fatalf("splitLines(%q)=%q want %q", text, got, want)
			}
		}
	}
}

func TestSourceLinesShareOnlyMatchingTextAndStayBounded(t *testing.T) {
	c := newFileReadCache()
	head, base := strings.Repeat("head\r\n", 300), strings.Repeat("base\r\n", 300)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			old := i%2 == 0
			src, expected := head, "head"
			if old {
				src, expected = base, "base"
			}
			if lines := c.sourceLines("main.go", old, src); len(lines) != 300 || lines[299] != expected {
				t.Errorf("wrong revision: %v", old)
			}
		})
	}
	wg.Wait()
	first := c.sourceLines("main.go", false, head)
	second := c.sourceLines("main.go", false, head)
	if len(c.lineIndex) != 2 || &first[0] != &second[0] {
		t.Fatal("expected one reusable line index per side")
	}
	if c.sourceLines("main.go", false, base)[0] != "base" {
		t.Fatal("reused the lines of older content")
	}
	large := strings.Repeat("x\n", 20000)
	for i := range 20 {
		if got := c.sourceLines(fmt.Sprint(i), false, large); len(got) != 20000 {
			t.Fatal("lost lines at budget limit")
		}
	}
	if c.lineIndexBytes > maxLineIndexBytes || len(c.lineIndex) >= 22 {
		t.Fatalf("budget: %d bytes, %d entries", c.lineIndexBytes, len(c.lineIndex))
	}
}

func TestBaseReadBeyondEOFUsesBaseCoordinates(t *testing.T) {
	env := Env{}.WithReadCache()
	start, end := 420, 440
	args := rangeArgs{StartLine: &start, EndLine: &end}
	for _, tc := range []struct {
		base  bool
		lines int
		hint  bool
	}{{true, 76, true}, {true, 0, false}, {false, 76, false}} {
		_, err := env.buildPreparedRead("rates.go", strings.Repeat("row\n", tc.lines), "", args, tc.base, nil)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("(%d lines)", tc.lines)) || strings.Contains(err.Error(), "grep(base=true)") != tc.hint {
			t.Fatalf("base=%v lines=%d: unexpected range diagnostic: %v", tc.base, tc.lines, err)
		}
	}
}

func TestReadNumberWidthAndFinalPageBudget(t *testing.T) {
	lines := make([]string, 100001)
	for _, n := range []int{1, 10, 99999, 100000, 100001} {
		const src = "界"
		lines[n-1] = src
		var out strings.Builder
		writeLineNumber(&out, n)
		want := fmt.Sprintf("%5d  %s\n", n, src)
		if out.String()+src+"\n" != want || readLineBytes(n, src) != len(want) {
			t.Fatalf("incorrect numbering at %d", n)
		}
	}
	p := preparedRead{prefix: "src.go", lines: lines, lo: 99990, hi: 100001, atEOF: true, extra: []string{"from head"}, notes: []string{"note"}}
	full := p.renderSingle(4096)
	if len(full) != p.renderBudget(4096) || p.renderSingle(len(full)) != full || !strings.Contains(full, "\n100001  界\n(End of file") {
		t.Fatal("complete final page does not fit its measured budget")
	}
	partial := p.renderSingle(len(full) - 1)
	if len(partial) >= len(full) || !strings.Contains(partial, "Use start_line=") || strings.Contains(partial, "(End of file") {
		t.Fatalf("invalid continuation page: %q", partial)
	}
}

func BenchmarkRepeatedReadRange(b *testing.B) {
	for _, tc := range []struct {
		name  string
		lines int
		eol   string
	}{
		{"small", 180, "\n"},
		{"large", 30000, "\n"},
		{"large-crlf", 30000, "\r\n"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			fs := newSearchBackend()
			fs.head["large.go"] = strings.Repeat("return a.fee + b.fee"+tc.eol, tc.lines)
			env := Env{FS: fs}.WithReadCache()
			var args [8]json.RawMessage
			for i := range args {
				start := 1 + (tc.lines-81)*i/(len(args)-1)
				args[i] = json.RawMessage(fmt.Sprintf(`{"path":"large.go","start_line":%d,"end_line":%d}`, start, start+79))
			}
			for _, a := range args {
				data, err := env.readFile(b.Context(), a)
				if err != nil || strings.Count(data, "return a.fee") != 80 {
					b.Fatalf("range: %v, %v", data, err)
				}
			}
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, err := env.readFile(b.Context(), args[i%len(args)]); err != nil {
					b.Fatal(err)
				}
				i++
			}
		})
	}
}
