package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/perf"
)

const localDependencyNote = "[dependency fallback: local installation]"

const walkEntryCap = 200000

func dependencyGlob(glob string) bool {
	for _, part := range strings.Split(strings.ReplaceAll(glob, "\\", "/"), "/") {
		if strings.ContainsAny(part, "*?") {
			break
		}
		if part == "node_modules" || part == "vendor" {
			return true
		}
	}
	return false
}

func matchGlobSegments(pattern, name string) bool {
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

type depWalkResult struct {
	files []dependencyFile
	root  string
	base  bool
	hit   bool
	notes []string
}

type dependencyFile struct {
	path         string
	oid          string
	fromSnapshot bool
	root         string
	subRel       string
	repoRel      string
	tag          string
}

func (env Env) canFallbackDependency(path string) bool {
	return !env.Worktree && env.baseRevision() != "" && dependencyPath(path)
}

func (env Env) dependencyFallbackNote() string {
	return fmt.Sprintf("[dependency fallback: committed base %s]", env.baseRevision())
}

func (env Env) baseDependencyBlobs(ctx context.Context, path string, recursive bool) ([]dependencyFile, error) {
	return env.treeBlobs(ctx, env.baseRevision(), recursive, path)
}

func (env Env) treeBlobs(ctx context.Context, rev string, recursive bool, paths ...string) ([]dependencyFile, error) {
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree"}
	if recursive {
		args = append(args, "-r")
	}
	args = append(args, rev, "--")
	out, err := env.git(ctx, env.RepoDir, append(args, paths...)...)
	if err != nil {
		return nil, err
	}
	var files []dependencyFile
	for entry := range strings.SplitSeq(out, "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
			continue
		}
		if rel, err := env.cleanRel(name); err == nil && rel == name {
			files = append(files, dependencyFile{path: name, oid: fields[2]})
		}
	}
	return files, nil
}

func (env Env) pinnedGitRepo() (gitDir, headSHA, baseSHA string) {
	if pg, ok := env.FS.(pinnedGitProvider); ok {
		return pg.pinnedGitRepo()
	}
	return "", "", ""
}

func (env Env) usesSnapshotFS() bool {
	return env.FS != nil && env.FS.Name() != "local"
}

func (env Env) isStrictWorktreeFS() bool {
	if env.FS == nil || env.FS.Identity().Head != "" {
		return false
	}
	if lb, ok := env.FS.(*layerfsBackend); ok {
		return lb.isStrict()
	}
	_, strict := env.FS.(codefs.StrictController)
	return strict
}

func (env Env) localDependencyGlob(glob string) bool {
	if !dependencyGlob(glob) {
		return false
	}
	if env.FS == nil {
		return true
	}
	if env.isStrictWorktreeFS() {
		return false
	}
	return !env.FS.Identity().External || env.MainDir != ""
}

