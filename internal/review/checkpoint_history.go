package review

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

// This is an additive checkpoint field. All entries left in in_progress_agents
// retain their full histories. Older readers can reuse completed work and
// restart the workers they don't recognize without ever resuming a bare tail.
type checkpointRecord struct {
	Checkpoint
	Shared []checkpointHistory `json:"shared_histories,omitempty"`
}

type checkpointHistory struct {
	Model    string                          `json:"model"`
	Survey   bool                            `json:"survey,omitempty"`
	Messages []llm.Message                   `json:"messages,omitempty"`
	Tails    map[string]agent.TurnCheckpoint `json:"tails"`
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
	if len(cp.InProgressAgents) == 0 {
		return json.Marshal(cp)
	}
	record := checkpointRecord{Checkpoint: *cp}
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
			return g.Model == worker.Model && len(g.Messages) == n && reflect.DeepEqual(g.Messages, prefix)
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
		for name := range g.Tails {
			delete(record.InProgressAgents, name)
		}
		record.Shared = append(record.Shared, g)
	}
	return json.Marshal(&record)
}

func (r *checkpointRecord) restoreHistories() bool {
	for _, g := range r.Shared {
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
			worker.Messages = append(agent.CloneMessagesWithCacheMarks(prefix, nil), worker.Messages...)
			r.InProgressAgents[name] = worker
		}
	}
	return true
}
