package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func setupTestStep(t *testing.T, steps []setupStep, key string) setupStep {
	t.Helper()
	for _, step := range steps {
		if step.Key == key {
			return step
		}
	}
	t.Fatalf("setup step %s missing", key)
	return setupStep{}
}

func passingDoctorResults() []store.DoctorResult {
	return []store.DoctorResult{{Provider: "auto", Model: "grok-4.7", Protocol: "openai-responses", SystemOK: true, ToolsOK: true, CacheOK: true}}
}