func (env Env) dependencyFiles(ctx context.Context, glob string) (depWalkResult, error) {
	if env.isStrictWorktreeFS() {
		files, err := env.backend().FindFiles(ctx, glob)
		if err != nil {
			return depWalkResult{}, err
		}
		files = env.filterAllowedPaths(files)
		sort.Strings(files)
		out := depWalkResult{files: make([]dependencyFile, len(files))}
		for i, p := range files {
			out.files[i] = dependencyFile{path: p, fromSnapshot: true}
		}
		return out, nil
	}
	snapshotFS := env.usesSnapshotFS()
	gitDir, headSHA, baseSHA := env.pinnedGitRepo()
	if snapshotFS {
		env.RepoDir = env.MainDir
	}
	cleanGlob := strings.ReplaceAll(glob, "\\", "/")
	parts := strings.Split(cleanGlob, "/")
	literal := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.ContainsAny(part, "*?") {
			break
		}
		literal = append(literal, part)
	}
	prefix, err := env.cleanRel(strings.Join(literal, "/"))
	if err != nil {
		return depWalkResult{}, err
	}
	var root string
	var out depWalkResult
	pinned := make(map[string]bool)
	if snapshotFS && gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		files, err := gitEnv.treeBlobs(ctx, headSHA, true, prefix)
		if err != nil {
			return out, err
		}
		for i, file := range files {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if i >= walkEntryCap {
				out.hit = true
				return out, nil
			}
			if matchGlobSegments(glob, file.path) {
				pinned[file.path] = true
				out.files = append(out.files, file)
			}
		}
	}

	if env.RepoDir != "" || !snapshotFS {
		out.root, err = fileRoot(env.RepoDir)
		if err != nil {
			return out, err
		}
		root, err = env.secureJoin(out.root, prefix)
		if err != nil {
			return out, err
		}
	}
	if st, statErr := os.Stat(root); statErr != nil || !st.IsDir() {
		if len(out.files) == 0 && (os.IsNotExist(statErr) || root == "") {
			// Check committed base fallback first when available.
			if env.canFallbackDependency(prefix) {
				baseEnv := env
				canQueryBase := !snapshotFS
				if snapshotFS && gitDir != "" && baseSHA != "" {
					baseEnv.RepoDir, baseEnv.Base = gitDir, baseSHA
					canQueryBase = true
				}
				if canQueryBase {
					files, err := baseEnv.baseDependencyBlobs(ctx, prefix, true)
					if err != nil {
						return out, err
					}
					for i, file := range files {
						if err := ctx.Err(); err != nil {
							return out, err
						}
						if i >= walkEntryCap {
							out.hit = true
							break
						}
						if matchGlobSegments(glob, file.path) {
							out.files = append(out.files, file)
						}
					}
					if len(out.files) > 0 {
						out.base = true
						sort.Slice(out.files, func(i, j int) bool { return out.files[i].path < out.files[j].path })
						return out, nil
					}
				}
			}
			// Try repo-local .pnpm exact-version lookup for non-hoisted JS deps.
			if pnpmRes, ok, perr := env.tryNodeModulesPnpmWalk(ctx, cleanGlob); perr != nil {
				return out, perr
			} else if ok {
				return pnpmRes, nil
			}
			// Fallback vendor/<module>/... to read-only Go module cache only when no
			// repo/local/base vendor/ directory exists and module is declared in head go.mod.
			if baseDir, restGlob, ok := vendorNamespace(cleanGlob); ok && !env.hasVendorDir(ctx, baseDir) {
				if goRes, gerr := env.walkGoModGlob(ctx, baseDir, "vendor", restGlob, cleanGlob, true); gerr != nil {
					return out, gerr
				} else if len(goRes.files) > 0 || len(goRes.notes) > 0 {
					return goRes, nil
				}
			}
		}
		return out, nil
	}
	count := len(pinned)
	active := map[string]bool{}
	var walk func(dir, logicalDir string)
	walk = func(dir, logicalDir string) {
		if count >= walkEntryCap {
			out.hit = true
			return
		}
		if active[dir] {
			return
		}
		active[dir] = true
		defer delete(active, dir)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if count >= walkEntryCap {
				out.hit = true
				return
			}
			count++
			full := filepath.Join(dir, entry.Name())
			rel := filepath.ToSlash(filepath.Join(logicalDir, entry.Name()))
			if env.deniedPath(rel) {
				continue
			}
			info, infoErr := entry.Info()
			if infoErr != nil {
				continue
			}
			isLink := info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0
			if isLink {
				full, err = pathx.EvalLinks(full)
				if err != nil {
					continue
				}
			}
			if _, err := env.allowedTarget(out.root, full); err != nil {
				continue
			}
			if isLink {
				info, err = os.Stat(full)
				if err != nil {
					continue
				}
			}
			if info.IsDir() {
				walk(full, filepath.FromSlash(rel))
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if !pinned[rel] && matchGlobSegments(glob, rel) {
				out.files = append(out.files, dependencyFile{path: rel})
			}
		}
	}
	walk(root, filepath.FromSlash(prefix))
	if err := ctx.Err(); err != nil {
		return out, err
	}
	sort.Slice(out.files, func(i, j int) bool { return out.files[i].path < out.files[j].path })
	out, err = env.enrichNodeModulesWalk(ctx, cleanGlob, out)
	if err != nil {
		return out, err
	}
	return out, nil
}

