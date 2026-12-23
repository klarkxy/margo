package structured

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractTopLevelJSON(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		want   string
		wantOK bool
	}{
		{
			name:   "plain object",
			input:  `{"path":"a.go"}`,
			want:   `{"path":"a.go"}`,
			wantOK: true,
		},
		{
			name:   "trailing model control tokens",
			input:  `{"path":"a.go","start_line":10}<|start|><|channel|>final<|message|>done`,
			want:   `{"path":"a.go","start_line":10}`,
			wantOK: true,
		},
		{
			name:   "trailing prose and nested braces inside string",
			input:  `{"pattern":"func() { return \"}\" }","glob":"*.go"} trailing text`,
			want:   `{"pattern":"func() { return \"}\" }","glob":"*.go"}`,
			wantOK: true,
		},
		{
			name:   "escaped backslash before closing quote",
			input:  `{"path":"dir\\"}<|end|>`,
			want:   `{"path":"dir\\"}`,
			wantOK: true,
		},
		{
			name:   "top-level array with trailing tokens",
			input:  `["a.go","b.go"]<|eot_id|>`,
			want:   `["a.go","b.go"]`,
			wantOK: true,
		},
		{
			name:   "leading prefix before object",
			input:  `prefix {"path":"a.go"} suffix`,
			want:   `{"path":"a.go"}`,
			wantOK: true,
		},
		{
			name:   "leading non-json braces skipped",
			input:  `{note} {"path":"a.go"}<|end|>`,
			want:   `{"path":"a.go"}`,
			wantOK: true,
		},
		{
			name:   "leading mismatched brackets skipped",
			input:  `[} {"path":"a.go"} tail`,
			want:   `{"path":"a.go"}`,
			wantOK: true,
		},
		{
			name:   "mismatched inner brackets rejected",
			input:  `{"path":["a.go"}]`,
			want:   "",
			wantOK: false,
		},
		{
			name:   "unclosed object",
			input:  `{"path":"a.go"`,
			wantOK: false,
		},
		{
			name:   "no json delimiter",
			input:  `plain text`,
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ExtractTopLevelJSON(tc.input)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("ExtractTopLevelJSON(%q) = (%q, %v), want (%q, %v)", tc.input, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestNormalizeToolArgsRecoveryAndCoercion(t *testing.T) {
	rangeSchema := json.RawMessage(`{
		"type":"object",
		"required":["path"],
		"properties":{
			"path":{"type":"string"},
			"start_line":{"type":"integer","minimum":1},
			"end_line":{"type":"integer"},
			"outline":{"type":"boolean"}
		}
	}`)

	t.Run("clean payload unchanged", func(t *testing.T) {
		raw := json.RawMessage(`{"path":"a.go","start_line":5}`)
		got, err := NormalizeToolArgs(raw, rangeSchema)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != string(raw) {
			t.Fatalf("got %s, want %s", got, raw)
		}
	})

	t.Run("strips trailing control tokens and coerces int and bool", func(t *testing.T) {
		raw := json.RawMessage(`{"path":"a.go","start_line":"42","end_line":" 100 ","outline":"true"}<|start|><|channel|>final<|message|>`)
		got, err := NormalizeToolArgs(raw, rangeSchema)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var decoded struct {
			Path      string `json:"path"`
			StartLine int    `json:"start_line"`
			EndLine   int    `json:"end_line"`
			Outline   bool   `json:"outline"`
		}
		if err := json.Unmarshal(got, &decoded); err != nil {
			t.Fatalf("unmarshal normalized %s: %v", got, err)
		}
		if decoded.Path != "a.go" || decoded.StartLine != 42 || decoded.EndLine != 100 || !decoded.Outline {
			t.Fatalf("decoded = %+v", decoded)
		}
	})

	t.Run("invalid stringified ints and booleans still fail", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{"float string", `{"path":"a.go","start_line":"42.5"}`, "must be an integer"},
			{"alpha string", `{"path":"a.go","start_line":"abc"}`, "must be an integer"},
			{"empty string int", `{"path":"a.go","start_line":""}`, "must be an integer"},
			{"scientific notation", `{"path":"a.go","start_line":"1e3"}`, "must be an integer"},
			{"minimum violation after coercion", `{"path":"a.go","start_line":"0"}`, "must be at least 1"},
			{"non-boolean string", `{"path":"a.go","outline":"yes"}`, "must be a boolean"},
			{"numeric string boolean", `{"path":"a.go","outline":"1"}`, "must be a boolean"},
			{"truncated json", `{"path":"a.go"`, "not valid JSON"},
			{"mismatched brackets", `{"path":["a.go"}]`, "not valid JSON"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := NormalizeToolArgs(json.RawMessage(tc.raw), rangeSchema)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("NormalizeToolArgs(%s) err = %v, want substring %q", tc.raw, err, tc.want)
				}
			})
		}
	})

	t.Run("string array coercion and bounds", func(t *testing.T) {
		pathsSchema := json.RawMessage(`{
			"type":"object",
			"required":["paths"],
			"properties":{
				"paths":{
					"type":"array",
					"minItems":1,
					"maxItems":2,
					"items":{"type":"string"}
				}
			}
		}`)

		got, err := NormalizeToolArgs(json.RawMessage(`{"paths":"a.go"}<|end|>`), pathsSchema)
		if err != nil {
			t.Fatalf("single string coercion failed: %v", err)
		}
		var out struct {
			Paths []string `json:"paths"`
		}
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Paths) != 1 || out.Paths[0] != "a.go" {
			t.Fatalf("paths = %#v, want [a.go]", out.Paths)
		}

		got2, err := NormalizeToolArgs(json.RawMessage(`{"paths":"[\"a.go\",\"b.go\"]"}`), pathsSchema)
		if err != nil {
			t.Fatalf("json-encoded array string coercion failed: %v", err)
		}
		out.Paths = nil
		if err := json.Unmarshal(got2, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Paths) != 2 || out.Paths[0] != "a.go" || out.Paths[1] != "b.go" {
			t.Fatalf("paths = %#v, want [a.go b.go]", out.Paths)
		}

		if _, err := NormalizeToolArgs(json.RawMessage(`{"paths":""}`), pathsSchema); err == nil {
			t.Fatal("empty string unexpectedly coerced into string array")
		}
		if _, err := NormalizeToolArgs(json.RawMessage(`{"paths":"[\"a.go\",\"b.go\",\"c.go\"]"}`), pathsSchema); err == nil {
			t.Fatal("over-maxItems array unexpectedly passed")
		}
		for _, badArrayStr := range []string{
			`{"paths":"[null]"}`,
			`{"paths":"[1,2]"}`,
			`{"paths":"[\"a.go\",null]"}`,
			`{"paths":"[[1]]"}`,
		} {
			if _, err := NormalizeToolArgs(json.RawMessage(badArrayStr), pathsSchema); err == nil {
				t.Fatalf("non-string json array %s unexpectedly passed", badArrayStr)
			}
		}
	})

	t.Run("coercion preserves untouched integers above 2^53 losslessly", func(t *testing.T) {
		schema := json.RawMessage(`{
			"type":"object",
			"required":["id","start_line"],
			"properties":{
				"id":{"type":"integer"},
				"start_line":{"type":"integer","minimum":1}
			}
		}`)
		raw := json.RawMessage(`{"id":9007199254740993,"start_line":"42"}`)
		got, err := NormalizeToolArgs(raw, schema)
		if err != nil {
			t.Fatalf("NormalizeToolArgs failed: %v", err)
		}
		if !strings.Contains(string(got), "9007199254740993") {
			t.Fatalf("large integer lost precision after coercion: %s", got)
		}
	})

	t.Run("nested object array coercion does not coerce plain string to object array", func(t *testing.T) {
		batchSchema := json.RawMessage(`{
			"type":"object",
			"required":["files"],
			"properties":{
				"files":{
					"type":"array",
					"minItems":1,
					"items":{
						"type":"object",
						"required":["path"],
						"properties":{
							"path":{"type":"string"},
							"start_line":{"type":"integer","minimum":1},
							"base":{"type":"boolean"}
						}
					}
				}
			}
		}`)

		got, err := NormalizeToolArgs(json.RawMessage(`{"files":[{"path":"a.go","start_line":"7","base":"false"}]}`), batchSchema)
		if err != nil {
			t.Fatalf("nested coercion failed: %v", err)
		}
		var out struct {
			Files []struct {
				Path      string `json:"path"`
				StartLine int    `json:"start_line"`
				Base      bool   `json:"base"`
			} `json:"files"`
		}
		if err := json.Unmarshal(got, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(out.Files) != 1 || out.Files[0].StartLine != 7 || out.Files[0].Base {
			t.Fatalf("files = %+v", out.Files)
		}

		if _, err := NormalizeToolArgs(json.RawMessage(`{"files":"a.go"}`), batchSchema); err == nil {
			t.Fatal("plain string unexpectedly coerced into object array")
		}
	})
}
