package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
)

func TestMergePriorUsageFileAccumulatesAcrossRetries(t *testing.T) {
	dir1 := t.TempDir()
	dir2 := t.TempDir()
	dir3 := t.TempDir()

	writeReport := func(dir string, u llm.Usage) {
		t.Helper()
		rep := review.UsageReport{
			Total:        u,
			CacheHitRate: u.CacheHitRate(),
		}
		data, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "usage.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	readTotal := func(dir string) review.UsageReport {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, "usage.json"))
		if err != nil {
			t.Fatal(err)
		}
		var rep review.UsageReport
		if err := json.Unmarshal(data, &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}

	// Attempt 1 spent tokens before transient error.
	writeReport(dir1, llm.Usage{UncachedInput: 100, CacheRead: 300, Output: 20})
	// Attempt 2 spent tokens in a new LogDir.
	writeReport(dir2, llm.Usage{UncachedInput: 50, CacheRead: 450, Output: 80, Reasoning: 10})

	mergePriorUsageFile(dir1, dir2)
	rep2 := readTotal(dir2)
	want2 := llm.Usage{UncachedInput: 150, CacheRead: 750, Output: 100, Reasoning: 10}
	if rep2.Total != want2 {
		t.Fatalf("after retry 2 total = %+v, want %+v", rep2.Total, want2)
	}

	// Attempt 3 created LogDir but failed before writing its own usage.json.
	mergePriorUsageFile(dir2, dir3)
	rep3 := readTotal(dir3)
	if rep3.Total != want2 {
		t.Fatalf("after retry 3 without new usage.json total = %+v, want %+v", rep3.Total, want2)
	}
}
