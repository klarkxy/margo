package ptc

import (
	"context"
	"strings"
	"testing"
)

func TestDeepOrCyclicValueIsRejectedBeforeFormatting(t *testing.T) {
	tool := New(nil, Options{})
	cases := []struct {
		name string
		code string
		want string
	}{
		{"str", "x = []\nfor i in range(200):\n    x = [x]\nemit(str(x))", "nests deeper than 64"},
		{"repr", "x = []\nfor i in range(200):\n    x = [x]\nemit(repr(x))", "nests deeper than 64"},
		{"print", "x = []\nfor i in range(200):\n    x = [x]\nprint(x)", "nests deeper than 64"},
		{"json encode deep", "x = []\nfor i in range(200):\n    x = [x]\nemit(json.encode(x))", "nests deeper than 64"},
		{"json encode cycle", "a = []\na.append(a)\nemit(json.encode(a))", "cycle"},
		{"json decode deep", "emit(str(json.decode(\"[\" * 200)))", "text nests deeper than 64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := call(t, context.Background(), tool, tc.code)
			if !strings.HasPrefix(got, "script error: ") {
				t.Fatalf("result = %q, want a script error", got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("result = %q, want it to mention %q", got, tc.want)
			}
		})
	}
}

func TestGuardedBuiltinsStillWork(t *testing.T) {
	tool := New(nil, Options{})
	cases := []struct {
		name string
		code string
		want string
	}{
		{"str", "emit(str(3))", "3"},
		{"repr", "emit(repr(\"x\"))", "\"x\""},
		{"print", "print(\"a\", \"b\")", "a b"},
		{"print sep", "print(\"a\", \"b\", sep=\"-\")", "a-b"},
		{"json encode", "emit(json.encode({\"a\": 1}))", "{\"a\":1}"},
		{"json decode", "emit(str(json.decode(\"[1, 2]\")))", "[1, 2]"},
		{"json encode_indent", "emit(json.encode_indent({\"a\": 1}))", "\"a\""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := call(t, context.Background(), tool, tc.code)
			if !strings.Contains(got, tc.want) {
				t.Fatalf("result = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}
