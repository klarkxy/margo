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
}
