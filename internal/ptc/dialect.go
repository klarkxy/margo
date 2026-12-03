package ptc

import "regexp"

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
	for _, rule := range pythonismRules {
		if rule.re.MatchString(code) {
			return rule.hint
		}
	}
	return ""
}
