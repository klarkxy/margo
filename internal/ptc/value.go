package ptc

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dop251/goja"
)

// Check nesting before handing JSON to the VM. Use the original parser even
// after a script replaces JSON.parse. No Go map or slice crosses into JS.
func (s *execution) decode(raw json.RawMessage) (goja.Value, string) {
	if len(raw) > maxBytes {
		return nil, "limit"
	}
	if kind := checkJSONTokens(raw); kind != "" {
		return nil, kind
	}
	v, err := s.parse(goja.Undefined(), s.vm.ToValue(string(raw)))
	if err != nil {
		return nil, "value"
	}
	return v, ""
}

// ValidateStore checks a host write without including its key or value in errors.
func ValidateStore(key string, raw json.RawMessage) error {
	if len(key) == 0 || len(key) > maxStoreKey || !utf8.ValidString(key) {
		return errors.New("invalid store key")
	}
	if len(raw) > maxStoreValue || !utf8.Valid(raw) || !json.Valid(raw) || checkJSONTokens(raw) != "" {
		return errors.New("invalid store value")
	}
	return nil
}

func checkJSONTokens(raw json.RawMessage) string {
	d := jsontext.NewDecoder(bytes.NewReader(raw))
	for {
		token, err := d.ReadToken()
		if err == io.EOF {
			return ""
		}
		if err != nil {
			return "value"
		}
		if d.StackDepth() > maxDepth {
			return "limit"
		}
		if token.Kind() == '0' {
			if _, err := token.Float(); err != nil {
				return "value"
			}
		}
	}
}

// Walk only plain data. Exporting an entire object graph first would let
// repeated references expand beyond the budget before we could reject it.
func (s *execution) encode(v goja.Value, limit int) (json.RawMessage, string) {
	var buf bytes.Buffer
	active := make(map[*goja.Object]bool)
	scalar := func(x any) string {
		raw, err := json.Marshal(x)
		if err != nil {
			return "value"
		}
		if len(raw) > limit-buf.Len() {
			return "limit"
		}
		buf.Write(raw)
		return ""
	}
	var visit func(goja.Value) string
	visit = func(v goja.Value) string {
		if buf.Len() >= limit {
			return "limit"
		}
		if v == nil || goja.IsUndefined(v) {
			return "value"
		}
		if goja.IsNull(v) {
			return scalar(nil)
		}
		obj, ok := v.(*goja.Object)
		if !ok {
			if str, ok := v.(goja.String); ok && str.Length() > limit-buf.Len() {
				return "limit"
			}
			if str, ok := v.(goja.String); ok && !validString(str) {
				return "value"
			}
			switch x := v.Export().(type) {
			case bool, int64, float64, string:
				if _, symbol := v.(*goja.Symbol); symbol {
					return "value"
				}
				return scalar(x)
			}
			return "value"
		}
		if active[obj] {
			return "value"
		}
		if len(active) >= maxDepth {
			return "limit"
		}
		active[obj] = true
		defer delete(active, obj)
		if len(obj.Symbols()) != 0 {
			return "value"
		}
		proto := obj.Prototype()
		switch obj.ClassName() {
		case "Array":
			if proto != s.arrayProto {
				return "value"
			}
			n := obj.Get("length").ToInteger()
			if n > int64(limit)/2 {
				return "limit"
			}
			keys := obj.Keys()
			if int64(len(keys)) != n {
				return "value"
			}
			buf.WriteByte('[')
			for i, k := range keys {
				if k != strconv.Itoa(i) {
					return "value"
				}
				if i > 0 {
					buf.WriteByte(',')
				}
				if kind := visit(obj.Get(k)); kind != "" {
					return kind
				}
			}
			buf.WriteByte(']')
		case "Object":
			if proto != nil && proto != s.objectProto {
				return "value"
			}
			buf.WriteByte('{')
			// Object.Keys converts to Go strings before we can validate UTF-16.
			names, err := s.keys(goja.Undefined(), obj)
			if err != nil {
				return "value"
			}
			keys := names.ToObject(s.vm)
			n := int(keys.Get("length").ToInteger())
			for i := 0; i < n; i++ {
				key := keys.Get(strconv.Itoa(i)).(goja.String)
				if key.Length() > limit-buf.Len() {
					return "limit"
				}
				if !validString(key) {
					return "value"
				}
				k := key.String()
				if i > 0 {
					buf.WriteByte(',')
				}
				if len(k) > limit-buf.Len() {
					return "limit"
				}
				if kind := scalar(k); kind != "" {
					return kind
				}
				buf.WriteByte(':')
				if kind := visit(obj.Get(k)); kind != "" {
					return kind
				}
			}
			buf.WriteByte('}')
		default:
			return "value"
		}
		if buf.Len() > limit {
			return "limit"
		}
		return ""
	}
	kind := visit(v)
	return buf.Bytes(), kind
}

// Go strings would silently replace a lone UTF-16 surrogate with U+FFFD.
func validString(s goja.String) bool {
	for i := 0; i < s.Length(); i++ {
		r := rune(s.CharAt(i))
		if !utf16.IsSurrogate(r) {
			continue
		}
		i++
		if i >= s.Length() || utf16.DecodeRune(r, rune(s.CharAt(i))) == '\uFFFD' {
			return false
		}
	}
	return true
}
