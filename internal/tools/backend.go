package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/pathx"
)

type FileBlob = codefs.FileBlob
type GrepRequest = codefs.GrepRequest
type GrepMatch = codefs.GrepMatch

const (
	sniffReadLimit = 64 * 1024
	sniffTimeout   = 5 * time.Second
	emptyTreeSHA   = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

type sensitiveRebinder interface {
	withSensitive(paths []string) codefs.Backend
}

type baseCachePreloader interface {
	preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error
}

type pinnedGitProvider interface {
	pinnedGitRepo() (gitDir, headSHA, baseSHA string)
}

func (env Env) backend() codefs.Backend {
	if env.FS != nil {
		if len(env.SensitivePaths) > 0 {
			if rb, ok := env.FS.(sensitiveRebinder); ok {
				return rb.withSensitive(env.SensitivePaths)
			}
		}
		return env.FS
	}
	return &localBackend{env: env.withSensitivePaths()}
}

type headNotFoundError struct {
	msg string
}

func (e headNotFoundError) Error() string        { return e.msg }
func (e headNotFoundError) Is(target error) bool { return target == os.ErrNotExist }

// localBackend reads head files from the local filesystem (live working tree
// or detached git worktree) and base/history data from Git.
type localBackend struct {
	env       Env
	mu        sync.Mutex
	baseCache map[string]FileBlob
}

var (
	_ codefs.Backend         = (*localBackend)(nil)
	_ codefs.Searcher        = (*localBackend)(nil)
	_ codefs.HistoryProvider = (*localBackend)(nil)
	_ codefs.Preloader       = (*localBackend)(nil)
	_ codefs.QuickPeeker     = (*localBackend)(nil)
	_ sensitiveRebinder      = (*localBackend)(nil)
	_ baseCachePreloader     = (*localBackend)(nil)
)

// NewLocalBackend constructs a local filesystem backend rooted at repoDir.
// When worktree is true, the backend represents a live working tree (IsFrozen == false).
func NewLocalBackend(repoDir, mainDir, base string, worktree bool, sensitive []string) codefs.Backend {
	env := Env{
		RepoDir:        repoDir,
		MainDir:        mainDir,
		Base:           base,
		Worktree:       worktree,
		SensitivePaths: slices.Clone(sensitive),
	}.withSensitivePaths()
	return &localBackend{env: env}
}

func (b *localBackend) Name() string { return "local" }

func (b *localBackend) Identity() codefs.Identity {
	return codefs.Identity{
		Backend: "local",
		Root:    b.env.RepoDir,
		Base:    b.env.Base,
	}
}

func (b *localBackend) IsFrozen() bool { return !b.env.Worktree }

func (b *localBackend) withSensitive(paths []string) codefs.Backend {
	if slices.Equal(b.env.SensitivePaths, paths) {
		return b
	}
	env := b.env
	env.SensitivePaths = slices.Clone(paths)
	env.sensitive = nil
	env = env.withSensitivePaths()
	return &localBackend{env: env}
}

func (b *localBackend) getPreloadedBase(rel string) (FileBlob, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.baseCache == nil {
		return FileBlob{}, false
	}
	blob, ok := b.baseCache[rel]
	return blob, ok
}

func (b *localBackend) putPreloadedBase(rel string, blob FileBlob) {
	b.mu.Lock()
	if b.baseCache == nil {
		b.baseCache = map[string]FileBlob{}
	}
	b.baseCache[rel] = blob
	b.mu.Unlock()
}

func (b *localBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return b.preloadBaseInto(ctx, nil, rels)
}

func (b *localBackend) preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error {
	if b.env.Base == "" || b.env.RepoDir == "" {
		return nil
	}
	var allowed []string
	var errs map[string]error
	for _, rel := range rels {
		clean, err := b.env.cleanRel(rel)
		if err != nil {
			if errs == nil {
				errs = map[string]error{}
			}
			errs[rel] = err
			continue
		}
		allowed = append(allowed, clean)
	}
	if len(allowed) == 0 {
		return errs
	}
	preErrs := preloadGitBase(ctx, b.env.RepoDir, b.env.Base, allowed, false, cache, b.putPreloadedBase)
	if len(errs) == 0 {
		return preErrs
	}
	for k, v := range preErrs {
		errs[k] = v
	}
	return errs
}

func (b *localBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if b.env.Base == "" {
		return FileBlob{}, fmt.Errorf("no base version is available")
	}
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return FileBlob{}, err
	}
	if blob, ok := b.getPreloadedBase(clean); ok {
		return blob, nil
	}
	out, err := b.env.git(ctx, b.env.RepoDir, "show", b.env.Base+":"+clean)
	var ge *gitError
	if errors.As(err, &ge) {
		return FileBlob{}, fmt.Errorf("read base %s: %s", clean, ge.Output)
	}
	return FileBlob{Content: out, Size: int64(len(out))}, err
}