func (env Env) findDependencyFiles(ctx context.Context, glob string) (string, error) {
	res, err := env.dependencyFiles(ctx, glob)
	if err != nil {
		return "", err
	}
	return env.renderDependencyFiles(res), nil
}

func (env Env) renderDependencyFiles(res depWalkResult) string {
	var b strings.Builder
	if res.base {
		b.WriteString(env.dependencyFallbackNote() + "\n")
	}
	for _, note := range res.notes {
		b.WriteString(note + "\n")
	}
	snapshotFS := env.usesSnapshotFS()
	for _, file := range res.files {
		b.WriteString(file.path)
		if file.tag != "" {
			b.WriteString(" " + file.tag)
		} else if snapshotFS && file.oid == "" && !file.fromSnapshot && file.root == "" {
			b.WriteString(" " + localDependencyNote)
		}
		b.WriteByte('\n')
	}
	if res.hit {
		b.WriteString(fmt.Sprintf("[stopped after %d entries]\n", walkEntryCap))
	}
	return capOutput(b.String(), env.cap())
}

func (env Env) grepDependencyFiles(ctx context.Context, o grepOptions, notes []string) (string, error) {
	result, err := env.queryDependencyGrep(ctx, o, notes)
	if err != nil {
		return "", err
	}
	return result.render(o, env.cap()), nil
}

func (env Env) queryDependencyGrep(ctx context.Context, o grepOptions, notes []string) (grepResult, error) {
	if env.isStrictWorktreeFS() {
		o.base = false
		return env.queryGrep(ctx, o, notes)
	}
	res, err := env.dependencyFiles(ctx, o.glob)
	if err != nil {
		return grepResult{}, err
	}
	return env.grepWalkResult(ctx, res, o, notes)
}

