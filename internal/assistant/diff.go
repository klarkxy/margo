package assistant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/klarkxy/margo/internal/store"
)

func cloneConfig(cfg store.Config) store.Config {
	data, err := json.Marshal(cfg)
	if err != nil {
		return cfg
	}
	var out store.Config
	if err := json.Unmarshal(data, &out); err != nil {
		return cfg
	}
	return out
}

func affectsScope(base, next store.Config) bool {
	return !slices.Equal(base.Watch.Owners, next.Watch.Owners) ||
		base.Watch.IncludeForks != next.Watch.IncludeForks ||
		base.Watch.AutoPost != next.Watch.AutoPost ||
		!reflect.DeepEqual(base.Repos, next.Repos) ||
		!reflect.DeepEqual(store.EffectiveRoutes(base), store.EffectiveRoutes(next)) ||
		store.AutoPostMayExpand(base, next)
}

// ConfigChanges compares settings from the assistant or the desktop editor.
func ConfigChanges(a, b store.Config) []FieldChange { return diffConfigs(a, b) }

// diffConfigs follows the persisted field names. In particular a rule
// edit, reorder or explicit default is significant even if every list
// keeps the same length. Retain number precision for token budgets.
func diffConfigs(a, b store.Config) []FieldChange {
	var out []FieldChange
	var compare func(string, any, any)
	compare = func(path string, before, after any) {
		if reflect.DeepEqual(before, after) {
			return
		}
		l, lObj := before.(map[string]any)
		r, rObj := after.(map[string]any)
		if lObj || rObj {
			keys := slices.AppendSeq(slices.Collect(maps.Keys(l)), maps.Keys(r))
			slices.Sort(keys)
			for _, k := range slices.Compact(keys) {
				field := k
				if path != "" {
					field = path + "." + k
				}
				compare(field, l[k], r[k])
			}
			return
		}
		if path == "routes" || path == "people" {
			left, _ := before.([]any)
			right, _ := after.([]any)
			for i := 0; i < max(len(left), len(right)); i++ {
				var x, y any
				if i < len(left) {
					x = left[i]
				}
				if i < len(right) {
					y = right[i]
				}
				compare(fmt.Sprintf("%s[%d]", path, i+1), x, y)
			}
			return
		}
		out = append(out, FieldChange{Field: path, Before: changeValue(before), After: changeValue(after)})
	}
	compare("", configFields(a), configFields(b))
	return out
}

func configFields(cfg store.Config) map[string]any {
	repos := cfg.Repos
	cfg.Repos = nil
	data, _ := json.Marshal(cfg)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var fields map[string]any
	_ = dec.Decode(&fields)
	for _, repo := range repos {
		// One row per repository rather than a cascade of array index
		// changes on insertion. Include every override, including globs.
		row, _ := json.Marshal(repo)
		fields["repo:"+repo.Name] = json.RawMessage(row)
	}
	return fields
}

func changeValue(v any) string {
	switch val := v.(type) {
	case nil:
		return "—"
	case string:
		if val == "" {
			return "—"
		}
		return val
	default:
		data, _ := json.Marshal(v)
		return string(data)
	}
}