func (b *localBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	root, err := fileRoot(b.env.RepoDir)
	if err != nil {
		return FileBlob{}, err
	}
	path, err := b.env.secureJoin(root, rel)
	if err != nil {
		return FileBlob{}, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) && b.env.canFallbackDependency(rel) {
		blobs, treeErr := b.env.baseDependencyBlobs(ctx, rel, false)
		if treeErr != nil {
			return FileBlob{}, treeErr
		}
		if len(blobs) == 1 && blobs[0].path == rel {
			content, err := b.env.git(ctx, b.env.RepoDir, "cat-file", "blob", blobs[0].oid)
			if err != nil {
				return FileBlob{}, err
			}
			if strings.IndexByte(content, 0) >= 0 {
				return FileBlob{Size: int64(len(content)), Binary: true, FromBase: true}, nil
			}
			return FileBlob{Content: content, Size: int64(len(content)), FromBase: true}, nil
		}
	}
	if err != nil {
		msg := fmt.Sprintf("read %s: %s", rel, b.env.sanitize(err.Error()))
		if os.IsNotExist(err) {
			return FileBlob{}, headNotFoundError{msg: msg}
		}
		return FileBlob{}, errors.New(msg)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return FileBlob{Size: int64(len(data)), Binary: true}, nil
	}
	return FileBlob{Content: string(data), Size: int64(len(data))}, nil
}

func (b *localBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	return gitHistory(ctx, b.env, "", rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
}

func (b *localBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	return gitHistory(ctx, b.env, "", rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
}

func (b *localBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	out, err := b.env.git(ctx, b.env.RepoDir, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+glob)
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), err
}

func (b *localBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	args := []string{"-c", "core.quotePath=false", "-c", "color.ui=false", "-c", "color.grep=false", "grep", "--no-color", "-n", "-E"}
	if o.IgnoreCase {
		args = append(args, "-i")
	}
	if o.Context > 0 {
		args = append(args, "-C", strconv.Itoa(o.Context))
	}
	switch o.Mode {
	case "files":
		args = append(args, "-l")
	case "count":
		args = append(args, "-c")
	default:
		args = append(args, "--column")
	}
	if b.env.Worktree {
		args = append(args, "--untracked")
	}
	args = append(args, "-e", o.Pattern, "--")
	if o.Glob != "" {
		args = append(args, ":(glob)"+o.Glob)
	}
	for _, path := range b.env.SensitivePaths {
		args = append(args, ":(exclude,literal,icase)"+path)
	}
	out, err := b.env.git(ctx, b.env.RepoDir, args...)
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) || ge.ExitCode != 1 {
			return nil, formatGrepError(err, o.Pattern)
		}
		out = ""
	}
	var matches []GrepMatch
	switch o.Mode {
	case "files":
		for _, p := range splitLines(out) {
			matches = append(matches, GrepMatch{Path: p, IsHit: true})
		}
	case "count":
		for _, c := range parseGrepCounts(out) {
			matches = append(matches, GrepMatch{Path: c.path, IsHit: true, Count: c.count})
		}
	default:
		entries, ambiguous := parseGrepContent(out, nil)
		if ambiguous {
			entries, _ = parseGrepContent(out, b.knownPaths(ctx, o.Glob))
		}
		for _, e := range entries {
			matches = append(matches, GrepMatch{Path: e.path, Line: e.line, Column: e.column, Text: e.text, Binary: e.binary, IsHit: e.match})
		}
	}
	return matches, nil
}

func (b *localBackend) knownPaths(ctx context.Context, glob string) map[string]bool {
	args := []string{"ls-files", "--cached", "--others", "--exclude-standard"}
	if glob != "" {
		args = append(args, "--", ":(glob)"+glob)
	}
	out, err := b.env.git(ctx, b.env.RepoDir, append([]string{"-c", "core.quotePath=false"}, args...)...)
	if err != nil {
		return nil
	}
	known := map[string]bool{}
	for _, p := range splitLines(out) {
		known[p] = true
	}
	return known
}

