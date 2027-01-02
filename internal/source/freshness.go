package source

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
)

type MergeStatus string

const (
	MergeStatusUnknown  MergeStatus = ""
	MergeStatusClean    MergeStatus = "clean"
	MergeStatusZeroDiff MergeStatus = "zero_diff"
	MergeStatusConflict MergeStatus = "conflict"
)

type baseFreshness struct {
	BehindBase      int
	BehindBaseKnown bool
	MergeStatus     MergeStatus
	ConflictFiles   []string
}

func resolveTree(ctx context.Context, dir, rev string) (string, error) {
	out, err := gitRun(ctx, dir, "rev-parse", "--verify", rev+"^{tree}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func gitRunStatus(ctx context.Context, dir string, args ...string) (stdout, stderr string, exitCode int, err error) {
	cmd, err := gitx.Command(ctx, dir, args...)
	if err != nil {
		return "", "", -1, err
	}
	cmd.WaitDelay = gitWaitDelay
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = perf.Run(ctx, cmd)
	if err == nil {
		return outBuf.String(), errBuf.String(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return outBuf.String(), errBuf.String(), exitErr.ExitCode(), err
	}
	return outBuf.String(), errBuf.String(), -1, err
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseMergeTreeOutput(stdout string, exitCode int) (treeOID string, conflicts []string, ok bool) {
	if exitCode != 0 && exitCode != 1 {
		return "", nil, false
	}
	// With -z, git merge-tree --write-tree --name-only --no-messages -z outputs:
	//   exit 0: "<tree-oid>\x00"
	//   exit 1: "<tree-oid>\x00<path1>\x00<path2>\x00\x00" (optional trailing messages)
	// Handle newline fallback too in case a git build omits NUL after the OID.
	var first, rest string
	if idx := strings.IndexByte(stdout, 0); idx >= 0 {
		first = strings.TrimSpace(stdout[:idx])
		rest = stdout[idx+1:]
	} else {
		line, after, _ := strings.Cut(stdout, "\n")
		first = strings.TrimSpace(line)
		rest = after
	}
	if !isHexOID(first) {
		return "", nil, false
	}
	if exitCode == 0 {
		return first, nil, true
	}
	seen := make(map[string]bool)
	if strings.ContainsRune(stdout, '\x00') {
		for _, tok := range strings.Split(rest, "\x00") {
			if tok == "" {
				// Empty record terminates the filename list before informational messages.
				break
			}
			if !seen[tok] {
				seen[tok] = true
				conflicts = append(conflicts, tok)
			}
		}
	} else {
		for _, line := range strings.Split(rest, "\n") {
			line = strings.TrimRight(line, "\r")
			if line == "" {
				break
			}
			if strings.HasPrefix(line, "CONFLICT ") {
				continue
			}
			if !seen[line] {
				seen[line] = true
				conflicts = append(conflicts, line)
			}
		}
	}
	sort.Strings(conflicts)
	return first, conflicts, true
}

func inspectBaseFreshness(ctx context.Context, dir, baseSHA, mergeBase, headSHA string) baseFreshness {
	var res baseFreshness
	if baseSHA == "" || headSHA == "" {
		return res
	}
	if strings.EqualFold(baseSHA, mergeBase) {
		res.BehindBaseKnown = true
		var baseTree, headTree string
		var baseTreeErr, headTreeErr error
		var wg sync.WaitGroup
		wg.Go(func() { baseTree, baseTreeErr = resolveTree(ctx, dir, baseSHA) })
		wg.Go(func() { headTree, headTreeErr = resolveTree(ctx, dir, headSHA) })
		wg.Wait()
		if baseTreeErr == nil && baseTree != "" && headTreeErr == nil && headTree != "" {
			if strings.EqualFold(baseTree, headTree) {
				res.MergeStatus = MergeStatusZeroDiff
			} else {
				res.MergeStatus = MergeStatusClean
			}
		}
		return res
	}
	var (
		baseTree    string
		baseTreeErr error
		countOut    string
		countErr    error
		stdout      string
		exitCode    int
	)
	var wg sync.WaitGroup
	wg.Go(func() { baseTree, baseTreeErr = resolveTree(ctx, dir, baseSHA) })
	wg.Go(func() { countOut, countErr = gitRun(ctx, dir, "rev-list", "--count", headSHA+".."+baseSHA) })
	wg.Go(func() {
		stdout, _, exitCode, _ = gitRunStatus(ctx, dir, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", baseSHA, headSHA)
	})
	wg.Wait()
	if countErr == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(countOut)); convErr == nil && n >= 0 {
			res.BehindBase = n
			res.BehindBaseKnown = true
		}
	}
	if treeOID, conflicts, ok := parseMergeTreeOutput(stdout, exitCode); ok {
		if exitCode == 1 {
			res.MergeStatus = MergeStatusConflict
			res.ConflictFiles = conflicts
			return res
		}
		if baseTreeErr == nil && baseTree != "" && strings.EqualFold(treeOID, baseTree) {
			res.MergeStatus = MergeStatusZeroDiff
			return res
		}
		res.MergeStatus = MergeStatusClean
		return res
	}
	// Clean fallback for older Git versions lacking `merge-tree --write-tree`:
	// detect identical-tree zero-diff cases without failing the review.
	if baseTreeErr == nil && baseTree != "" {
		if headTree, err := resolveTree(ctx, dir, headSHA); err == nil && headTree != "" && strings.EqualFold(baseTree, headTree) {
			res.MergeStatus = MergeStatusZeroDiff
		}
	}
	return res
}

// ChangedFilesBetween returns the sorted list of paths differing between two commits.
func ChangedFilesBetween(ctx context.Context, dir, fromSHA, toSHA string) ([]string, error) {
	if fromSHA == "" || toSHA == "" {
		return nil, nil
	}
	out, err := gitRun(ctx, dir, "diff", "--name-only", "-z", "--no-relative", "--no-ext-diff", "--no-renames", fromSHA, toSHA)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	var paths []string
	for _, p := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths, nil
}
