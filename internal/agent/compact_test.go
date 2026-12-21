package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCompactOutputText(t *testing.T) {
	s := "开头" + strings.Repeat("文", 100) + "结尾"
	if got := compactOutput(s, 15); got != "开头…结尾" {
		t.Fatalf("got %q", got)
	}
	for _, input := range []string{s, "{invalid", string([]byte{255, 254, 'a'}), `{"x":"中文"}`} {
		for budget := -1; budget <= len(input); budget++ {
			got := compactOutput(input, budget)
			if len(got) > max(0, budget) || !utf8.ValidString(got) {
				t.Fatalf("budget %d produced %q", budget, got)
			}
		}
	}
	if got := compactOutput(s, len(s)); got != s {
		t.Fatal("changed text that fits")
	}
}

func TestCompactOutputJSON(t *testing.T) {
	prefix := `{"z":9007199254740993,"a":1.00e+03,"url":"https://example.org/p","path":"src/a.go","id":"abc","body":"start`
	s := prefix + strings.Repeat("中", 500) + `end"}`
	got := compactOutput(s, 200)
	if len(got) > 200 || !json.Valid([]byte(got)) || !strings.HasPrefix(got, prefix) || !strings.HasSuffix(got, `end"}`) {
		t.Fatalf("lost ordered fields or string ends: %s", got)
	}
}

func TestCompactOutputShortFields(t *testing.T) {
	s := `{"body":"` + strings.Repeat("x", 300) + `","url":"https://example.org/path","id":"abc"}`
	got := compactOutput(s, 80)
	if len(got) > 80 || !strings.Contains(got, `"url":"https://example.org/path"`) {
		t.Fatalf("lost short URL: %s", got)
	}
}

func TestCompactOutputContainers(t *testing.T) {
	for _, tc := range []struct{ start, middle, end string }{
		{`["first",`, `123,`, `"last"]`},
		{`{"first":1,`, `"middle":123,`, `"last":2}`},
	} {
		s := tc.start + strings.Repeat(tc.middle, 100) + tc.end
		got := compactOutput(s, 80)
		if len(got) > 80 || !json.Valid([]byte(got)) || !strings.HasPrefix(got, tc.start) || !strings.HasSuffix(got, tc.end) {
			t.Fatalf("lost container ends: %s", got)
		}
	}
	s := `{"id":7,"data":` + strings.Repeat("[", 2000) + "0" + strings.Repeat("]", 2000) + "}"
	if got := compactOutput(s, 64); len(got) > 64 || !json.Valid([]byte(got)) || !strings.Contains(got, `"id":7`) {
		t.Fatalf("deep input produced %s", got)
	}
}
