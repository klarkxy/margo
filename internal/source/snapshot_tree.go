package source

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/tools"
)

const maxApplyBytes = 8 << 20

var catFileBatchCommand = func(ctx context.Context, dir string) (*exec.Cmd, error) {
	return gitx.Command(ctx, dir, "cat-file", "--batch")
}

type treeChange struct{ path, oid, oldOID string }

func (c *snapshotCache) treeChanges(ctx context.Context, ancestor, sha string) ([]treeChange, error) {
	args := []string{"ls-tree", "-r", "-z", sha}
	if ancestor != "" {
		args = []string{"diff-tree", "--raw", "--no-renames", "--no-abbrev", "-r", "-z", "--no-commit-id", ancestor, sha}
	}
	raw, err := gitRun(ctx, c.dir, args...)
	if err != nil {
		return nil, err
	}
	var changes []treeChange
	var ids bytes.Buffer
	for raw != "" {
		var record, path, oldMode, mode, oid, oldOID string
		var ok bool
		record, raw, ok = strings.Cut(raw, "\x00")
		if !ok {
			return nil, errors.New("invalid Git tree record")
		}
		if ancestor == "" {
			record, path, ok = strings.Cut(record, "\t")
			fields := strings.Fields(record)
			if !ok || len(fields) != 3 {
				return nil, errors.New("invalid ls-tree record")
			}
			mode, oid = fields[0], fields[2]
		} else {
			path, raw, ok = strings.Cut(raw, "\x00")
			fields := strings.Fields(record)
			if !ok || len(fields) != 5 {
				return nil, errors.New("invalid diff-tree record")
			}
			oldMode, mode, oldOID, oid = strings.TrimPrefix(fields[0], ":"), fields[1], fields[2], fields[3]
		}
		if !utf8.ValidString(path) || !tools.AllowedSnapshotPath(path, c.sensitive) {
			continue
		}
		if mode != "100644" && mode != "100755" {
			oid = ""
		}
		if oldMode != "100644" && oldMode != "100755" {
			oldOID = ""
		}
		if oid == oldOID {
			continue
		}
		if oid != "" {
			ids.WriteString(oid + "\n")
		}
		if oldOID != "" {
			ids.WriteString(oldOID + "\n")
		}
		changes = append(changes, treeChange{path: "/" + path, oid: oid, oldOID: oldOID})
	}
	if len(changes) == 0 {
		return nil, nil
	}
	// Apply the same size limit on both sides. A small blob replaced by an
	// oversized one must be removed, while a previously skipped blob needs no rm.
	cmd, err := gitx.Command(ctx, c.dir, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	cmd.Stdin = &ids
	sizes, err := perf.Output(ctx, cmd)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for line := range strings.Lines(string(sizes)) {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] != "blob" {
			return nil, errors.New("invalid Git blob metadata")
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 {
			return nil, errors.New("invalid Git blob size")
		}
		allowed[fields[0]] = size <= maxApplyBytes
	}
	var removes, writes []treeChange
	for _, ch := range changes {
		if allowed[ch.oid] {
			writes = append(writes, ch)
		} else if allowed[ch.oldOID] {
			removes = append(removes, treeChange{path: ch.path})
		}
	}
	return append(removes, writes...), nil
}

func (c *snapshotCache) importTree(ctx context.Context, ancestor, sha, branch string) error {
	start := time.Now()
	changes, err := c.treeChanges(ctx, ancestor, sha)
	if err != nil || len(changes) == 0 {
		return err
	}
	if c.preferGitForAssets && tooManyAssets(changes) {
		return errAssetImport
	}
	var ids bytes.Buffer
	for _, ch := range changes {
		if ch.oid != "" {
			ids.WriteString(ch.oid)
			ids.WriteByte('\n')
		}
	}
	cmd, err := catFileBatchCommand(ctx, c.dir)
	if err != nil {
		return err
	}
	cmd.Stdin = &ids
	mp, stdout, done, err := perf.StartStdoutPipe(ctx, cmd)
	if err != nil {
		return err
	}
	defer done()
	applyErr := c.applyChanges(ctx, branch, sha, changes, bufio.NewReader(stdout))
	if applyErr != nil {
		ctxErr := ctx.Err()
		_ = mp.Terminate()
		_ = stdout.Close()
		_ = mp.Wait()
		if ctxErr != nil {
			var opErr *layerfs.OpError
			if errors.As(applyErr, &opErr) {
				return applyErr
			}
			var src layerfs.TimeoutSource
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				src = layerfs.TimeoutCaller
			}
			return &layerfs.OpError{Op: "git_import", Source: src, Elapsed: time.Since(start), Err: ctxErr}
		}
		return applyErr
	}
	waitErr := mp.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		var src layerfs.TimeoutSource
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			src = layerfs.TimeoutCaller
		}
		return &layerfs.OpError{Op: "git_import", Source: src, Elapsed: time.Since(start), Err: ctxErr}
	}
	return waitErr
}

