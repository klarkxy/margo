package ptc

import (
	"regexp"
	"strings"
)

// pythonismRules match Python constructs that Starlark does not have. The
// first match wins, so the most common mistakes come first.
var pythonismRules = []struct {
	re   *regexp.Regexp
	hint string
}{
	{regexp.MustCompile("(?m)^[ \t]*import[ \t]"), "Starlark has no import statement. The json module is already predeclared as a global and nothing else can be imported; delete the import line."},
	{regexp.MustCompile("(?m)^[ \t]*from[ \t]+\\S+[ \t]+import[ \t]"), "Starlark has no from ... import statement. The json module is already predeclared as a global and nothing else can be imported; delete the import line."},
	{regexp.MustCompile("(?m)^[ \t]*while[ \t]"), "Starlark has no while loop. Use a for loop over a range or over the collection."},
	{regexp.MustCompile("(?m)^[ \t]*try[ \t]*:"), "Starlark has no try/except. Check the value before using it."},
	{regexp.MustCompile("(?m)^[ \t]*except\\b"), "Starlark has no try/except. Check the value before using it."},
	{regexp.MustCompile("(?m)^[ \t]*class[ \t]"), "Starlark has no classes. Use a dict or a list."},
	{regexp.MustCompile("(?m)(^|[\\s(\\[,=])f[\"']"), "Starlark has no f-strings. Build the text with \"...\".format(...) or with concatenation."},
}

// pythonismHint returns an actionable message when the script uses a Python
// construct Starlark does not have, so the model gets a fix instead of a bare
// parse error. It returns an empty string when nothing looks wrong.
func pythonismHint(code string) string {
	masked := maskLiterals(code)
	for _, rule := range pythonismRules {
		if rule.re.MatchString(masked) {
			return rule.hint
		}
	}
	return ""
}

// maskLiterals replaces the comments and the string literals of the source
// with spaces, so a rule never fires on a word that only appears inside a
// comment or inside a string. The lines and the length of the source are
// kept, so the rules still see the same code. The prefix and the opening
// quote of an f-string stay visible, because that is the construct the rule
// looks for.
func maskLiterals(code string) string {
	out := []byte(code)
	blank := func(from, to int) {
		for i := from; i < to && i < len(out); i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(code); {
		switch c := code[i]; {
		case c == '#':
			end := strings.IndexByte(code[i:], '\n')
			if end < 0 {
				end = len(code)
			} else {
				end += i
			}
			blank(i, end)
			i = end
		case c == '\'' || c == '"':
			prefix := literalPrefixLen(code, i)
			quote := c
			body := i + 1
			end := body
			if strings.HasPrefix(code[i:], strings.Repeat(string(quote), 3)) {
				end = scanTriple(code, i+3, quote)
			} else {
				end = scanString(code, body, quote)
			}
			fstring := prefix > 0 && strings.ContainsRune(code[i-prefix:i], 'f')
			blank(i-prefix, end)
			if fstring {
				out[i-1] = 'f'
				out[i] = quote
			}
			i = end
		default:
			i++
		}
	}
	return string(out)
}

// literalPrefixLen returns the number of prefix letters that belong to the
// string literal that starts at the quote at index i.
func literalPrefixLen(code string, i int) int {
	start := i
	for start > 0 {
		switch code[start-1] {
		case 'r', 'R', 'b', 'B', 'f', 'F', 'u', 'U':
			start--
			continue
		}
		break
	}
	if start < i && start > 0 && isIdentChar(code[start-1]) {
		return 0
	}
	return i - start
}

// isIdentChar reports whether the byte belongs to an identifier.
func isIdentChar(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// scanString returns the index just after the closing quote of a single
// quoted literal whose body starts at start.
func scanString(code string, start int, quote byte) int {
	for i := start; i < len(code); i++ {
		switch code[i] {
		case '\\':
			i++
		case '\n':
			return i
		case quote:
			return i + 1
		}
	}
	return len(code)
}

// scanTriple returns the index just after the closing triple quote of a
// literal whose body starts at start.
func scanTriple(code string, start int, quote byte) int {
	triple := strings.Repeat(string(quote), 3)
	if idx := strings.Index(code[start:], triple); idx >= 0 {
		return start + idx + len(triple)
	}
	return len(code)
}
