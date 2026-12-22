package ptc

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
)

var ErrBudget = errors.New("batch budget exceeded")
var errBatch = errors.New("invalid batch")

type BatchItem struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

// BatchResult omits data on failure. An explicit JSON null is a success.
type BatchResult struct {
	Data json.RawMessage `json:"data,omitempty"`
}

func batchKind(err error) string {
	if errors.Is(err, ErrBudget) {
		return "limit"
	}
	return "value"
}

// ParseBatch validates the entire snapshot before any read can start.
func ParseBatch(raw json.RawMessage) ([]BatchItem, error) {
	if len(raw) > maxBytes-32 {
		return nil, ErrBudget
	}
	var entries []json.RawMessage
	if jsonv2.Unmarshal(raw, &entries) != nil || entries == nil {
		return nil, errBatch
	}
	if len(entries) > 16 {
		return nil, ErrBudget
	}
	items := make([]BatchItem, len(entries))
	for i, entry := range entries {
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil || len(fields) != 2 || json.Unmarshal(fields["tool"], &items[i].Tool) != nil || !IsReadTool(items[i].Tool) {
			return nil, errBatch
		}
		args := fields["args"]
		if len(args) == 0 || args[0] != '{' {
			return nil, errBatch
		}
		items[i].Args = args
	}
	return items, nil
}

func parseResults(raw json.RawMessage, count int) ([]BatchResult, error) {
	if len(raw) > maxBytes {
		return nil, ErrBudget
	}
	var entries []json.RawMessage
	if jsonv2.Unmarshal(raw, &entries) != nil || entries == nil || len(entries) != count {
		return nil, errBatch
	}
	results := make([]BatchResult, count)
	for i, entry := range entries {
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil || fields == nil || len(fields) > 1 || (len(fields) == 1 && fields["data"] == nil) {
			return nil, errBatch
		}
		results[i].Data = fields["data"]
	}
	return results, nil
}