func (c *snapshotCache) applyChanges(ctx context.Context, branch, sha string, changes []treeChange, r *bufio.Reader) error {
	message := "sync " + sha[:12]
	var batch bytes.Buffer
	count := 0
	flush := func() error {
		if count == 0 {
			return nil
		}
		batch.WriteByte(']')
		err := c.Call(ctx, batch.Bytes(), nil, "file", "apply", c.project, branch, "-m", message)
		batch.Reset()
		count = 0
		return err
	}
	for _, ch := range changes {
		if err := ctx.Err(); err != nil {
			return err
		}
		op := map[string]string{"op": "rm", "path": ch.path}
		var blob []byte
		if ch.oid != "" {
			header, err := r.ReadString('\n')
			if err != nil {
				return err
			}
			fields := strings.Fields(header)
			if len(fields) != 3 || fields[0] != ch.oid || fields[1] != "blob" {
				return errors.New("invalid cat-file blob header")
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil || size < 0 || size > maxApplyBytes {
				return fmt.Errorf("unsupported LayerFS blob size %s", fields[2])
			}
			data := make([]byte, size+1)
			if _, err := io.ReadFull(r, data); err != nil {
				return err
			}
			if data[size] != '\n' {
				return errors.New("invalid cat-file blob delimiter")
			}
			blob = data[:size]
			op["op"] = "write"
			op["content"] = string(blob)
		}
		encoded, err := json.Marshal(op)
		if err != nil {
			return err
		}
		if count == 256 || batch.Len()+len(encoded)+2 > maxApplyBytes || !utf8.Valid(blob) {
			if err := flush(); err != nil {
				return err
			}
		}
		if !utf8.Valid(blob) || len(encoded)+2 > maxApplyBytes {
			// JSON changes only carry text. file.write accepts arbitrary stdin bytes.
			if err := c.Call(ctx, blob, nil, "file", "write", c.project, branch, ch.path, "-m", message); err != nil {
				return err
			}
			continue
		}
		if count == 0 {
			batch.WriteByte('[')
		} else {
			batch.WriteByte(',')
		}
		batch.Write(encoded)
		count++
	}
	return flush()
}

type worktreeOp struct {
	path   string
	remove bool
	data   []byte
}

type statusDelta struct {
	writes  []string
	removes []string
}

func parseStatusPorcelainZ(out string) statusDelta {
	writeSet := map[string]bool{}
	removeSet := map[string]bool{}
	for out != "" {
		rec, rest, ok := strings.Cut(out, "\x00")
		if !ok {
			rec = out
			out = ""
		} else {
			out = rest
		}
		if len(rec) < 4 || rec[2] != ' ' {
			continue
		}
		x, y := rec[0], rec[1]
		to := rec[3:]
		var from string
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if orig, next, hasOrig := strings.Cut(out, "\x00"); hasOrig {
				from = orig
				out = next
			}
		}
		// Rename sources are removed explicitly rather than stat'd on disk, so
		// case-only renames on case-insensitive filesystems cannot write both
		// old and new paths. Copy sources stay untouched unless listed again.
		if (x == 'R' || y == 'R') && from != "" {
			removeSet[from] = true
		}
		if to != "" {
			if (y == 'D' && x != 'U') || (x == 'D' && y == ' ') {
				removeSet[to] = true
			} else {
				writeSet[to] = true
			}
		}
	}
	for p := range writeSet {
		delete(removeSet, p)
	}
	delta := statusDelta{
		writes:  make([]string, 0, len(writeSet)),
		removes: make([]string, 0, len(removeSet)),
	}
	for p := range writeSet {
		delta.writes = append(delta.writes, p)
	}
	for p := range removeSet {
		delta.removes = append(delta.removes, p)
	}
	sort.Strings(delta.writes)
	sort.Strings(delta.removes)
	return delta
}