func (env Env) grepWalkResult(ctx context.Context, res depWalkResult, o grepOptions, notes []string) (grepResult, error) {
	pattern := o.pattern
	if o.ignoreCase {
		pattern = "(?i)" + pattern
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return grepResult{}, newInvalidRegexError(o.pattern, err)
	}
	result := grepResult{hit: res.hit}
	adaptive := o.mode == "content" && !o.contextExplicit
	ctxLines := o.context
	if adaptive {
		ctxLines = adaptiveGrepContext
	}
	var entries []grepEntry
	var counts []pathCount
	snapshotFS := env.usesSnapshotFS()
	gitDir, _, _ := env.pinnedGitRepo()
	var oids []string
	for _, file := range res.files {
		if file.oid != "" {
			oids = append(oids, file.oid)
		}
	}
	var batch *gitBlobBatch
	if len(oids) > 0 {
		dir := env.RepoDir
		if gitDir != "" {
			dir = gitDir
		}
		batch, err = env.openGitBlobBatch(ctx, dir, oids)
		if err != nil {
			return grepResult{}, err
		}
		defer batch.abort()
	}
	for _, file := range res.files {
		if err := ctx.Err(); err != nil {
			return grepResult{}, err
		}
		rel := file.path
		label := rel
		if snapshotFS && file.oid == "" && !file.fromSnapshot && file.root == "" {
			label = localDependencyNote + " " + rel
		}
		var r io.Reader
		var closeFile func()
		skipBinary := false
		if file.oid != "" {
			r, err = batch.next(file.oid)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return grepResult{}, ctxErr
				}
				return grepResult{}, err
			}
		} else if file.repoRel != "" {
			blob, err := env.backend().ReadHead(ctx, file.repoRel)
			if err != nil || blob.Binary {
				continue
			}
			r = strings.NewReader(blob.Content)
		} else {
			openRoot, openRel := res.root, rel
			if file.root != "" {
				openRoot, openRel = file.root, file.subRel
				skipBinary = true
			}
			full, err := env.secureJoin(openRoot, openRel)
			if err != nil {
				continue
			}
			f, err := os.Open(full)
			if err != nil {
				continue
			}
			r = f
			closeFile = func() { _ = f.Close() }
		}
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		var lines []string
		isBinary := false
		for scanner.Scan() {
			if err := ctx.Err(); err != nil {
				if closeFile != nil {
					closeFile()
				}
				return grepResult{}, err
			}
			if skipBinary && bytes.IndexByte(scanner.Bytes(), 0) >= 0 {
				isBinary = true
				break
			}
			lines = append(lines, scanner.Text())
		}
		if closeFile != nil {
			closeFile()
		}
		if err := ctx.Err(); err != nil {
			return grepResult{}, err
		}
		if isBinary {
			continue
		}
		if scanErr := scanner.Err(); scanErr != nil {
			if file.oid != "" && !errors.Is(scanErr, bufio.ErrTooLong) {
				return grepResult{}, batch.fail(scanErr)
			}
			result.hit = true
		}
		if file.oid != "" {
			if err := batch.finishBlob(); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return grepResult{}, ctxErr
				}
				return grepResult{}, err
			}
		}
		matched := make([]bool, len(lines))
		count := 0
		for i, text := range lines {
			if err := ctx.Err(); err != nil {
				return grepResult{}, err
			}
			if loc := re.FindStringIndex(text); loc != nil {
				matched[i] = true
				count++
				entries = append(entries, grepEntry{path: label, line: i + 1, column: loc[0] + 1, matchLen: loc[1] - loc[0], text: text, match: true})
			}
		}
		if count == 0 {
			continue
		}
		counts = append(counts, pathCount{path: label, count: count})
		if ctxLines <= 0 {
			continue
		}
		for i, text := range lines {
			if err := ctx.Err(); err != nil {
				return grepResult{}, err
			}
			if matched[i] {
				continue
			}
			if !nearMatch(matched, i, ctxLines) {
				continue
			}
			entries = append(entries, grepEntry{path: label, line: i + 1, text: text})
		}
	}
	if batch != nil {
		if err := batch.close(); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return grepResult{}, ctxErr
			}
			return grepResult{}, err
		}
	}
	if res.base {
		notes = append(notes, env.dependencyFallbackNote())
	}
	notes = append(notes, res.notes...)
	if res.hit {
		notes = append(notes, fmt.Sprintf("[stopped after %d entries]", walkEntryCap))
	}
	result.notes = notes
	result.counts = counts
	if o.mode == "content" {
		if adaptive {
			entries, ctxLines = applyAdaptiveGrepContext(entries, ctxLines)
		}
		result.units = buildGrepUnits(entries, ctxLines)
	}
	return result, ctx.Err()
}

func nearMatch(matched []bool, i, context int) bool {
	for d := 1; d <= context; d++ {
		if i-d >= 0 && matched[i-d] {
			return true
		}
		if i+d < len(matched) && matched[i+d] {
			return true
		}
	}
	return false
}

const (
	gitBlobBatchWaitDelay  = 2 * time.Second
	maxGitBatchStderrBytes = 64 * 1024
)

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem <= 0 {
			w.truncated = true
			return n, nil
		}
		if len(p) > rem {
			p = p[:rem]
			w.truncated = true
		}
	}
	_, _ = w.buf.Write(p)
	return n, nil
}

func (w *limitedBuffer) String() string {
	s := strings.TrimSpace(w.buf.String())
	if w.truncated && s != "" {
		return s + "\n[stderr truncated]"
	}
	return s
}

type gitBlobBatch struct {
	ctx    context.Context
	env    Env
	cmd    *exec.Cmd
	stdout io.ReadCloser
	br     *bufio.Reader
	stderr limitedBuffer
	done   func()
	cur    *io.LimitedReader
	closed bool
}

