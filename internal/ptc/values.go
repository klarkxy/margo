package ptc

import (
	"fmt"

	starlarkjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// maxValueDepth bounds how deeply a script may nest containers before the
// value is formatted or encoded. Starlark's own String, Repr and json encoder
// recurse without a depth limit, and a Go stack overflow is a fatal runtime
// throw that no recover can catch, so every path that formats a value checks
// the depth first.
const maxValueDepth = 64

// maxValueNodes bounds how many containers one check visits, so a value that
// shares subtrees cannot make the check itself run for a long time.
const maxValueNodes = 200000

// checkValue reports an error when the value contains a cycle or nests deeper
// than maxValueDepth.
func checkValue(value starlark.Value) error {
	path := map[starlark.Value]bool{}
	budget := maxValueNodes
	var walk func(v starlark.Value, depth int) error
	walk = func(v starlark.Value, depth int) error {
		if depth > maxValueDepth {
			return fmt.Errorf("value nests deeper than %d levels", maxValueDepth)
		}
		switch t := v.(type) {
		case *starlark.List:
			if path[t] {
				return fmt.Errorf("value contains a cycle")
			}
			if budget--; budget < 0 {
				return fmt.Errorf("value holds more than %d containers", maxValueNodes)
			}
			path[t] = true
			defer delete(path, t)
			for i := 0; i < t.Len(); i++ {
				if err := walk(t.Index(i), depth+1); err != nil {
					return err
				}
			}
		case starlark.Tuple:
			for _, item := range t {
				if err := walk(item, depth+1); err != nil {
					return err
				}
			}
		case *starlark.Dict:
			if path[t] {
				return fmt.Errorf("value contains a cycle")
			}
			if budget--; budget < 0 {
				return fmt.Errorf("value holds more than %d containers", maxValueNodes)
			}
			path[t] = true
			defer delete(path, t)
			for _, item := range t.Items() {
				if err := walk(item[0], depth+1); err != nil {
					return err
				}
				if err := walk(item[1], depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(value, 0)
}

// safeString formats a value for a log record or an error message without
// risking a stack overflow.
func safeString(value starlark.Value) string {
	if err := checkValue(value); err != nil {
		return "<" + value.Type() + ": " + err.Error() + ">"
	}
	return value.String()
}

// checkJSONDepth reports an error when a JSON text nests deeper than
// maxValueDepth, so decoding it cannot recurse without bound.
func checkJSONDepth(text string) error {
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '[' || c == '{':
			depth++
			if depth > maxValueDepth {
				return fmt.Errorf("text nests deeper than %d levels", maxValueDepth)
			}
		case c == ']' || c == '}':
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

// guardedJSON returns the json module with encode, encode_indent, decode and
// indent wrapped, so a cyclic or very deep value is reported as an error
// instead of overflowing the stack inside the library.
func guardedJSON() starlark.Value {
	call := func(thread *starlark.Thread, name string, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		fn, err := starlarkjson.Module.Attr(name)
		if err != nil || fn == nil {
			return nil, fmt.Errorf("json: no such function %q", name)
		}
		return starlark.Call(thread, fn, args, kwargs)
	}
	guardValue := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) > 0 {
				if err := checkValue(args[0]); err != nil {
					return nil, fmt.Errorf("json.%s: %v", name, err)
				}
			}
			return call(thread, name, args, kwargs)
		})
	}
	guardText := func(name string) *starlark.Builtin {
		return starlark.NewBuiltin(name, func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
			if len(args) > 0 {
				if text, ok := starlark.AsString(args[0]); ok {
					if err := checkJSONDepth(text); err != nil {
						return nil, fmt.Errorf("json.%s: %v", name, err)
					}
				}
			}
			return call(thread, name, args, kwargs)
		})
	}
	return &starlarkstruct.Module{
		Name: "json",
		Members: starlark.StringDict{
			"encode":        guardValue("encode"),
			"encode_indent": guardValue("encode_indent"),
			"decode":        guardText("decode"),
			"indent":        guardText("indent"),
		},
	}
}

// guardedFormat returns str or repr with a depth check in front of the
// library implementation.
func guardedFormat(name string) *starlark.Builtin {
	return starlark.NewBuiltin(name, func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		for _, arg := range args {
			if err := checkValue(arg); err != nil {
				return nil, fmt.Errorf("%s: %v", name, err)
			}
		}
		fn, ok := starlark.Universe[name]
		if !ok {
			return nil, fmt.Errorf("%s is not available", name)
		}
		return starlark.Call(thread, fn, args, kwargs)
	})
}

// printBuiltin returns print with a depth check in front of the library
// implementation. The thread's print handler appends the text to the result,
// the same way emit does.
func (r *run) printBuiltin() *starlark.Builtin {
	return starlark.NewBuiltin("print", func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		for _, arg := range args {
			if err := checkValue(arg); err != nil {
				return nil, fmt.Errorf("print: %v", err)
			}
		}
		fn, ok := starlark.Universe["print"]
		if !ok {
			return nil, fmt.Errorf("print is not available")
		}
		return starlark.Call(thread, fn, args, kwargs)
	})
}