func readSafeWorktreeFile(root *os.Root, rel string) ([]byte, bool) {
	parts := strings.Split(rel, "/")
	if len(parts) == 0 {
		return nil, false
	}
	cur := root
	defer func() {
		if cur != root {
			cur.Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		if part == "" || part == "." || part == ".." {
			return nil, false
		}
		before, err := cur.Lstat(part)
		if err != nil || !before.IsDir() {
			return nil, false
		}
		next, err := cur.OpenRoot(part)
		if err != nil {
			return nil, false
		}
		info, err := next.Stat(".")
		if err != nil || !os.SameFile(before, info) {
			next.Close()
			return nil, false
		}
		if cur != root {
			cur.Close()
		}
		cur = next
	}
	name := parts[len(parts)-1]
	if name == "" || name == "." || name == ".." {
		return nil, false
	}
	before, err := cur.Lstat(name)
	if err != nil || !before.Mode().IsRegular() || before.Size() > maxApplyBytes {
		return nil, false
	}
	f, err := cur.Open(name)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxApplyBytes+1))
	if err != nil || len(data) > maxApplyBytes {
		return nil, false
	}
	return data, true
}

const (
	headSyncedMaxPaths    = 200
	headSyncedMaxArgBytes = 16 * 1024
)

func chunkPathArgs(paths []string, maxCount, maxBytes int) [][]string {
	if len(paths) == 0 {
		return nil
	}
	var chunks [][]string
	for start := 0; start < len(paths); {
		end := start
		argBytes := 0
		for end < len(paths) && end-start < maxCount && (end == start || argBytes+len(paths[end])+1 <= maxBytes) {
			argBytes += len(paths[end]) + 1
			end++
		}
		chunks = append(chunks, paths[start:end])
		start = end
	}
	return chunks
}

func (c *snapshotCache) headSyncedPaths(ctx context.Context, head string, candidates []string) (map[string]bool, error) {
	if head == "" || len(candidates) == 0 {
		return nil, nil
	}
	present := make(map[string]bool, len(candidates))
	for _, chunk := range chunkPathArgs(candidates, headSyncedMaxPaths, headSyncedMaxArgBytes) {
		args := append([]string{"--literal-pathspecs", "ls-tree", "-l", "-z", "--full-tree", head, "--"}, chunk...)
		out, err := gitRun(ctx, c.dir, args...)
		if err != nil {
			return nil, err
		}
		for entry := range strings.SplitSeq(out, "\x00") {
			if entry == "" {
				continue
			}
			meta, name, ok := strings.Cut(entry, "\t")
			if !ok {
				continue
			}
			fields := strings.Fields(meta)
			if len(fields) != 4 || fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
				continue
			}
			size, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil || size < 0 || size > maxApplyBytes {
				continue
			}
			present[name] = true
		}
	}
	return present, nil
}

