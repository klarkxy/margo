package agent

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

func compactOutput(s string, budget int) string {
	if budget <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= budget {
		return s
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 0 && len(trimmed) <= ProgramOutputCap && strings.ContainsRune(`[{"`, rune(trimmed[0])) && json.Valid([]byte(trimmed)) {
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		remaining := 100000
		if root := readCompactValue(dec, 0, &remaining); root != nil {
			for _, limits := range []compactLimits{
				{len(s), len(s), len(s), 64},
				{max(256, budget/2), len(s), len(s), 64},
				{256, len(s), len(s), 64}, {64, len(s), len(s), 64},
				{16, len(s), len(s), 64},
				{64, 8, len(s), 64}, {64, 2, len(s), 64},
				{64, 2, 8, 64}, {64, 1, 2, 64},
				{32, 1, 1, 8}, {16, 1, 1, 4}, {8, 1, 1, 2}, {3, 1, 1, 1},
			} {
				var out strings.Builder
				root.write(&out, limits, budget)
				if out.Len() <= budget {
					return out.String()
				}
			}
		}
		if remaining == 0 {
			return compactText(trimmed, budget)
		}
		if budget >= 5 {
			return `"…"`
		}
		if budget >= 2 {
			return trimmed[:1] + string(trimmed[len(trimmed)-1])
		}
		return ""
	}
	return compactText(s, budget)
}

func compactText(s string, budget int) string {
	if len(s) <= budget {
		return s
	}
	const gap = "…"
	if budget < len(gap) {
		return s[:trimIncompleteUTF8(s, budget)]
	}
	space := budget - len(gap)
	head := trimIncompleteUTF8(s, (space+1)/2)
	tail := len(s) - (space - head)
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + gap + s[tail:]
}

// Keep members in wire order, including repeated keys. The decoder uses
// json.Number so rendering a preview never rounds a numeric identifier.
type compactValue struct {
	key      string
	token    json.Token
	children []*compactValue
}

func readCompactValue(dec *json.Decoder, depth int, remaining *int) *compactValue {
	if *remaining == 0 {
		return nil
	}
	*remaining--
	if depth == 64 {
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return nil
		}
		return &compactValue{token: "…"}
	}
	token, err := dec.Token()
	if err != nil {
		return nil
	}
	v := &compactValue{token: token}
	delim, container := token.(json.Delim)
	if !container {
		return v
	}
	for dec.More() {
		var key string
		if delim == '{' {
			k, _ := dec.Token()
			key = k.(string)
		}
		child := readCompactValue(dec, depth+1, remaining)
		if child == nil {
			return nil
		}
		child.key = key
		v.children = append(v.children, child)
	}
	_, _ = dec.Token()
	return v
}

type compactLimits struct {
	text, arrayEnds, objectEnds, depth int
}

func (v *compactValue) write(out *strings.Builder, limits compactLimits, budget int) {
	delim, container := v.token.(json.Delim)
	if !container {
		value := v.token
		if s, ok := value.(string); ok {
			if len(s) > 64 || limits.text < 16 {
				value = compactText(s, limits.text)
			}
		}
		data, _ := json.Marshal(value)
		out.Write(data)
		return
	}
	if limits.depth == 0 {
		out.WriteString(`"…"`)
		return
	}
	limits.depth--
	ends, close := limits.arrayEnds, ']'
	if delim == '{' {
		ends, close = limits.objectEnds, '}'
	}
	out.WriteRune(rune(delim))
	n := len(v.children)
	for i := 0; i < n; i++ {
		if out.Len() > budget {
			return
		}
		if i > 0 {
			out.WriteByte(',')
		}
		if i == ends && n > 2*ends {
			if delim == '{' {
				out.WriteString(`"…":`)
			}
			out.WriteString(`"…",`)
			i = n - ends
		}
		child := v.children[i]
		if delim == '{' {
			key, _ := json.Marshal(child.key)
			out.Write(key)
			out.WriteByte(':')
		}
		child.write(out, limits, budget)
	}
	out.WriteRune(close)
}
