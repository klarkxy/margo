package assistant

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const (
	conversationFileName      = "assistant.json"
	conversationVersion       = 1
	maxPersistedMessages      = 80
	persistTrimTargetMessages = maxPersistedMessages * 65 / 100
)

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return prefix + "-" + time.Now().UTC().Format("20060102150405.000000000")
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}

func loadConversation(dir string) persistedConversation {
	if dir == "" {
		return freshConversation()
	}
	data, err := os.ReadFile(filepath.Join(dir, conversationFileName))
	if err != nil {
		return freshConversation()
	}
	var conv persistedConversation
	if err := json.Unmarshal(data, &conv); err != nil || conv.Version != conversationVersion {
		return freshConversation()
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
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(conv); err != nil {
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
