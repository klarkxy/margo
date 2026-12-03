package ptc

import (
	"context"
	"strings"
	"testing"
)

// The library's own formatting paths are not wrapped: the % operator, the
// format method and fail format their operands inside Starlark. These tests
// pin the behaviour that makes them safe: Starlark renders a cycle as [...]
// and the step budget bounds how deep a value can get. A regression here
// crashes the test binary with a stack overflow, which is the failure this
// guards against.
func TestUnguardedFormattingPathsSurviveCycles(t *testing.T) {
	tool := New(nil, Options{})
	cases := []struct {
		name string
		code string
		want string
	}{
		{"percent s", "a = []\na.append(a)\nemit(\"%s\" % a)", "[[...]]"},
		{"percent r", "a = []\na.append(a)\nemit(\"%r\" % a)", "[[...]]"},
		{"format method", "a = []\na.append(a)\nemit(\"{}\".format(a))", "[[...]]"},
		{"fail", "a = []\na.append(a)\nfail(a)", "script error:"},
		{"json keyword argument", "a = []\na.append(a)\nemit(json.encode(x=a))", "script error:"},
		{"cyclic dict", "d = {}\nd[\"self\"] = d\nemit(\"%s\" % d)", "{...}"},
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

func TestDeepValueIsBoundedByTheStepBudget(t *testing.T) {
	tool := New(nil, Options{})
	got := call(t, context.Background(), tool, "x = []\nfor i in range(100000):\n    x = [x]\nemit(\"%s\" % x)")
	if !strings.Contains(got, "script exceeded") {
		t.Fatalf("result = %q, want the step budget to stop the script", got)
	}
}
