package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/layerfs"
)

type layerfsBackend struct{ worktreeBackend }

func (layerfsBackend) Name() string { return "layerfs" }

func (b layerfsBackend) args(op, arg string, base bool) []string {
	s := b.Snapshot
	branch, at := s.Head, s.HeadSHA
	if base {
		branch, at = s.Base, s.BaseSHA
	}
	args := []string{"file", op, s.Project, branch}
	if strings.HasPrefix(arg, "-") {
		args = append(args, "--")
	}
	args = append(args, arg)
	if s.GitDir == "" && at != "" {
		args = append(args, "--at", at)
	}
	return args
}

// A missing path or invalid model query is not a backend outage.
func (b layerfsBackend) fallback(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.Snapshot.Backend == "layerfs-strict" {
		if !layerfs.IsCode(err, "NotFound") && !layerfs.IsCode(err, "InvalidInput") {
			b.Snapshot.Fail(err)
		}
		return false
	}
	if !layerfs.IsCode(err, "NotFound") {
		level := slog.LevelDebug
		if b.Snapshot.Backend == "layerfs" {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "LayerFS tool unavailable, reading Git commit")
	}
	return b.RepoDir != "" && b.rev != ""
}

func (b layerfsBackend) read(ctx context.Context, rel string, base bool) (FileBlob, error) {
	args := b.args("read", "/"+rel, base)
	var text strings.Builder
	var pinned string
	if b.Snapshot.GitDir == "" {
		pinned = b.Snapshot.HeadSHA
		if base {
			pinned = b.Snapshot.BaseSHA
		}
	}
	var size int64
	for line := 1; ; {
		var page struct {
			Text      *string
			Binary    bool
			Size      int64
			Commit    string
			Next      int    `json:"next_line"`
			Offset    int64  `json:"next_offset"`
			Proof     string `json:"next_offset_proof"`
			Truncated bool   `json:"line_truncated"`
		}
		if err := b.Snapshot.Client.Call(ctx, nil, &page, args...); err != nil {
			if text.Len() > 0 && layerfs.IsCode(err, "InvalidInput") {
				return FileBlob{}, errors.New("layerfs rejected read continuation")
			}
			return FileBlob{}, err
		}
		if text.Len() == 0 {
			size = page.Size
		}
		if page.Size != size || size < 0 || page.Binary && text.Len() > 0 || page.Commit != "" && pinned != "" && page.Commit != pinned {
			return FileBlob{}, errors.New("inconsistent layerfs read page")
		}
		if page.Binary {
			return FileBlob{Binary: true, Size: page.Size}, nil
		}
		if page.Text == nil || page.Truncated && page.Next == 0 {
			return FileBlob{}, errors.New("incomplete layerfs file read")
		}
		text.WriteString(*page.Text)
		if page.Next == 0 {
			if int64(text.Len()) != page.Size {
				return FileBlob{}, errors.New("layerfs file size mismatch")
			}
			return FileBlob{Content: text.String(), Size: page.Size}, nil
		}
		// Offset proofs are opaque. LayerFS authenticates them against the pinned
		// commit, path, line and byte position on the following call.
		consumed := int64(text.Len())
		if page.Next < line || page.Commit == "" || *page.Text == "" || consumed >= size ||
			(page.Next == line && !page.Truncated) || (page.Truncated && page.Offset == 0) ||
			(page.Offset != 0 && (page.Offset != consumed || page.Proof == "")) || (page.Offset == 0 && page.Proof != "") {
			return FileBlob{}, errors.New("invalid layerfs read continuation")
		}
		pinned = page.Commit
		line = page.Next
		args = b.args("read", "/"+rel, base)
		if b.RepoDir != "" {
			args = append(args, "--at", page.Commit)
		}
		args = append(args, "--line", strconv.Itoa(line))
		if page.Offset > 0 && page.Proof != "" {
			args = append(args, "--offset", strconv.FormatInt(page.Offset, 10), "--offset-proof", page.Proof)
		}
	}
}

func (b layerfsBackend) gitBlob(ctx context.Context, rev, rel string) (FileBlob, error) {
	files, err := b.treeBlobs(ctx, rev, false, rel)
	if err != nil {
		return FileBlob{}, err
	}
	if len(files) != 1 || files[0].path != rel {
		return FileBlob{}, fmt.Errorf("read %s: %w", rel, os.ErrNotExist)
	}
	data, err := b.git(ctx, b.RepoDir, "cat-file", "blob", files[0].oid)
	if err != nil {
		return FileBlob{}, err
	}
	blob := FileBlob{Size: int64(len(data)), Binary: strings.IndexByte(data, 0) >= 0 || !utf8.ValidString(data)}
	if !blob.Binary {
		blob.Content = data
	}
	return blob, nil
}

func (b layerfsBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	blob, err := b.read(ctx, rel, false)
	if err != nil && b.fallback(ctx, err) {
		blob, err = b.gitBlob(ctx, b.rev, rel)
	}
	if (errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound")) && dependencyPath(rel) {
		// Strict mode may inspect Git metadata, but must not substitute disk
		// contents for a tracked file missing from the LayerFS projection.
		if b.Snapshot.Backend == "layerfs-strict" && b.RepoDir != "" {
			files, e := b.treeBlobs(ctx, b.rev, false, rel)
			if e != nil {
				return FileBlob{}, e
			}
			if len(files) > 0 {
				failure := errors.New("tracked dependency missing from LayerFS snapshot")
				b.Snapshot.Fail(failure)
				return FileBlob{}, failure
			}
		}
		if b.MainDir != "" {
			root, e := fileRoot(b.MainDir)
			if e != nil {
				return FileBlob{}, e
			}
			path, e := b.secureJoin(root, rel)
			if e != nil {
				return FileBlob{}, e
			}
			if data, e := os.ReadFile(path); e == nil {
				return FileBlob{Content: string(data), Size: int64(len(data)), Local: true}, nil
			}
		}
		if b.Snapshot.BaseSHA != "" {
			blob, err = b.ReadBase(ctx, rel)
			blob.FromBase = true
		}
	}
	return blob, err
}

