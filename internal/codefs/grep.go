package codefs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// FallbackGrep implements grep over any Backend using FindFiles/FindBaseFiles
// and ReadHead/ReadBase, allowing backends that do not implement Searcher to
// support full grep semantics automatically.
//
// Binary files (FileBlob.Binary == true or content containing a NUL byte) are
// matched against FileBlob.Content when the backend supplies raw bytes and
// reported with Binary: true. Backends that omit Content for binary blobs
// (FileBlob.Binary == true with empty Content) cannot be inspected by
// FallbackGrep and are skipped rather than producing false matches; backends
// requiring binary search without returning raw bytes from ReadHead/ReadBase
// should implement Searcher.
func FallbackGrep(ctx context.Context, b Backend, base bool, req GrepRequest) ([]GrepMatch, error) {
	if b == nil {
		return nil, errors.New("codefs: nil backend")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pattern := req.Pattern
	if req.IgnoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, fmt.Errorf(`invalid regular expression %q: %w (grep uses extended regex; escape literal metacharacters such as \(, \[, \{, \., or \+)`, req.Pattern, err)
	}
	re.Longest()

	glob := req.Glob
	if glob == "" {
		glob = "**/*"
	}
	var rawFiles []string
	if base {
		rawFiles, err = b.FindBaseFiles(ctx, glob)
	} else {
		rawFiles, err = b.FindFiles(ctx, glob)
	}
	if err != nil {
		return nil, err
	}

	files := make([]string, 0, len(rawFiles))
	for _, p := range rawFiles {
		if p == "" {
			continue
		}
		if req.ExcludePath != nil && req.ExcludePath(p) {
			continue
		}
		if req.Glob != "" && !MatchGlobSegments(req.Glob, p) {
			continue
		}
		files = append(files, p)
	}
	slices.Sort(files)
	files = slices.Compact(files)

	ctxLines := max(0, req.Context)
	var matches []GrepMatch
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var blob FileBlob
		if base {
			blob, err = b.ReadBase(ctx, rel)
		} else {
			blob, err = b.ReadHead(ctx, rel)
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}

		isBinary := blob.Binary || strings.IndexByte(blob.Content, 0) >= 0
		if isBinary {
			// When a backend omits raw bytes for binary files (Binary: true,
			// Content: ""), FallbackGrep cannot inspect the payload and skips
			// it to avoid false-positive matches on arbitrary patterns.
			if blob.Content != "" && re.MatchString(blob.Content) {
				switch req.Mode {
				case "files":
					matches = append(matches, GrepMatch{Path: rel, IsHit: true, Binary: true})
				case "count":
					matches = append(matches, GrepMatch{Path: rel, IsHit: true, Binary: true, Count: 1})
				default:
					matches = append(matches, GrepMatch{
						Path:   rel,
						Line:   1,
						Text:   "[binary file matches]",
						IsHit:  true,
						Binary: true,
					})
				}
			}
			continue
		}

		lines := splitLines(blob.Content)
		if len(lines) == 0 {
			continue
		}

		switch req.Mode {
		case "files":
			for _, line := range lines {
				if re.MatchString(line) {
					matches = append(matches, GrepMatch{Path: rel, IsHit: true})
					break
				}
			}
		case "count":
			count := 0
			for _, line := range lines {
				if re.MatchString(line) {
					count++
				}
			}
			if count > 0 {
				matches = append(matches, GrepMatch{Path: rel, IsHit: true, Count: count})
			}
		default:
			type hit struct {
				idx int
				col int
			}
			var hits []hit
			for i, line := range lines {
				if loc := re.FindStringIndex(line); loc != nil {
					hits = append(hits, hit{idx: i, col: loc[0] + 1})
				}
			}
			if len(hits) == 0 {
				continue
			}
			if ctxLines == 0 {
				for _, h := range hits {
					matches = append(matches, GrepMatch{
						Path:   rel,
						Line:   h.idx + 1,
						Column: h.col,
						Text:   lines[h.idx],
						IsHit:  true,
					})
				}
				continue
			}
			hitCols := make(map[int]int, len(hits))
			included := make([]bool, len(lines))
			for _, h := range hits {
				hitCols[h.idx] = h.col
				lo := max(0, h.idx-ctxLines)
				hi := min(len(lines)-1, h.idx+ctxLines)
				for j := lo; j <= hi; j++ {
					included[j] = true
				}
			}
			for i, ok := range included {
				if !ok {
					continue
				}
				if col, isHit := hitCols[i]; isHit {
					matches = append(matches, GrepMatch{
						Path:   rel,
						Line:   i + 1,
						Column: col,
						Text:   lines[i],
						IsHit:  true,
					})
				} else {
					matches = append(matches, GrepMatch{
						Path:  rel,
						Line:  i + 1,
						Text:  lines[i],
						IsHit: false,
					})
				}
			}
		}
	}
	return matches, nil
}

func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n")
}
