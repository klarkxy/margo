package review

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

// This is an additive checkpoint field. All entries left in in_progress_agents
// retain their full histories. Older readers can reuse completed work and
// restart the workers they don't recognize without ever resuming a bare tail.
type checkpointRecord struct {
	Checkpoint
	SurveyToolArgs checkpointArgList    `json:"survey_tool_args,omitempty"`
	WorkerToolArgs checkpointWorkerArgs `json:"worker_tool_args,omitempty"`
	Shared         []checkpointHistory  `json:"shared_histories,omitempty"`
}

type checkpointHistory struct {
	Model    string                          `json:"model"`
	Survey   bool                            `json:"survey,omitempty"`
	Messages []llm.Message                   `json:"messages,omitempty"`
	ToolArgs checkpointArgList               `json:"tool_args,omitempty"`
	Tails    map[string]agent.TurnCheckpoint `json:"tails"`
}

// JSON compacts RawMessage and escapes HTML, but Chat replays arguments as
// a string. Keep only spellings that would change, scoped to one transcript.
type checkpointToolArgs struct {
	Message int    `json:"message"`
	Part    int    `json:"part"`
	Args    string `json:"args"`
}

// Argument spellings are optional. Isolate errors per worker and per entry
// so a bad spelling cannot invalidate the checkpoint or its other histories.
type checkpointWorkerArgs map[string]checkpointArgList
type checkpointArgList []checkpointToolArgs

func (w *checkpointWorkerArgs) UnmarshalJSON(data []byte) error {
	var workers map[string]checkpointArgList
	if err := json.Unmarshal(data, &workers); err != nil {
		workers = nil
	}
	*w = workers
	return nil
}

func (a *checkpointArgList) UnmarshalJSON(data []byte) error {
	*a = nil
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil
	}
	for _, raw := range entries {
		// Missing or null indices must not default to the first call.
		entry := checkpointToolArgs{Message: -1, Part: -1}
		if err := json.Unmarshal(raw, &entry); err != nil || entry.Message < 0 || entry.Part < 0 || entry.Args == "" {
			continue
		}
		*a = append(*a, entry)
	}
	return nil
}

// needsRawToolArgsCapture reports whether json.Marshal on raw could alter its
// exact byte spelling (whitespace outside JSON strings, HTML-escaped chars
// '<', '>', '&', or non-ASCII bytes that may include U+2028/U+2029). Pure
// compact ASCII JSON skips json.Marshal allocation completely.
func needsRawToolArgsCapture(raw []byte) bool {
	inString := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b >= 0x80 || b == '<' || b == '>' || b == '&' {
			return true
		}
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}
		switch b {
		case '"':
			inString = true
		case ' ', '\t', '\r', '\n':
			return true
		}
	}
	return false
}

func captureToolArgs(messages []llm.Message) []checkpointToolArgs {
	var saved []checkpointToolArgs
	for i, msg := range messages {
		for j, part := range msg.Parts {
			call := part.ToolUse
			if call == nil || len(call.Args) == 0 || !needsRawToolArgsCapture(call.Args) {
				continue
			}
			if encoded, err := json.Marshal(call.Args); err == nil && !bytes.Equal(encoded, call.Args) {
				saved = append(saved, checkpointToolArgs{i, j, string(call.Args)})
			}
		}
	}
	return saved
}

func messagesEqual(a, b []llm.Message) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 || &a[0] == &b[0] {
		return true
	}
	for i := range a {
		if a[i].Role != b[i].Role || len(a[i].Parts) != len(b[i].Parts) {
			return false
		}
		ap, bp := a[i].Parts, b[i].Parts
		for j := range ap {
			if !partsEqual(ap[j], bp[j]) {
				return false
			}
		}
	}
	return true
}

