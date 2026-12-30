// Package filepeek provides root-confined file peeking and git blob peeking
// helpers for lightweight header/language sniffing.
package filepeek

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/repopath"
)

const (
	// ReadLimit caps the number of bytes read when peeking for the first
	// non-blank line.
	ReadLimit = 64 * 1024
	// GitTimeout bounds git cat-file and backend peek operations.
	GitTimeout = 5 * time.Second
	// EmptyTreeSHA is Git's well-known SHA-1 for an empty tree object.
	EmptyTreeSHA = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

// FirstNonBlankLine returns the first trimmed non-empty line of content after
// stripping any leading UTF-8 BOM.
func FirstNonBlankLine(content string) string {
	content = strings.TrimPrefix(content, "\ufeff")
	for _, line := range strings.Split(content, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// FirstNonBlankLineFromReader reads at most ReadLimit bytes from r, strips any
// leading UTF-8 BOM on the first line, and returns the first trimmed non-empty
// line.
func FirstNonBlankLineFromReader(r io.Reader) string {
	br := bufio.NewReader(io.LimitReader(r, ReadLimit))
	first := true
	for {
		line, err := br.ReadString('\n')
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
		if err != nil {
			return ""
		}
	}
}

// FromRoot peeks the first non-blank line of cleanRel under rootDir.
// It fails closed on empty rootDir, non-regular files, canonicalization errors,
// escaping symlinks, repopath.Denied paths, caller-denied paths, or TOCTOU
// identity mismatches.
func FromRoot(rootDir, cleanRel string, denied func(string) bool) (string, bool) {
	if rootDir == "" {
		return "", false
	}
	f, err := os.OpenInRoot(rootDir, filepath.FromSlash(cleanRel))
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return "", false
	}
	canonRoot, err := pathx.EvalLinks(absRoot)
	if err != nil {
		return "", false
	}
	canonTarget, err := pathx.EvalLinks(filepath.Join(absRoot, filepath.FromSlash(cleanRel)))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(canonRoot, canonTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	slashed := filepath.ToSlash(rel)
	if repopath.Denied(slashed) || (denied != nil && denied(slashed)) {
		return "", false
	}
	targetInfo, err := os.Stat(canonTarget)
	if err != nil || !os.SameFile(info, targetInfo) {
		return "", false
	}
	return FirstNonBlankLineFromReader(f), true
}

// FromGit reads the first non-blank line of ref:cleanRel via
// `git cat-file --batch`, which works across all Git versions without
// `--end-of-options` and passes the spec on stdin instead of CLI flags.
func FromGit(ctx context.Context, dir, ref, cleanRel string) (string, bool) {
	if dir == "" || ref == "" || ref == EmptyTreeSHA || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\r\n\x00") || strings.ContainsAny(cleanRel, "\r\n\x00") {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, GitTimeout)
	defer cancel()

	cmd, err := gitx.Command(callCtx, dir, "cat-file", "--batch")
	if err != nil {
		return "", false
	}
	cmd.Stdin = bytes.NewBufferString(ref + ":" + cleanRel + "\n")
	mp, stdout, err := proc.StartStdoutPipe(callCtx, cmd)
	if err != nil {
		return "", false
	}
	br := bufio.NewReader(stdout)
	header, err := br.ReadString('\n')
	if err != nil {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		return "", false
	}
	header = strings.TrimRight(header, "\r\n")
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		return "", false
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		return "", false
	}
	readCap := min(size, int64(ReadLimit))
	line := FirstNonBlankLineFromReader(io.LimitReader(br, readCap))
	if line != "" || size > int64(ReadLimit) {
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		return line, true
	}
	if err := mp.Wait(); err != nil {
		return "", false
	}
	return line, true
}
