package engine

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/state"
)

func TestViewJSONContractUsesSnakeCaseAndOmitsZeroTimes(t *testing.T) {
	attempt := AttemptView{ID: "a1", PR: "o/r#1"}
	data, err := json.Marshal(attempt)
	if err != nil {
		t.Fatal(err)
	}
	var attemptFields map[string]any
	if err := json.Unmarshal(data, &attemptFields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "pr", "outcome"} {
		if _, ok := attemptFields[key]; !ok {
			t.Errorf("attempt json missing required key %q: %s", key, data)
		}
	}
	for _, key := range []string{"started_at", "finished_at", "stage_at", "ID", "PR", "StartedAt"} {
		if _, ok := attemptFields[key]; ok {
			t.Errorf("attempt json unexpectedly contains %q: %s", key, data)
		}
	}

	view := PRView{Key: state.NewPRKey("o", "r", 1)}
	data, err = json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var viewFields map[string]any
	if err := json.Unmarshal(data, &viewFields); err != nil {
		t.Fatal(err)
	}
	if got := viewFields["pr"]; got != "o/r#1" {
		t.Errorf("pr key = %#v, want owner/repo#number string in %s", got, data)
	}
	if _, ok := viewFields["at"]; ok {
		t.Errorf("zero at time was not omitted: %s", data)
	}
}