func partsEqual(a, b llm.Part) bool {
	if a.Kind != b.Kind || a.Index != b.Index || a.HasIndex != b.HasIndex ||
		a.Text != b.Text || a.Phase != b.Phase || a.PhaseModel != b.PhaseModel || a.PhaseProto != b.PhaseProto ||
		a.Cache != b.Cache || a.AttemptOnly != b.AttemptOnly {
		return false
	}
	if (a.ToolUse == nil) != (b.ToolUse == nil) {
		return false
	}
	if a.ToolUse != nil {
		if a.ToolUse != b.ToolUse && (a.ToolUse.Index != b.ToolUse.Index || a.ToolUse.ID != b.ToolUse.ID || a.ToolUse.Name != b.ToolUse.Name || !bytes.Equal(a.ToolUse.Args, b.ToolUse.Args)) {
			return false
		}
	}
	if (a.ToolResult == nil) != (b.ToolResult == nil) {
		return false
	}
	if a.ToolResult != nil {
		if a.ToolResult != b.ToolResult && (a.ToolResult.ToolUseID != b.ToolResult.ToolUseID || a.ToolResult.Content != b.ToolResult.Content || a.ToolResult.IsError != b.ToolResult.IsError) {
			return false
		}
	}
	if (a.Reasoning == nil) != (b.Reasoning == nil) {
		return false
	}
	if a.Reasoning != nil && a.Reasoning != b.Reasoning {
		ar, br := a.Reasoning, b.Reasoning
		if ar.Index != br.Index || ar.Protocol != br.Protocol || ar.Model != br.Model ||
			ar.Text != br.Text || ar.TextDelta != br.TextDelta ||
			ar.Signature != br.Signature || ar.SignatureDelta != br.SignatureDelta ||
			ar.EncryptedContent != br.EncryptedContent ||
			ar.Complete != br.Complete || !bytes.Equal(ar.Raw, br.Raw) {
			return false
		}
	}
	return true
}

func restoreToolArgs(messages []llm.Message, saved []checkpointToolArgs) {
	for _, entry := range saved {
		if entry.Message < 0 || entry.Message >= len(messages) {
			continue
		}
		parts := messages[entry.Message].Parts
		if entry.Part < 0 || entry.Part >= len(parts) || parts[entry.Part].ToolUse == nil {
			continue
		}
		// The original JSON value remains authoritative, including for
		// legacy readers. Never substitute a different call's inputs.
		call := parts[entry.Part].ToolUse
		raw := json.RawMessage(entry.Args)
		if encoded, err := json.Marshal(raw); err == nil && bytes.Equal(encoded, call.Args) {
			call.Args = raw
		}
	}
}

func marshalCheckpoint(cp *Checkpoint) ([]byte, error) {
	data, err := marshalCheckpointRecord(cp)
	if err == nil {
		return data, nil
	}
	// The coordinator shares immutable snapshots with concurrent workers.
	// Repair a private copy only on failure, before grouping shared prefixes.
	safe := *cp
	safe.SurveyMessages = safeCheckpointMessages(cp.SurveyMessages)
	safe.InProgressAgents = maps.Clone(cp.InProgressAgents)
	for name, turn := range safe.InProgressAgents {
		turn.Messages = safeCheckpointMessages(turn.Messages)
		safe.InProgressAgents[name] = turn
	}
	return marshalCheckpointRecord(&safe)
}

func safeCheckpointMessages(messages []llm.Message) []llm.Message {
	safe := agent.CloneMessagesWithCacheMarks(messages, nil)
	for _, msg := range safe {
		for _, part := range msg.Parts {
			if call := part.ToolUse; call != nil && !json.Valid(call.Args) {
				call.Args = json.RawMessage("{}")
			}
			if block := part.Reasoning; block != nil && !json.Valid(block.Raw) {
				block.Raw = nil
			}
		}
	}
	return safe
}

