package assistant

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRejectsInconsistentDesktopApproval(t *testing.T) {
	dir := t.TempDir()
	s := NewService(Options{Backend: newFakeBackend(), StateDir: dir, Stream: scriptedStream(
		desktopCall("manage_draft", `{"action":"post","draft_id":"d1"}`),
	)})
	if _, err := s.Compose(ComposeRequest{Text: "publish"}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	path := filepath.Join(dir, conversationFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, corrupt := range map[string]func(*desktopApproval){
		"missing tool ID":       func(d *desktopApproval) { d.Tool.ID = "" },
		"different tool ID":     func(d *desktopApproval) { d.Tool.ID = "other" },
		"empty confirmation":    func(d *desktopApproval) { d.Tool.Confirm.ID, d.Action.ID = "", "" },
		"different action":      func(d *desktopApproval) { d.Tool.Confirm.Action = ConfirmActionDiscardDraft },
		"completed tool":        func(d *desktopApproval) { d.Tool.Status = ToolStatusDone },
		"resolved confirmation": func(d *desktopApproval) { d.Tool.Confirm.Resolved = "approved" },
		"mismatched post target": func(d *desktopApproval) {
			d.Action.Post.DraftID = "d2"
		},
		"mismatched post summary": func(d *desktopApproval) {
			d.Tool.Confirm.Summary = "Publish draft d2 to acme/app#1 as @bot."
		},
	} {
		t.Run(name, func(t *testing.T) {
			var file conversationFile
			if err := json.Unmarshal(data, &file); err != nil {
				t.Fatal(err)
			}
			corrupt(file.DesktopPending)
			changed, err := json.Marshal(file)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, changed, 0o600); err != nil {
				t.Fatal(err)
			}
			b := newFakeBackend()
			svc := NewService(Options{Backend: b, StateDir: dir})
			tb := svc.Snapshot().Messages[1].Blocks[0].Tool
			if svc.NeedsDecision() || tb.Confirm != nil || tb.Status != ToolStatusRejected {
				t.Errorf("expected inactive placeholder, got %+v", tb)
			}
			if _, err := svc.Confirm(t.Context(), file.DesktopPending.Action.ID, true); !errors.Is(err, ErrConfirmNotFound) || len(b.postedIDs) != 0 {
				t.Fatalf("inconsistent approval executed: posted %v, err %v", b.postedIDs, err)
			}
		})
	}

	t.Run("mismatched discard payload target rejected", func(t *testing.T) {
		discardDir := t.TempDir()
		svc := NewService(Options{Backend: newFakeBackend(), StateDir: discardDir, Stream: scriptedStream(
			desktopCall("manage_draft", `{"action":"discard","draft_id":"d1"}`),
		)})
		if _, err := svc.Compose(ComposeRequest{Text: "discard"}); err != nil {
			t.Fatal(err)
		}
		waitIdle(t, svc)
		discardPath := filepath.Join(discardDir, conversationFileName)
		raw, err := os.ReadFile(discardPath)
		if err != nil {
			t.Fatal(err)
		}
		var file conversationFile
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		file.DesktopPending.Action.Discard.DraftID = "d2"
		changed, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(discardPath, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		b := newFakeBackend()
		reloaded := NewService(Options{Backend: b, StateDir: discardDir})
		if reloaded.NeedsDecision() {
			t.Fatalf("expected tampered discard approval to be rejected")
		}
		if _, err := reloaded.Confirm(t.Context(), file.DesktopPending.Action.ID, true); !errors.Is(err, ErrConfirmNotFound) {
			t.Fatalf("expected ErrConfirmNotFound, got %v", err)
		}
	})

	t.Run("stale desktop_pending does not resurrect rejected approval", func(t *testing.T) {
		staleDir := t.TempDir()
		svc := NewService(Options{Backend: newFakeBackend(), StateDir: staleDir, Stream: scriptedStream(
			desktopCall("manage_draft", `{"action":"post","draft_id":"d1"}`),
		)})
		if _, err := svc.Compose(ComposeRequest{Text: "publish"}); err != nil {
			t.Fatal(err)
		}
		snap := waitIdle(t, svc)
		confirmID := snap.Messages[1].Blocks[0].Tool.Confirm.ID
		stalePath := filepath.Join(staleDir, conversationFileName)
		rawBefore, err := os.ReadFile(stalePath)
		if err != nil {
			t.Fatal(err)
		}
		var beforeFile conversationFile
		if err := json.Unmarshal(rawBefore, &beforeFile); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Confirm(t.Context(), confirmID, false); err != nil {
			t.Fatal(err)
		}
		rawAfter, err := os.ReadFile(stalePath)
		if err != nil {
			t.Fatal(err)
		}
		var afterFile conversationFile
		if err := json.Unmarshal(rawAfter, &afterFile); err != nil {
			t.Fatal(err)
		}
		afterFile.DesktopPending = beforeFile.DesktopPending
		corrupted, err := json.Marshal(afterFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stalePath, corrupted, 0o600); err != nil {
			t.Fatal(err)
		}
		reloaded := NewService(Options{Backend: newFakeBackend(), StateDir: staleDir})
		tb := reloaded.Snapshot().Messages[1].Blocks[0].Tool
		if reloaded.NeedsDecision() || tb.Status != ToolStatusRejected || tb.Confirm == nil || tb.Confirm.Resolved != "rejected" {
			t.Fatalf("stale desktop_pending overwrote rejected tool: %+v", tb)
		}
	})
}

func TestWriteAtomicPreservesExistingOnRenameError(t *testing.T) {
	dir := t.TempDir()
	initial := []byte(`{"version":1,"session_id":"asst-keep","messages":[]}` + "\n")
	if err := writeAtomic(dir, conversationFileName, initial); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, conversationFileName)

	origRename := renameFile
	t.Cleanup(func() { renameFile = origRename })
	wantErr := errors.New("simulated rename failure")
	var called int
	renameFile = func(src, dst string) error {
		called++
		if dst != target {
			t.Errorf("rename dst = %q, want %q", dst, target)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("temp file missing before rename: %v", err)
		}
		return wantErr
	}

	err := writeAtomic(dir, conversationFileName, []byte(`{"version":1,"session_id":"asst-new","messages":[]}`+"\n"))
	if !errors.Is(err, wantErr) {
		t.Fatalf("writeAtomic err = %v, want %v", err, wantErr)
	}
	if called != 1 {
		t.Fatalf("renameFile called %d times, want 1", called)
	}

	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("existing conversation file lost: %v", err)
	}
	if string(got) != string(initial) {
		t.Fatalf("conversation file = %q, want %q", got, initial)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != conversationFileName {
		t.Fatalf("unexpected files left in dir: %v", entries)
	}
}
