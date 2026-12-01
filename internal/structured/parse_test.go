package structured

import (
	"encoding/json"
	"strings"
	"testing"
)

var testSchema = json.RawMessage(`{"type":"object","required":["findings"],"properties":{"findings":{"type":"array","items":{"type":"object","required":["kind"],"properties":{"kind":{"enum":["bug","security"]}}}}}}`)

func parseOK(t *testing.T, text string) (json.RawMessage, bool) {
	t.Helper()
	raw, repaired, err := Parse(text, testSchema)
	if err != nil {
		t.Fatalf("Parse(%q): %v", text, err)
	}
	return raw, repaired
}

func TestParseValidObject(t *testing.T) {
	raw, repaired := parseOK(t, `{"findings":[]}`)
	if repaired || string(raw) != `{"findings":[]}` {
		t.Fatalf("raw=%s repaired=%v", raw, repaired)
	}
}

func TestParseFencedBlockWithProse(t *testing.T) {
	raw, repaired := parseOK(t, "here you go\n```json\n{\n  \"findings\": []\n}\n```\nthanks")
	if !repaired || !json.Valid(raw) {
		t.Fatalf("raw=%s repaired=%v", raw, repaired)
	}
}

func TestParseBareObjectWithProse(t *testing.T) {
	_, repaired := parseOK(t, `prefix {"findings": []} suffix`)
	if !repaired {
		t.Fatal("bare object was not marked repaired")
	}
}

func TestParseRepairsTrailingComma(t *testing.T) {
	_, repaired := parseOK(t, `{"findings": [],}`)
	if !repaired {
		t.Fatal("trailing comma was not repaired")
	}
}

func TestParseRepairsSingleQuotes(t *testing.T) {
	_, repaired := parseOK(t, `{'findings': []}`)
	if !repaired {
		t.Fatal("single quotes were not repaired")
	}
}

func TestParseGarbageErrors(t *testing.T) {
	if _, _, err := Parse("complete nonsense", testSchema); err == nil {
		t.Fatal("garbage unexpectedly parsed")
	}
}

func TestParseSchemaViolationErrors(t *testing.T) {
	for _, text := range []string{`{"findings":[{"kind":"investigate"}]}`, `{"findings":[{}]}`, `{}`} {
		if _, _, err := Parse(text, testSchema); err == nil {
			t.Fatalf("%s unexpectedly passed", text)
		}
	}
}

func TestParsePlainFence(t *testing.T) {
	if _, repaired := parseOK(t, "x\n```\n{\"findings\": []}\n```"); !repaired {
		t.Fatal("plain fence was not extracted")
	}
}

func TestExtractCandidateNoClosingBrace(t *testing.T) {
	if got := extractCandidate(`{"findings": []`); !strings.HasPrefix(got, `{"findings"`) {
		t.Fatalf("candidate %q", got)
	}
}
