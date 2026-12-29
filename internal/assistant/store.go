package assistant

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	conversationFileName = "assistant.json"
	conversationVersion  = 1
	maxPersistedMessages = 80
)

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "-" + time.Now().UTC().Format("20060102150405.000000000")
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

// Legacy services resume a write-capable turn after any confirmation.
// Keep both the desktop payload and its interactive card out of their view.
type conversationFile struct {
	persistedConversation
	DesktopPending *desktopApproval `json:"desktop_pending,omitempty"`
}

type desktopApproval struct {
	Action *pendingAction `json:"action"`
	Tool   *ToolBlock     `json:"tool"`
	Index  int            `json:"index"`
}

func (d *desktopApproval) valid() bool {
	if d == nil || d.Action == nil || d.Tool == nil || d.Tool.Confirm == nil {
		return false
	}
	a, t := d.Action, d.Tool
	return a.MessageID != "" && a.ToolID != "" && a.ToolID == t.ID &&
		a.ID != "" && a.ID == t.Confirm.ID && a.Action != "" && a.Action == t.Confirm.Action &&
		t.Status == ToolStatusPendingConfirm && t.Confirm.Resolved == ""
}

func loadConversation(dir string) persistedConversation {
	if dir == "" {
		return freshConversation()
	}
	data, err := os.ReadFile(filepath.Join(dir, conversationFileName))
	if err != nil {
		return freshConversation()
	}
	var file conversationFile
	if err := json.Unmarshal(data, &file); err != nil || file.Version != conversationVersion {
		return freshConversation()
	}
	conv := file.persistedConversation
	if d := file.DesktopPending; d.valid() {
		for i := range conv.Messages {
			m := &conv.Messages[i]
			if m.ID == d.Action.MessageID && d.Index >= 0 && d.Index < len(m.Blocks) {
				if tb := m.Blocks[d.Index].Tool; tb != nil && tb.ID == d.Action.ToolID {
					d.Action.Desktop = true
					conv.Pending, m.Blocks[d.Index].Tool = d.Action, d.Tool
				}
			}
		}
	}
	if conv.SessionID == "" {
		conv.SessionID = newID("asst")
	}
	if conv.Messages == nil {
		conv.Messages = []Message{}
	}
	// Any tool left in running state from a crashed service becomes an interrupted error.
	for i := range conv.Messages {
		for j := range conv.Messages[i].Blocks {
			tb := conv.Messages[i].Blocks[j].Tool
			if tb != nil && tb.Status == ToolStatusRunning {
				tb.Status = ToolStatusError
				tb.IsError = true
				if tb.Output == "" {
					tb.Output = `{"error":"interrupted by service restart"}`
				}
				if tb.Summary == "" {
					tb.Summary = "interrupted by service restart"
				}
			}
		}
	}
	return conv
}

func freshConversation() persistedConversation {
	return persistedConversation{
		Version:   conversationVersion,
		SessionID: newID("asst"),
		Messages:  []Message{},
	}
}

func saveConversation(dir string, conv persistedConversation) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	conv.Version = conversationVersion
	if len(conv.Messages) > maxPersistedMessages {
		start := len(conv.Messages) - maxPersistedMessages
		for start < len(conv.Messages) && conv.Messages[start].Role != "user" {
			start++
		}
		if start < len(conv.Messages) {
			conv.Messages = append([]Message(nil), conv.Messages[start:]...)
		}
	}
	file := conversationFile{persistedConversation: conv}
	if p := file.Pending; p != nil && p.Desktop {
		file.Pending = nil
		for i, m := range conv.Messages {
			if m.ID != p.MessageID {
				continue
			}
			for j, b := range m.Blocks {
				if tb := b.Tool; tb != nil && tb.Confirm != nil && tb.Confirm.ID == p.ID {
					file.DesktopPending = &desktopApproval{Action: p, Tool: tb, Index: j}
					file.Messages = slices.Clone(conv.Messages)
					file.Messages[i].Blocks = slices.Clone(m.Blocks)
					file.Messages[i].Blocks[j].Tool = &ToolBlock{ID: tb.ID, Name: tb.Name, Args: tb.Args,
						Status: ToolStatusRejected, Summary: "Desktop confirmation unavailable", Output: `{"status":"unavailable"}`}
					break
				}
			}
		}
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeAtomic(dir, conversationFileName, data)
}

func writeAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, "."+name+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	target := filepath.Join(dir, name)
	if err := os.Rename(tmpName, target); err != nil {
		// Windows os.Rename may fail if target exists on some filesystems/locks; remove and retry.
		if _, statErr := os.Stat(target); statErr == nil || !errors.Is(statErr, os.ErrNotExist) {
			_ = os.Remove(target)
			if err2 := os.Rename(tmpName, target); err2 == nil {
				cleanup = false
				return nil
			}
		}
		return err
	}
	cleanup = false
	return nil
}