func (b *localBackend) PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool) {
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return "", false
	}
	if base {
		gitDir := b.env.MainDir
		if gitDir == "" {
			gitDir = b.env.RepoDir
		}
		return peekFromGit(ctx, gitDir, b.env.Base, clean)
	}
	return peekFromRoot(b.env, b.env.RepoDir, clean)
}

// gitTreeBackend reads committed head and base trees directly from Git object
// storage without a checked-out worktree on disk.
type gitTreeBackend struct {
	env       Env
	headSHA   string
	mu        sync.Mutex
	baseCache map[string]FileBlob
}

var (
	_ codefs.Backend         = (*gitTreeBackend)(nil)
	_ codefs.Searcher        = (*gitTreeBackend)(nil)
	_ codefs.HistoryProvider = (*gitTreeBackend)(nil)
	_ codefs.Preloader       = (*gitTreeBackend)(nil)
	_ codefs.QuickPeeker     = (*gitTreeBackend)(nil)
	_ sensitiveRebinder      = (*gitTreeBackend)(nil)
	_ baseCachePreloader     = (*gitTreeBackend)(nil)
	_ pinnedGitProvider      = (*gitTreeBackend)(nil)
)

// NewGitTreeBackend constructs a zero-disk Git object tree backend for
// committed reviews at baseSHA..headSHA inside gitDir.
func NewGitTreeBackend(gitDir, baseSHA, headSHA string, sensitive []string) codefs.Backend {
	env := Env{
		RepoDir:        gitDir,
		MainDir:        gitDir,
		Base:           baseSHA,
		Worktree:       false,
		SensitivePaths: slices.Clone(sensitive),
	}.withSensitivePaths()
	return &gitTreeBackend{env: env, headSHA: headSHA}
}

func (b *gitTreeBackend) Name() string { return "git-tree" }

func (b *gitTreeBackend) Identity() codefs.Identity {
	return codefs.Identity{
		Backend: "git-tree",
		Root:    b.env.RepoDir,
		Base:    b.env.Base,
		Head:    b.headSHA,
	}
}

func (b *gitTreeBackend) IsFrozen() bool { return true }

func (b *gitTreeBackend) pinnedGitRepo() (string, string, string) {
	return b.env.RepoDir, b.headSHA, b.env.Base
}

func (b *gitTreeBackend) withSensitive(paths []string) codefs.Backend {
	if slices.Equal(b.env.SensitivePaths, paths) {
		return b
	}
	env := b.env
	env.SensitivePaths = slices.Clone(paths)
	env.sensitive = nil
	env = env.withSensitivePaths()
	return &gitTreeBackend{env: env, headSHA: b.headSHA}
}

func (b *gitTreeBackend) getPreloadedBase(rel string) (FileBlob, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.baseCache == nil {
		return FileBlob{}, false
	}
	blob, ok := b.baseCache[rel]
	return blob, ok
}

func (b *gitTreeBackend) putPreloadedBase(rel string, blob FileBlob) {
	b.mu.Lock()
	if b.baseCache == nil {
		b.baseCache = map[string]FileBlob{}
	}
	b.baseCache[rel] = blob
	b.mu.Unlock()
}

func (b *gitTreeBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return b.preloadBaseInto(ctx, nil, rels)
}

func (b *gitTreeBackend) preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error {
	if b.env.Base == "" || b.env.RepoDir == "" {
		return nil
	}
	blobs, err := b.env.treeBlobs(ctx, b.env.Base, false, rels...)
	if err != nil || len(blobs) != len(rels) {
		return nil
	}
	return preloadGitBase(ctx, b.env.RepoDir, b.env.Base, rels, true, cache, b.putPreloadedBase)
}

func (b *gitTreeBackend) gitBlob(ctx context.Context, rev, rel string, isBase bool) (FileBlob, error) {
	if rev == "" {
		if isBase {
			return FileBlob{}, fmt.Errorf("no base version is available")
		}
		return FileBlob{}, headNotFoundError{msg: fmt.Sprintf("read %s: no revision available", rel)}
	}
	files, err := b.env.treeBlobs(ctx, rev, false, rel)
	if err != nil {
		return FileBlob{}, err
	}
	if len(files) != 1 || files[0].path != rel {
		if isBase {
			return FileBlob{}, fmt.Errorf("read base %s: %w", rel, os.ErrNotExist)
		}
		return FileBlob{}, headNotFoundError{msg: fmt.Sprintf("read %s: %s", rel, os.ErrNotExist)}
	}
	data, err := b.env.git(ctx, b.env.RepoDir, "cat-file", "blob", files[0].oid)
	if err != nil {
		return FileBlob{}, err
	}
	blob := FileBlob{Size: int64(len(data)), Binary: strings.IndexByte(data, 0) >= 0 || !utf8.ValidString(data)}
	if !blob.Binary {
		blob.Content = data
	}
	return blob, nil
}

