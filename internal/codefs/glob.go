package codefs

import (
	pathpkg "path"
	"strings"
)

// MatchGlobSegments matches a slash-separated path against a glob pattern
// supporting "**" across zero or more path segments and path.Match wildcards
// within each segment. Memoization prevents exponential backtracking.
func MatchGlobSegments(pattern, name string) bool {
	rawPP := strings.Split(strings.ReplaceAll(pattern, "\\", "/"), "/")
	pp := make([]string, 0, len(rawPP))
	for _, seg := range rawPP {
		if seg == "**" && len(pp) > 0 && pp[len(pp)-1] == "**" {
			continue
		}
		pp = append(pp, seg)
	}
	np := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	cols := len(np) + 1
	visited := make([]bool, (len(pp)+1)*cols)
	var match func(pi, ni int) bool
	match = func(pi, ni int) bool {
		if pi == len(pp) {
			return ni == len(np)
		}
		idx := pi*cols + ni
		if visited[idx] {
			return false
		}
		visited[idx] = true
		if pp[pi] == "**" {
			if match(pi+1, ni) {
				return true
			}
			if ni < len(np) && match(pi, ni+1) {
				return true
			}
			return false
		}
		if ni == len(np) {
			return false
		}
		ok, err := pathpkg.Match(pp[pi], np[ni])
		return err == nil && ok && match(pi+1, ni+1)
	}
	return match(0, 0)
}
