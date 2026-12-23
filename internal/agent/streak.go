package agent

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"

	"github.com/klarkxy/margo/internal/layerfs"
)

// toolFailureStreak tracks consecutive non-exploratory failure rounds per tool
// name within a single agent run and escalates guidance so the model stops
// looping on broken tool calls.
type toolFailureStreak struct {
	counts map[string]int
}

func newToolFailureStreak(initial map[string]int) *toolFailureStreak {
	counts := map[string]int{}
	for k, v := range initial {
		if v > 0 {
			counts[k] = v
		}
	}
	return &toolFailureStreak{counts: counts}
}

func (s *toolFailureStreak) record(toolName string) int {
	if s.counts == nil {
		s.counts = map[string]int{}
	}
	s.counts[toolName]++
	return s.counts[toolName]
}

func (s *toolFailureStreak) reset(toolName string) {
	if s == nil {
		return
	}
	delete(s.counts, toolName)
}

func (s *toolFailureStreak) clone() map[string]int {
	if s == nil || len(s.counts) == 0 {
		return nil
	}
	return maps.Clone(s.counts)
}

func formatFailureEscalation(toolName string, count int, errMsg string) string {
	switch {
	case count <= 1:
		return errMsg
	case count == 2:
		return fmt.Sprintf(
			"%s\nWarning: this is the 2nd consecutive failure calling %s. Fix your arguments or approach before retrying, or move on if this call is unnecessary.",
			errMsg, toolName,
		)
	default:
		return fmt.Sprintf(
			"%s\n%s has failed %d consecutive times in this run. Stop retrying this failing call and move on to other work or give your final reply.",
			errMsg, toolName, count,
		)
	}
}

// isExploratoryNotFoundError reports whether a tool execution error reflects an
// ordinary exploratory miss (missing file/path or empty search result) rather
// than a broken tool call (invalid JSON/schema/regex, denied path, or runtime
// error). Exploratory misses must not increment the failure streak.
func isExploratoryNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound") {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"no such file or directory",
		"cannot find the file specified",
		"cannot find the path specified",
		"does not exist in ",
		"no such path ",
		"cannot stat path ",
		"exists on disk, but not in ",
		"missing from the reviewed head",
		"file not found",
		"path not found",
		"not found in diff",
		"no diff for ",
		"no matches",
		"no matching files",
	} {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}
