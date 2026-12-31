package structured

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

func Validate(data json.RawMessage, schema json.RawMessage) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("arguments are not valid JSON: %v", err)
	}
	var s any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("tool schema is invalid: %v", err)
	}
	return validateValue(value, s, "$")
}

// ValidationError exposes the schema path separately from the diagnostic.
// Property names come from the schema, never from untrusted extra fields.
type ValidationError struct {
	Path string
	Err  error
}

func (e *ValidationError) Error() string { return e.Err.Error() }
func (e *ValidationError) Unwrap() error { return e.Err }

func validateValue(value any, schema any, path string) (err error) {
	defer func() {
		if err != nil {
			if _, wrapped := err.(*ValidationError); !wrapped {
				err = &ValidationError{Path: path, Err: err}
			}
		}
	}()
	m, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	if enums, ok := m["enum"].([]any); ok {
		matched := false
		for _, item := range enums {
			if fmt.Sprint(item) == fmt.Sprint(value) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s must be one of %v", path, enums)
		}
	}
	if typ, _ := m["type"].(string); typ != "" {
		switch typ {
		case "object":
			obj, ok := value.(map[string]any)
			if !ok {
				return fmt.Errorf("%s must be an object", path)
			}
			for _, req := range stringSlice(m["required"]) {
				if _, ok := obj[req]; !ok {
					return &ValidationError{Path: path + "." + req, Err: fmt.Errorf("%s.%s is required", path, req)}
				}
			}
			if props, ok := m["properties"].(map[string]any); ok {
				for _, key := range slices.Sorted(maps.Keys(props)) {
					sub := props[key]
					if v, ok := obj[key]; ok {
						if err := validateValue(v, sub, path+"."+key); err != nil {
							return err
						}
					}
				}
			}
		case "array":
			arr, ok := value.([]any)
			if !ok {
				return fmt.Errorf("%s must be an array", path)
			}
			if minItems, ok := m["minItems"].(float64); ok && float64(len(arr)) < minItems {
				return fmt.Errorf("%s must have at least %s items", path, trimNumber(minItems))
			}
			if maxItems, ok := m["maxItems"].(float64); ok && float64(len(arr)) > maxItems {
				return fmt.Errorf("%s must have at most %s items", path, trimNumber(maxItems))
			}
			if items, ok := m["items"]; ok {
				for i, item := range arr {
					if err := validateValue(item, items, fmt.Sprintf("%s[%d]", path, i)); err != nil {
						return err
					}
				}
			}
		case "string":
			if _, ok := value.(string); !ok {
				return fmt.Errorf("%s must be a string", path)
			}
		case "integer":
			n, ok := asInt64(value)
			if !ok {
				return fmt.Errorf("%s must be an integer", path)
			}
			if min, ok := m["minimum"].(float64); ok && belowMinInt64(n, min) {
				return fmt.Errorf("%s must be at least %v", path, trimNumber(min))
			}
		case "boolean":
			if _, ok := value.(bool); !ok {
				return fmt.Errorf("%s must be a boolean", path)
			}
		}
	}
	return nil
}

func stringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func trimNumber(n float64) string {
	s := fmt.Sprintf("%v", n)
	return strings.TrimSuffix(s, ".0")
}

func asInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int64:
		return v, true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		s := string(v)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != float64(int64(f)) {
			return 0, false
		}
		return int64(f), true
	default:
		return 0, false
	}
}

func belowMinInt64(n int64, min float64) bool {
	if math.IsNaN(min) || math.IsInf(min, -1) {
		return false
	}
	if math.IsInf(min, 1) {
		return true
	}
	if min == math.Trunc(min) && min >= math.MinInt64 && min < float64(math.MaxInt64) {
		return n < int64(min)
	}
	return float64(n) < min
}