func (c *snapshotCache) applyWorktreeDelta(ctx context.Context, branch, head string, hasHead bool) error {
	statusOut, err := gitRun(ctx, c.dir, "status", "--porcelain=v1", "-z", "-uall")
	if err != nil {
		return err
	}
	delta := parseStatusPorcelainZ(statusOut)
	if len(delta.writes) == 0 && len(delta.removes) == 0 {
		return nil
	}
	root, err := os.OpenRoot(c.dir)
	if err != nil {
		return err
	}
	defer root.Close()

	var textWrites, binWrites []worktreeOp
	var maybeRemove []string
	if hasHead {
		for _, rel := range delta.removes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !utf8.ValidString(rel) || !tools.AllowedSnapshotPath(rel, c.sensitive) {
				continue
			}
			maybeRemove = append(maybeRemove, rel)
		}
	}
	for _, rel := range delta.writes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !utf8.ValidString(rel) || !tools.AllowedSnapshotPath(rel, c.sensitive) {
			continue
		}
		data, ok := readSafeWorktreeFile(root, rel)
		if !ok {
			if hasHead {
				maybeRemove = append(maybeRemove, rel)
			}
			continue
		}
		op := worktreeOp{path: "/" + rel, data: data}
		if utf8.Valid(data) {
			textWrites = append(textWrites, op)
		} else {
			binWrites = append(binWrites, op)
		}
	}

	var removes []worktreeOp
	if hasHead && len(maybeRemove) > 0 {
		sort.Strings(maybeRemove)
		inHead, err := c.headSyncedPaths(ctx, head, maybeRemove)
		if err != nil {
			return err
		}
		for _, rel := range maybeRemove {
			if inHead[rel] {
				removes = append(removes, worktreeOp{path: "/" + rel, remove: true})
			}
		}
	}

	ops := make([]worktreeOp, 0, len(removes)+len(textWrites)+len(binWrites))
	ops = append(ops, removes...)
	ops = append(ops, textWrites...)
	ops = append(ops, binWrites...)
	if len(ops) == 0 {
		return nil
	}
	return c.applyWorktreeOps(ctx, branch, ops)
}

func (c *snapshotCache) applyWorktreeOps(ctx context.Context, branch string, ops []worktreeOp) error {
	const message = "sync worktree"
	var batch bytes.Buffer
	count := 0
	flush := func() error {
		if count == 0 {
			return nil
		}
		batch.WriteByte(']')
		err := c.Call(ctx, batch.Bytes(), nil, "file", "apply", c.project, branch, "-m", message)
		batch.Reset()
		count = 0
		return err
	}
	for _, item := range ops {
		if err := ctx.Err(); err != nil {
			return err
		}
		if item.remove {
			encoded, err := json.Marshal(map[string]string{"op": "rm", "path": item.path})
			if err != nil {
				return err
			}
			if count == 256 || batch.Len()+len(encoded)+2 > maxApplyBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			if count == 0 {
				batch.WriteByte('[')
			} else {
				batch.WriteByte(',')
			}
			batch.Write(encoded)
			count++
			continue
		}
		if !utf8.Valid(item.data) {
			if err := flush(); err != nil {
				return err
			}
			if err := c.Call(ctx, item.data, nil, "file", "write", c.project, branch, item.path, "-m", message); err != nil {
				return err
			}
			continue
		}
		encoded, err := json.Marshal(map[string]string{"op": "write", "path": item.path, "content": string(item.data)})
		if err != nil {
			return err
		}
		if count == 256 || batch.Len()+len(encoded)+2 > maxApplyBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		if len(encoded)+2 > maxApplyBytes {
			if err := c.Call(ctx, item.data, nil, "file", "write", c.project, branch, item.path, "-m", message); err != nil {
				return err
			}
			continue
		}
		if count == 0 {
			batch.WriteByte('[')
		} else {
			batch.WriteByte(',')
		}
		batch.Write(encoded)
		count++
	}
	return flush()
}
