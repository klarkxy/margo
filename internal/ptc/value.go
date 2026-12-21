package ptc

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"

	"github.com/dop251/goja"
)

// Check nesting before handing JSON to the VM. Use the original parser even
// after a script replaces JSON.parse. No Go map or slice crosses into JS.
func (s *execution) decode(raw json.RawMessage) (goja.Value, string) {
	if len(raw) > maxBytes {
		return nil, "limit"
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	depth := 0
	for {
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "value"
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			depth++
			if depth > maxDepth {
				return nil, "limit"
			}
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
	v, err := s.parse(goja.Undefined(), s.vm.ToValue(string(raw)))
	if err != nil {
		return nil, "value"
	}
	return v, ""
}

// Walk only plain data. Exporting an entire object graph first would let
// repeated references expand beyond the budget before we could reject it.
func (s *execution) encode(v goja.Value) (json.RawMessage, string) {
	var buf bytes.Buffer
	active := make(map[*goja.Object]bool)
	scalar := func(x any) string {
		raw, err := json.Marshal(x)
		if err != nil {
			return "value"
		}
		if len(raw) > maxBytes-buf.Len() {
			return "limit"
		}
		buf.Write(raw)
		return ""
	}
	var visit func(goja.Value) string
	visit = func(v goja.Value) string {
		if buf.Len() >= maxBytes {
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
			if str, ok := v.(goja.String); ok && str.Length() > maxBytes-buf.Len() {
				return "limit"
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
			if n > maxBytes/2 {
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
			for i, k := range obj.Keys() {
				if i > 0 {
					buf.WriteByte(',')
				}
				if len(k) > maxBytes-buf.Len() {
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
		if buf.Len() > maxBytes {
			return "limit"
		}
		return ""
	}
	kind := visit(v)
	return buf.Bytes(), kind
}