func marshalCheckpointRecord(cp *Checkpoint) ([]byte, error) {
	record := checkpointRecord{Checkpoint: *cp, SurveyToolArgs: captureToolArgs(cp.SurveyMessages)}
	if len(cp.InProgressAgents) == 0 {
		return json.Marshal(&record)
	}
	var groups []checkpointHistory
	if cp.SurveyDone && len(cp.SurveyMessages) > 0 {
		groups = append(groups, checkpointHistory{Model: cp.SurveyEndpoint, Survey: true, Messages: cp.SurveyMessages})
	}
	for _, name := range slices.Sorted(maps.Keys(cp.InProgressAgents)) {
		worker := cp.InProgressAgents[name]
		n := worker.BaseHistoryLen
		// Keep accounting-only entries inline so older readers can ignore them.
		if n <= 0 || worker.CompletedTurns == 0 || worker.Model == "" || !worker.ValidFor(worker.Model, n) {
			continue
		}
		prefix := worker.Messages[:n]
		i := slices.IndexFunc(groups, func(g checkpointHistory) bool {
			return g.Model == worker.Model && messagesEqual(g.Messages, prefix)
		})
		if i < 0 {
			i = len(groups)
			groups = append(groups, checkpointHistory{Model: worker.Model, Messages: prefix})
		}
		if groups[i].Tails == nil {
			groups[i].Tails = make(map[string]agent.TurnCheckpoint)
		}
		worker.Messages = worker.Messages[n:]
		groups[i].Tails[name] = worker
	}
	// Capture each shared prefix once. Worker positions are relative to
	// their own stored suffix, before restoreHistories reattaches the prefix.
	addArgs := func(name string, turn agent.TurnCheckpoint) {
		if saved := captureToolArgs(turn.Messages); len(saved) > 0 {
			if record.WorkerToolArgs == nil {
				record.WorkerToolArgs = make(checkpointWorkerArgs)
			}
			record.WorkerToolArgs[name] = saved
		}
	}
	for _, g := range groups {
		if len(g.Tails) == 0 || (!g.Survey && len(g.Tails) < 2) {
			continue
		}
		if len(record.Shared) == 0 {
			record.InProgressAgents = maps.Clone(cp.InProgressAgents)
		}
		if g.Survey {
			g.Messages = nil
		}
		g.ToolArgs = captureToolArgs(g.Messages)
		for name, tail := range g.Tails {
			addArgs(name, tail)
			delete(record.InProgressAgents, name)
		}
		record.Shared = append(record.Shared, g)
	}
	for name, turn := range record.InProgressAgents {
		addArgs(name, turn)
	}
	return json.Marshal(&record)
}

func (r *checkpointRecord) restoreHistories() bool {
	restoreToolArgs(r.SurveyMessages, r.SurveyToolArgs)
	for name, turn := range r.InProgressAgents {
		restoreToolArgs(turn.Messages, r.WorkerToolArgs[name])
	}
	for _, g := range r.Shared {
		restoreToolArgs(g.Messages, g.ToolArgs)
		prefix := g.Messages
		if g.Survey {
			if len(prefix) != 0 || !r.SurveyDone || g.Model != r.SurveyEndpoint {
				return false
			}
			prefix = r.SurveyMessages
		}
		if g.Model == "" || len(prefix) == 0 || len(g.Tails) == 0 {
			return false
		}
		if r.InProgressAgents == nil {
			r.InProgressAgents = make(map[string]agent.TurnCheckpoint)
		}
		for name, worker := range g.Tails {
			if _, duplicate := r.InProgressAgents[name]; duplicate || worker.Model != g.Model ||
				worker.BaseHistoryLen != len(prefix) || worker.CompletedTurns <= 0 || len(worker.Messages) == 0 {
				return false
			}
			// CacheMarks remain relative to the original full transcript and
			// are applied by agentHooks when the worker actually resumes.
			restoreToolArgs(worker.Messages, r.WorkerToolArgs[name])
			worker.Messages = append(agent.CloneMessagesWithCacheMarks(prefix, nil), worker.Messages...)
			r.InProgressAgents[name] = worker
		}
	}
	return true
}
