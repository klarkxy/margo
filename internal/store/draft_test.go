package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
)

func TestDraftSaveLoadListAndDelete(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	first := Draft{
		Owner:                "Owner",
		Repo:                 "MyRepo",
		Number:               3,
		Title:                "title",
		HTMLURL:              "https://github.com/Owner/MyRepo/pull/3",
		BaseSHA:              "base-sha",
		HeadSHA:              "abcdef1234567890",
		Model:                "model",
		Effort:               "high",
		Language:             "zh",
		CreatedAt:            created,
		Findings:             []finding.Finding{{ID: "f1", Kind: finding.KindBug, Path: "x.go", StartLine: 1, EndLine: 1, Title: "bug"}},
		Excluded:             []DraftExcluded{{Path: "go.sum", Reason: "lockfile"}},
		LogDir:               "logs",
		IncompleteDirections: []string{"1. data flow", "2. error paths"},
	}
	if err := SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	if first.ID != "myrepo-3-abcdef1-1" {
		t.Fatalf("unexpected first id %q", first.ID)
	}
	second := first
	second.ID = ""
	second.CreatedAt = created.Add(time.Minute)
	if err := SaveDraft(&second); err != nil {
		t.Fatal(err)
	}
	if second.ID != "myrepo-3-abcdef1-2" {
		t.Fatalf("unexpected second id %q", second.ID)
	}
	loaded, err := LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Title != "title" || len(loaded.Findings) != 1 || loaded.Findings[0].ID != "f1" || loaded.Excluded[0].Path != "go.sum" || len(loaded.IncompleteDirections) != 2 || loaded.IncompleteDirections[0] != "1. data flow" {
		t.Fatalf("bad loaded draft: %#v", loaded)
	}
	list, err := ListDrafts()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != second.ID || list[1].ID != first.ID {
		t.Fatalf("drafts not sorted by creation time: %#v", list)
	}
	first.Posted = &PostRecord{ReviewID: 99, HTMLURL: "https://example.invalid/review", PostedAt: created.Add(2 * time.Minute), Dropped: []string{"f2"}}
	if err := SaveDraft(&first); err != nil {
		t.Fatal(err)
	}
	if first.ID != "myrepo-3-abcdef1-1" {
		t.Fatalf("update changed draft id to %q", first.ID)
	}
	loaded, err = LoadDraft(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Posted == nil || loaded.Posted.ReviewID != 99 {
		t.Fatalf("posted record not saved: %#v", loaded.Posted)
	}
	if err := DeleteDraft(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDraft(first.ID); !os.IsNotExist(err) {
		t.Fatalf("deleted draft still loads: %v", err)
	}
}

func TestDraftIDsRejectPathTraversal(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	for _, id := range []string{"", "../x", "a/b", `a\b`, "a..b"} {
		if _, err := LoadDraft(id); err == nil {
			t.Errorf("LoadDraft(%q) accepted invalid id", id)
		}
		if err := DeleteDraft(id); err == nil {
			t.Errorf("DeleteDraft(%q) accepted invalid id", id)
		}
		if id == "" {
			continue
		}
		d := Draft{ID: id, Repo: "repo", Number: 1, HeadSHA: "abcdef1"}
		if err := SaveDraft(&d); err == nil {
			t.Errorf("SaveDraft(%q) accepted invalid id", id)
		}
	}
}

func TestLoadDraftIgnoresLegacyVerifyField(t *testing.T) {
	restore := SetCacheDirForTest(t.TempDir())
	defer restore()
	cache, err := CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache, "drafts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"id":"legacy","owner":"o","repo":"r","number":1,"title":"legacy","head_sha":"abcdef1","model":"model","verify":"independent","language":"zh","created_at":"2026-01-02T03:04:05Z","findings":[]}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "legacy.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	draft, err := LoadDraft("legacy")
	if err != nil {
		t.Fatal(err)
	}
	if draft.ID != "legacy" || draft.Title != "legacy" || draft.Model != "model" {
		t.Fatalf("bad legacy draft: %#v", draft)
	}
}
