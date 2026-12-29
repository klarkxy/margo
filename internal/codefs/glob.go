package codefs

import (
	pathpkg "path"
	"strings"
)

// MatchGlobSegments matches a slash-separated path against a glob pattern
// supporting "**" across zero or more path segments and path.Match wildcards
// within each segment. Backslashes in both inputs are normalized to "/".
func MatchGlobSegments(pattern, name string) bool {
	patSegs := strings.Split(strings.ReplaceAll(pattern, "\\", "/"), "/")
	pathSegs := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	return MatchGlobSegmentSlices(patSegs, pathSegs)
}

// MatchGlobSegmentSlices matches pre-split path segments against pre-split
// glob pattern segments using iterative O(len(patSegs)*len(pathSegs)) dynamic
// programming. "**" matches zero or more segments and other segments use
// path.Match without altering literal characters in either slice.
func MatchGlobSegmentSlices(patSegs, pathSegs []string) bool {
	n := len(pathSegs)
	dp := make([]bool, n+1)
	next := make([]bool, n+1)
	dp[0] = true

	for i, seg := range patSegs {
		if seg == "**" {
			if i > 0 && patSegs[i-1] == "**" {
				continue
			}
			seen := false
			for j := 0; j <= n; j++ {
				if dp[j] {
					seen = true
				}
				next[j] = seen
			}
		} else {
			clear(next)
			for j := 0; j < n; j++ {
				if !dp[j] {
					continue
				}
				if ok, err := pathpkg.Match(seg, pathSegs[j]); err == nil && ok {
					next[j+1] = true
				}
			}
		}
		dp, next = next, dp
	}
	return dp[n]
}
