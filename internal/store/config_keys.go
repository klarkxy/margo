package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

var errDuplicateConfigKey = errors.New("duplicate config key")

// DuplicateConfigKeyError reports a repeated JSON object key in config.json.
type DuplicateConfigKeyError struct {
	Path string
}

func (e *DuplicateConfigKeyError) Error() string {
	return fmt.Sprintf("%s at %s", errDuplicateConfigKey, e.Path)
}

func (e *DuplicateConfigKeyError) Is(target error) bool {
	return target == errDuplicateConfigKey
}

func foldedMapKey(m map[string]any, canonical string) (string, any, bool) {
	if val, ok := m[canonical]; ok {
		return canonical, val, true
	}
	for k, val := range m {
		if strings.EqualFold(k, canonical) {
			return k, val, true
		}
	}
	return "", nil, false
}

func setFoldedMapKey(m map[string]any, canonical string, val any) {
	for k := range m {
		if k != canonical && strings.EqualFold(k, canonical) {
			delete(m, k)
		}
	}
	m[canonical] = val
}

func deleteFoldedMapKey(m map[string]any, canonical string) {
	for k := range m {
		if strings.EqualFold(k, canonical) {
			delete(m, k)
		}
	}
}

// unmarshalConfigJSON checks keys before decoding can merge or replace them.
func unmarshalConfigJSON(data []byte, dst any) error {
	if err := validateConfigKeys(data); err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}

func validateConfigKeys(data []byte) error {
	// Leave syntax errors to Unmarshal and enforce its nesting limit before
	// recursively walking tokens.
	if json.Valid(data) {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if err := checkConfigKeys(dec, configType, nil); err != nil {
			return err
		}
	}
	return nil
}

func checkConfigKeys(dec *json.Decoder, t reflect.Type, path []string) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch token {
	case json.Delim('{'):
		var fields map[string]reflect.Type
		var mapElem reflect.Type
		if t != nil && t.Kind() == reflect.Struct {
			fields = jsonKeys(t)
		} else if t != nil && t.Kind() == reflect.Map {
			mapElem = t.Elem()
		}
		seen := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return err
			}
			name, child := configJSONField(fields, key.(string))
			part := "." + name
			if mapElem != nil || name == "" || strings.ContainsAny(name, ".[]\"\\") || !strconv.CanBackquote(name) {
				part = fmt.Sprintf("[%q]", name)
			}
			childPath := append(path, part)
			if seen[name] {
				return &DuplicateConfigKeyError{Path: strings.TrimPrefix(strings.Join(childPath, ""), ".")}
			}
			seen[name] = true
			if mapElem != nil {
				child = mapElem
			}
			if err := checkConfigKeys(dec, child, childPath); err != nil {
				return err
			}
		}
	case json.Delim('['):
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for i := 0; dec.More(); i++ {
			if err := checkConfigKeys(dec, elem, append(path, fmt.Sprintf("[%d]", i))); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = dec.Token() // closing delimiter
	return err
}

// Match encoding/json's exact-then-folded lookup for struct fields only.
// Unknown names and map keys (including model IDs) retain their spelling.
func configJSONField(fields map[string]reflect.Type, key string) (string, reflect.Type) {
	if field, ok := fields[key]; ok {
		return key, field
	}
	for name, field := range fields {
		if strings.EqualFold(name, key) {
			return name, field
		}
	}
	return key, nil
}
