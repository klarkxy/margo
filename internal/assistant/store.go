package assistant

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	conversationFileName      = "assistant.json"
	conversationVersion       = 1
	maxPersistedMessages      = 80
	persistTrimTargetMessages = maxPersistedMessages * 65 / 100
	desktopPlaceholderSummary = "Desktop confirmation unavailable"
	desktopPlaceholderOutput  = `{"status":"unavailable"}`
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
	if a.MessageID == "" || a.ToolID == "" || a.ToolID != t.ID ||
		a.ID == "" || a.ID != t.Confirm.ID || a.Action == "" || a.Action != t.Confirm.Action ||
		t.Status != ToolStatusPendingConfirm || t.Confirm.Resolved != "" {
		return false
	}
	var want *ConfirmInfo
	switch a.Action {
	case ConfirmActionPostDraft:
		if t.Name != "manage_draft" || a.Post == nil || a.Post.DraftID == "" || a.Post.PR == "" || a.Post.ExpectedLogin == "" {
			return false
		}
		var args struct {
			Action  string `json:"action"`
			DraftID string `json:"draft_id"`
		}
		if err := json.Unmarshal(t.Args, &args); err != nil || args.Action != "post" || strings.TrimSpace(args.DraftID) != a.Post.DraftID {
			return false
		}
		want = postDraftConfirmInfo(a.ID, a.Post)
	case ConfirmActionDiscardDraft:
		if t.Name != "manage_draft" || a.Discard == nil || a.Discard.DraftID == "" || a.Discard.PR == "" {
			return false
		}
		var args struct {
			Action  string `json:"action"`
			DraftID string `json:"draft_id"`
		}
		if err := json.Unmarshal(t.Args, &args); err != nil || args.Action != "discard" || strings.TrimSpace(args.DraftID) != a.Discard.DraftID {
			return false
		}
		want = discardDraftConfirmInfo(a.ID, a.Discard)
	case ConfirmActionAcceptInvite:
		if t.Name != "accept_repo_invitation" || a.Invitation == nil || a.Invitation.Repo == "" || a.Invitation.ExpectedLogin == "" {
			return false
		}
		var args struct {
			Repo string `json:"repo"`
		}
		if err := json.Unmarshal(t.Args, &args); err != nil || !strings.EqualFold(strings.TrimSpace(args.Repo), a.Invitation.Repo) {
			return false
		}
		want = acceptInvitationConfirmInfo(a.ID, a.Invitation)
	default:
		return false
	}
	return reflect.DeepEqual(t.Confirm, want)
}

func sameRawJSON(a, b json.RawMessage) bool {
	if len(bytes.TrimSpace(a)) == 0 && len(bytes.TrimSpace(b)) == 0 {
		return true
	}
	var ca, cb bytes.Buffer
	if err := json.Compact(&ca, a); err != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	if err := json.Compact(&cb, b); err != nil {
		return bytes.Equal(bytes.TrimSpace(a), bytes.TrimSpace(b))
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

func isDesktopPlaceholder(tb, original *ToolBlock) bool {
	if tb == nil || original == nil {
		return false
	}
	return tb.ID == original.ID &&
		tb.Name == original.Name &&
		sameRawJSON(tb.Args, original.Args) &&
		tb.Status == ToolStatusRejected &&
		tb.Confirm == nil &&
		!tb.IsError &&
		tb.Summary == desktopPlaceholderSummary &&
		tb.Output == desktopPlaceholderOutput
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
	if d := file.DesktopPending; conv.Pending == nil && d.valid() {
		for i := range conv.Messages {
			m := &conv.Messages[i]
			if m.Role == "assistant" && m.ID == d.Action.MessageID && d.Index >= 0 && d.Index < len(m.Blocks) {
				b := &m.Blocks[d.Index]
				if b.Kind == BlockTool && isDesktopPlaceholder(b.Tool, d.Tool) {
					d.Action.Desktop = true
					conv.Pending, b.Tool = d.Action, d.Tool
					break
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
	// Compact json.RawMessage fields so MarshalIndent on disk does not alter wire bytes after reload.
	for i := range conv.Messages {
		for j := range conv.Messages[i].Blocks {
			if rb := conv.Messages[i].Blocks[j].Reasoning; rb != nil && len(rb.Raw) > 0 {
				rb.Raw = compactRawJSON(rb.Raw)
			}
			tb := conv.Messages[i].Blocks[j].Tool
			if tb == nil {
				continue
			}
			if len(tb.Args) > 0 {
				tb.Args = compactRawJSON(tb.Args)
			}
			if tb.Status == ToolStatusRunning {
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
	if conv.TrimStartMessageID != "" && !hasUserMessageID(conv.Messages, conv.TrimStartMessageID) {
		conv.TrimStartMessageID = ""
	}
	return conv
}

func compactRawJSON(raw json.RawMessage) json.RawMessage {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return raw
	}
	return json.RawMessage(buf.Bytes())
}

func hasUserMessageID(messages []Message, id string) bool {
	if id == "" {
		return false
	}
	for _, m := range messages {
		if m.Role == "user" && m.ID == id {
			return true
		}
	}
	return false
}

func freshConversation() persistedConversation {
	return persistedConversation{
		Version:   conversationVersion,
		SessionID: newID("asst"),
		Messages:  []Message{},
	}
}

func trimPersistedMessages(conv *persistedConversation) {
	if conv == nil || len(conv.Messages) <= maxPersistedMessages {
		return
	}
	target := persistTrimTargetMessages
	if target <= 0 || target > maxPersistedMessages {
		target = maxPersistedMessages
	}
	start := len(conv.Messages) - target
	if start < 0 {
		start = 0
	}
	for start < len(conv.Messages) && conv.Messages[start].Role != "user" {
		start++
	}
	if conv.Pending != nil && conv.Pending.MessageID != "" {
		for i, m := range conv.Messages {
			if m.ID == conv.Pending.MessageID {
				// Never trim past the pending confirmation message or its preceding user prompt.
				limit := i
				if limit > 0 && conv.Messages[limit-1].Role == "user" {
					limit--
				}
				if start > limit {
					start = limit
				}
				break
			}
		}
	}
	if start > 0 && start < len(conv.Messages) {
		conv.Messages = append([]Message(nil), conv.Messages[start:]...)
		if conv.TrimStartMessageID != "" && !hasUserMessageID(conv.Messages, conv.TrimStartMessageID) {
			conv.TrimStartMessageID = ""
		}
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
	trimPersistedMessages(&conv)
	file := conversationFile{persistedConversation: conv}
	if p := file.Pending; p != nil && p.Desktop {
		file.Pending = nil
	saveLoop:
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
						Status: ToolStatusRejected, Summary: desktopPlaceholderSummary, Output: desktopPlaceholderOutput}
					break saveLoop
				}
			}
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(file); err != nil {
		return err
	}
	return writeAtomic(dir, conversationFileName, buf.Bytes())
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
