package ptc

import (
	"context"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
)

func TestArgumentTypesAreValidatedBeforeTheToolRuns(t *testing.T) {
	fake := &fakeTool{name: "grep", schema: grepSchema, out: "hit"}
	tool := New([]agent.Tool{fake}, Options{})
	got := call(t, context.Background(), tool, "emit(grep({\"pattern\": None}))")
	if !strings.Contains(got, "error:") || !strings.Contains(got, "must be a string") {
		t.Fatalf("result = %q, want a type error", got)
	}
	if fake.calls() != 0 {
		t.Fatalf("the tool ran %d times", fake.calls())
	}
}