func (env Env) openGitBlobBatch(ctx context.Context, dir string, oids []string) (*gitBlobBatch, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd, err := gitx.Command(ctx, dir, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	cmd.WaitDelay = gitBlobBatchWaitDelay
	if len(cmd.Env) == 0 {
		cmd.Env = append(os.Environ(), "LC_ALL=C")
	} else {
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	var stdinBuf strings.Builder
	for _, oid := range oids {
		stdinBuf.WriteString(oid)
		stdinBuf.WriteByte('\n')
	}
	cmd.Stdin = strings.NewReader(stdinBuf.String())
	batch := &gitBlobBatch{
		ctx:    ctx,
		env:    env,
		cmd:    cmd,
		stderr: limitedBuffer{limit: maxGitBatchStderrBytes},
	}
	cmd.Stderr = &batch.stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	done, err := perf.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	batch.stdout = stdout
	batch.br = bufio.NewReader(stdout)
	batch.done = done
	return batch, nil
}

func (b *gitBlobBatch) next(oid string) (*io.LimitedReader, error) {
	if err := b.ctx.Err(); err != nil {
		b.abort()
		return nil, err
	}
	line, err := b.br.ReadString('\n')
	if err != nil {
		if ctxErr := b.ctx.Err(); ctxErr != nil {
			b.abort()
			return nil, ctxErr
		}
		return nil, b.fail(err)
	}
	header := strings.TrimRight(line, "\r\n")
	if header == oid+" missing" {
		return nil, b.fail(fmt.Errorf("git cat-file: missing blob %s", oid))
	}
	fields := strings.Fields(header)
	if len(fields) != 3 || fields[0] != oid || fields[1] != "blob" {
		return nil, b.fail(fmt.Errorf("git cat-file: unexpected header %q", header))
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return nil, b.fail(fmt.Errorf("git cat-file: invalid blob size %q", fields[2]))
	}
	b.cur = &io.LimitedReader{R: b.br, N: size}
	return b.cur, nil
}

func (b *gitBlobBatch) finishBlob() error {
	if b.cur == nil {
		return nil
	}
	cur := b.cur
	b.cur = nil
	if err := b.ctx.Err(); err != nil {
		b.abort()
		return err
	}
	if cur.N > 0 {
		if _, err := io.Copy(io.Discard, cur); err != nil {
			if ctxErr := b.ctx.Err(); ctxErr != nil {
				b.abort()
				return ctxErr
			}
			return b.fail(err)
		}
		if cur.N > 0 {
			if ctxErr := b.ctx.Err(); ctxErr != nil {
				b.abort()
				return ctxErr
			}
			return b.fail(io.ErrUnexpectedEOF)
		}
	}
	delim, err := b.br.ReadByte()
	if err != nil {
		if ctxErr := b.ctx.Err(); ctxErr != nil {
			b.abort()
			return ctxErr
		}
		return b.fail(err)
	}
	if delim != '\n' {
		return b.fail(fmt.Errorf("git cat-file: expected trailing newline, got %q", delim))
	}
	return nil
}

func (b *gitBlobBatch) close() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	err := b.cmd.Wait()
	b.done()
	if err != nil {
		return b.gitErr(err, "")
	}
	return nil
}

func (b *gitBlobBatch) abort() {
	if b == nil || b.closed {
		return
	}
	b.closed = true
	if b.stdout != nil {
		_ = b.stdout.Close()
	}
	if b.cmd.Process != nil {
		_ = b.cmd.Process.Kill()
	}
	_ = b.cmd.Wait()
	b.done()
}

func (b *gitBlobBatch) fail(fallbackErr error) error {
	if b == nil {
		return fallbackErr
	}
	var waitErr error
	if !b.closed {
		b.closed = true
		if b.stdout != nil {
			_ = b.stdout.Close()
		}
		if b.cmd.Process != nil {
			_ = b.cmd.Process.Kill()
		}
		waitErr = b.cmd.Wait()
		b.done()
	}
	if msg := b.stderr.String(); msg != "" {
		return b.gitErr(waitErr, msg)
	}
	if fallbackErr != nil {
		return &gitError{ExitCode: gitExitCode(waitErr), Output: b.env.sanitize(fallbackErr.Error())}
	}
	if waitErr != nil {
		return b.gitErr(waitErr, "")
	}
	return nil
}

func (b *gitBlobBatch) gitErr(err error, msg string) error {
	if msg == "" {
		msg = b.stderr.String()
	}
	if msg == "" && err != nil {
		msg = err.Error()
	}
	return &gitError{ExitCode: gitExitCode(err), Output: b.env.sanitize(msg)}
}

func gitExitCode(err error) int {
	code := 1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() >= 0 {
		code = exitErr.ExitCode()
	}
	return code
}