func (b *gitTreeBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	if _, err := b.env.cleanRel(rel); err != nil {
		return FileBlob{}, err
	}
	blob, err := b.gitBlob(ctx, b.headSHA, rel, false)
	if errors.Is(err, os.ErrNotExist) && b.env.canFallbackDependency(rel) {
		baseBlob, baseErr := b.gitBlob(ctx, b.env.Base, rel, true)
		if baseErr == nil {
			baseBlob.FromBase = true
			return baseBlob, nil
		}
	}
	return blob, err
}

func (b *gitTreeBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if b.env.Base == "" {
		return FileBlob{}, fmt.Errorf("no base version is available")
	}
	if _, err := b.env.cleanRel(rel); err != nil {
		return FileBlob{}, err
	}
	if blob, ok := b.getPreloadedBase(rel); ok {
		return blob, nil
	}
	return b.gitBlob(ctx, b.env.Base, rel, true)
}

func (b *gitTreeBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	if b.headSHA == "" {
		return nil, fmt.Errorf("no head revision is available")
	}
	blobs, err := b.env.treeBlobs(ctx, b.headSHA, true)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, blob := range blobs {
		if matchGlobSegments(glob, blob.path) {
			files = append(files, blob.path)
		}
	}
	return files, nil
}

func (b *gitTreeBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	return findGitTreeFiles(ctx, b.env, b.env.Base, glob)
}

func (b *gitTreeBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if b.headSHA == "" {
		return nil, fmt.Errorf("no head revision is available")
	}
	return grepGitTree(ctx, b.env, b.headSHA, o)
}

func (b *gitTreeBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if b.env.Base == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	return grepGitTree(ctx, b.env, b.env.Base, o)
}

func (b *gitTreeBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	return gitHistory(ctx, b.env, b.headSHA, rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
}

func (b *gitTreeBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	return gitHistory(ctx, b.env, b.headSHA, rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
}

func (b *gitTreeBackend) PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool) {
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return "", false
	}
	rev := b.headSHA
	if base {
		rev = b.env.Base
	}
	return peekFromGit(ctx, b.env.RepoDir, rev, clean)
}

func gitHistory(ctx context.Context, env Env, rev, rel string, args ...string) (string, error) {
	if rev != "" {
		args = append(args, rev)
	}
	args = append([]string{"--literal-pathspecs"}, args...)
	return env.git(ctx, env.RepoDir, append(args, "--", rel)...)
}

func firstNonBlankLine(content string) string {
	content = strings.TrimPrefix(content, "\ufeff")
	for _, line := range strings.Split(content, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstNonBlankLineFromReader(r io.Reader) string {
	br := bufio.NewReader(io.LimitReader(r, sniffReadLimit))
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

func peekFromRoot(env Env, rootDir, cleanRel string) (string, bool) {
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
	if env.deniedPath(slashed) {
		return "", false
	}
	targetInfo, err := os.Stat(canonTarget)
	if err != nil || !os.SameFile(info, targetInfo) {
		return "", false
	}
	return firstNonBlankLineFromReader(f), true
}

func peekFromGit(ctx context.Context, dir, ref, cleanRel string) (string, bool) {
	if dir == "" || ref == "" || ref == emptyTreeSHA || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, "\r\n\x00") || strings.ContainsAny(cleanRel, "\r\n\x00") {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, sniffTimeout)
	defer cancel()

	cmd, err := gitx.Command(callCtx, dir, "cat-file", "--batch")
	if err != nil {
		return "", false
	}
	cmd.Stdin = bytes.NewBufferString(ref + ":" + cleanRel + "\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false
	}
	if err := cmd.Start(); err != nil {
		return "", false
	}
	br := bufio.NewReader(stdout)
	header, err := br.ReadString('\n')
	if err != nil {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	header = strings.TrimRight(header, "\r\n")
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[1] != "blob" {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		_ = stdout.Close()
		cancel()
		_ = cmd.Wait()
		return "", false
	}
	readCap := min(size, int64(sniffReadLimit))
	line := firstNonBlankLineFromReader(io.LimitReader(br, readCap))
	_ = stdout.Close()
	if line != "" || size > int64(sniffReadLimit) {
		cancel()
		_ = cmd.Wait()
		return line, true
	}
	if err := cmd.Wait(); err != nil {
		return "", false
	}
	return line, true
}