func (b layerfsBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if b.Snapshot.BaseSHA == "" {
		return FileBlob{}, os.ErrNotExist
	}
	blob, err := b.read(ctx, rel, true)
	if err != nil && b.fallback(ctx, err) {
		return b.gitBlob(ctx, b.Base, rel)
	}
	return blob, err
}

func (b layerfsBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	// The batch workers load misses concurrently, including external snapshots.
	if b.Snapshot.Backend == "layerfs-strict" || b.RepoDir == "" || b.Base == "" {
		return nil
	}
	blobs, err := b.treeBlobs(ctx, b.Base, false, rels...)
	if err != nil || len(blobs) != len(rels) {
		return nil
	}
	return b.preloadBaseFiles(ctx, rels)
}

type layerRow struct {
	Path, Type, Text, Commit, Message, Change string
	Line, Count                               int
	Context, Binary                           bool
	Truncated                                 bool `json:"line_truncated"`
}

func (b layerfsBackend) pages(ctx context.Context, args []string, visit func(layerRow) bool) error {
	seen := map[string]bool{}
	for cursor := ""; ; {
		var page struct {
			Items   []layerRow
			Next    string `json:"next_cursor"`
			Skipped int    `json:"skipped_binary"`
		}
		cmd := args
		if cursor != "" {
			cmd = append(cmd, "--cursor", cursor)
		}
		if err := b.Snapshot.Client.Call(ctx, nil, &page, cmd...); err != nil {
			return err
		}
		if page.Items == nil || seen[page.Next] {
			return errors.New("invalid layerfs result page")
		}
		if page.Skipped > 0 && b.RepoDir != "" {
			return errSkippedBinary
		}
		for _, row := range page.Items {
			if row.Path != "" {
				row.Path = strings.TrimPrefix(row.Path, "/")
				if rel, err := b.cleanRel(row.Path); err != nil || rel != row.Path {
					continue
				}
			}
			if row.Truncated {
				return errors.New("truncated layerfs grep line")
			}
			if !visit(row) {
				return nil
			}
		}
		if page.Next == "" {
			return nil
		}
		cursor = page.Next
		seen[cursor] = true
	}
}

var errSkippedBinary = errors.New("layerfs skipped binary files")

func (b layerfsBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	var files []string
	err := b.pages(ctx, b.args("glob", glob, false), func(row layerRow) bool {
		if row.Type == "file" && matchGlobSegments(glob, row.Path) {
			files = append(files, row.Path)
		}
		return true
	})
	if err == nil || !b.fallback(ctx, err) {
		return files, err
	}
	blobs, err := b.treeBlobs(ctx, b.rev, true)
	files = nil
	for _, blob := range blobs {
		if matchGlobSegments(glob, blob.path) {
			files = append(files, blob.path)
		}
	}
	return files, err
}

func (b layerfsBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	args := append(b.args("grep", o.Pattern, false), "--detail")
	if o.Glob != "" {
		args = append(args, "--include", o.Glob)
	}
	if o.IgnoreCase {
		args = append(args, "-i")
	}
	if o.Context > 0 {
		args = append(args, "-C", strconv.Itoa(o.Context))
	}
	switch o.Mode {
	case "files":
		args = append(args, "--files-only")
	case "count":
		args = append(args, "--count")
	}
	var matches []GrepMatch
	type key struct {
		path string
		line int
	}
	seen := map[key]int{}
	err := b.pages(ctx, args, func(row layerRow) bool {
		if row.Path == "" || o.Glob != "" && !matchGlobSegments(o.Glob, row.Path) {
			return true
		}
		m := GrepMatch{Path: row.Path, Line: row.Line, Text: row.Text, IsHit: !row.Context, Binary: row.Binary, Count: row.Count}
		if m.Binary {
			m.Line = 1
		}
		k := key{m.Path, m.Line}
		if i, ok := seen[k]; ok {
			if m.IsHit {
				matches[i] = m
			}
			return true
		}
		seen[k] = len(matches)
		matches = append(matches, m)
		return true
	})
	if err != nil && (err == errSkippedBinary || b.fallback(ctx, err)) {
		return b.worktreeBackend.Grep(ctx, o)
	}
	if err != nil {
		return nil, formatGrepError(err, o.Pattern)
	}
	if (o.Mode == "" || o.Mode == "content") && b.RepoDir != "" && b.rev != "" && b.Snapshot.Backend != "layerfs-strict" {
		matchRe := compileGrepRegex(o.Pattern, o.IgnoreCase)
		for _, m := range matches {
			if !m.IsHit || m.Binary || m.Column > 0 || len(m.Text) <= maxGrepSnippetBytes {
				continue
			}
			if col, _ := locateGrepMatch(matchRe, m.Text, 0); col <= 0 {
				if gitMatches, gitErr := b.worktreeBackend.Grep(ctx, o); gitErr == nil {
					return gitMatches, nil
				}
				break
			}
		}
	}
	return matches, nil
}
