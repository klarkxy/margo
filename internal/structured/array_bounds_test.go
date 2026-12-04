package structured

import (
	"encoding/json"
	"testing"
)

func TestValidateArrayMinMaxItems(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"items":{"type":"array","minItems":1,"maxItems":2,"items":{"type":"string"}}},"required":["items"]}`)
	if err := Validate(json.RawMessage(`{"items":[]}`), schema); err == nil {
		t.Fatalf("expected minItems violation")
	}
	if err := Validate(json.RawMessage(`{"items":["a","b","c"]}`), schema); err == nil {
		t.Fatalf("expected maxItems violation")
	}
	if err := Validate(json.RawMessage(`{"items":["a","b"]}`), schema); err != nil {
		t.Fatalf("expected valid array, got %v", err)
	}
}
