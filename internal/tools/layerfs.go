package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/filepeek"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/perf"
)

type layerfsBackend struct {
	snap     *layerfs.Snapshot
	fallback codefs.Backend
	mainDir  string
	env      Env
}

var (
	_ codefs.Backend          = (*layerfsBackend)(nil)
	_ codefs.Searcher         = (*layerfsBackend)(nil)
	_ codefs.HistoryProvider  = (*layerfsBackend)(nil)
	_ codefs.Preloader        = (*layerfsBackend)(nil)
	_ codefs.StrictController = (*layerfsBackend)(nil)
	_ codefs.QuickPeeker      = (*layerfsBackend)(nil)
	_ sensitiveRebinder       = (*layerfsBackend)(nil)
	_ baseCachePreloader      = (*layerfsBackend)(nil)
	_ pinnedGitProvider       = (*layerfsBackend)(nil)
)

// NewLayerFSBackend constructs a codefs.Backend backed by a LayerFS snapshot.
// fallback is used for non-strict outage/binary fallbacks (gitTreeBackend for
// committed reviews, localBackend for worktree projections, or nil for strict
// and external reviews).
func NewLayerFSBackend(snap *layerfs.Snapshot, fallback codefs.Backend, mainDir string, sensitive []string) codefs.Backend {
	var repoDir, baseSHA string
	if snap != nil {
		repoDir = snap.GitDir
		baseSHA = snap.BaseSHA
	}
	env := Env{
		RepoDir:        repoDir,
		MainDir:        mainDir,
		Base:           baseSHA,
		Worktree:       false,
		SensitivePaths: slices.Clone(sensitive),
	}.withSensitivePaths()
	return &layerfsBackend{
		snap:     snap,
		fallback: fallback,
		mainDir:  mainDir,
		env:      env,
	}
}

func (b *layerfsBackend) Name() string { return "layerfs" }

func (b *layerfsBackend) Identity() codefs.Identity {
	if b.snap == nil {
		return codefs.Identity{Backend: "layerfs"}
	}
	return codefs.Identity{
		Backend:  "layerfs",
		Root:     b.snap.Root,
		Project:  b.snap.Project,
		Base:     b.snap.BaseSHA,
		Head:     b.snap.HeadSHA,
		External: b.snap.GitDir == "",
	}
}

func (b *layerfsBackend) IsFrozen() bool { return true }

func (b *layerfsBackend) Bind(cancel context.CancelCauseFunc) func() {
	return b.snap.Bind(cancel)
}

func (b *layerfsBackend) Err() error {
	return b.snap.Err()
}

func (b *layerfsBackend) CloneIsolated() codefs.Backend {
	if b == nil {
		return nil
	}
	clone := *b
	clone.snap = b.snap.CloneIsolated()
	return &clone
}

func (b *layerfsBackend) pinnedGitRepo() (string, string, string) {
	if b.snap == nil {
		return "", "", ""
	}
	return b.snap.GitDir, b.snap.HeadSHA, b.snap.BaseSHA
}

func (b *layerfsBackend) withSensitive(paths []string) codefs.Backend {
	if slices.Equal(b.env.SensitivePaths, paths) {
		return b
	}
	clone := *b
	clone.env.SensitivePaths = slices.Clone(paths)
	clone.env.sensitive = nil
	clone.env = clone.env.withSensitivePaths()
	if rb, ok := clone.fallback.(sensitiveRebinder); ok {
		clone.fallback = rb.withSensitive(paths)
	}
	return &clone
}

func (b *layerfsBackend) args(op, arg string, base bool) []string {
	s := b.snap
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

func (b *layerfsBackend) isStrict() bool {
	return b.snap != nil && b.snap.Backend == "layerfs-strict"
}

func (b *layerfsBackend) canBinaryGrepFallback(base bool) bool {
	if b.snap == nil || b.snap.GitDir == "" {
		return false
	}
	if base {
		return b.snap.BaseSHA != ""
	}
	if b.snap.HeadSHA != "" {
		return true
	}
	// Worktree projection (HeadSHA == "") has no pinned Git commit for head:
	// strict mode must never fall back to live disk.
	return !b.isStrict() && b.fallback != nil
}

func (b *layerfsBackend) canFallback(base bool) bool {
	if b.isStrict() || b.fallback == nil || b.snap == nil {
		return false
	}
	if base {
		return b.snap.BaseSHA != ""
	}
	return true
}

func (b *layerfsBackend) useLatchedFallback(base bool) bool {
	return b.canFallback(base) && b.snap.FallbackLatched()
}

func isDependencyTimeout(ctx context.Context, err error) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if err == nil || layerfs.IsCode(err, "NotFound") || layerfs.IsCode(err, "InvalidInput") || errors.Is(err, errSkippedBinary) {
		return false
	}
	var opErr *layerfs.OpError
	if errors.As(err, &opErr) {
		return opErr.Source == layerfs.TimeoutCall && errors.Is(opErr.Err, context.DeadlineExceeded)
	}
	return errors.Is(err, context.DeadlineExceeded)
}

func (b *layerfsBackend) recordTimeout(ctx context.Context, err error) bool {
	if !b.canFallback(false) && !b.canFallback(true) {
		return false
	}
	latchedNow, _ := b.snap.RecordOpTimeout()
	if latchedNow {
		slog.WarnContext(ctx, "LayerFS timed out repeatedly; latching fallback backend for snapshot", "error", err)
	}
	return latchedNow
}

// A missing path or invalid model query is not a backend outage.
func (b *layerfsBackend) shouldFallback(ctx context.Context, err error, base bool) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.isStrict() {
		if !layerfs.IsCode(err, "NotFound") && !layerfs.IsCode(err, "InvalidInput") {
			b.snap.Fail(err)
		}
		return false
	}
	if layerfs.IsCode(err, "InvalidInput") || layerfs.IsCode(err, "PermissionDenied") || layerfs.IsCode(err, "AccessDenied") || layerfs.IsCode(err, "Forbidden") || errors.Is(err, os.ErrPermission) {
		return false
	}
	latchedNow := false
	if b.canFallback(base) && isDependencyTimeout(ctx, err) {
		latchedNow = b.recordTimeout(ctx, err)
	}
	if !latchedNow && !layerfs.IsCode(err, "NotFound") {
		slog.WarnContext(ctx, "LayerFS tool unavailable, using fallback backend", "error", err)
	}
	if b.canFallback(base) {
		if stats := perf.FSFrom(ctx); stats != nil {
			stats.GitFallbacks.Add(1)
		}
		return true
	}
	return false
}

func (b *layerfsBackend) readHeadFallback(ctx context.Context, rel string) (FileBlob, error) {
	if gt, ok := b.fallback.(*gitTreeBackend); ok {
		return gt.gitBlob(ctx, gt.headSHA, rel, false)
	}
	blob, err := b.fallback.ReadHead(ctx, rel)
	if err == nil && !blob.FromBase && dependencyPath(rel) && !b.fallback.IsFrozen() {
		blob.Local = true
	}
	return blob, err
}

func (b *layerfsBackend) read(ctx context.Context, rel string, base bool) (FileBlob, error) {
	args := b.args("read", "/"+rel, base)
	var text strings.Builder
	var pinned string
	if b.snap.GitDir == "" {
		pinned = b.snap.HeadSHA
		if base {
			pinned = b.snap.BaseSHA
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
		if err := b.snap.Client.Call(ctx, nil, &page, args...); err != nil {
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
		if b.snap.GitDir != "" {
			args = append(args, "--at", page.Commit)
		}
		args = append(args, "--line", strconv.Itoa(line))
		if page.Offset > 0 && page.Proof != "" {
			args = append(args, "--offset", strconv.FormatInt(page.Offset, 10), "--offset-proof", page.Proof)
		}
	}
}

func (b *layerfsBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return FileBlob{}, err
	}
	var blob FileBlob
	if b.useLatchedFallback(false) {
		if err := ctx.Err(); err != nil {
			return FileBlob{}, err
		}
		blob, err = b.readHeadFallback(ctx, clean)
	} else {
		blob, err = b.read(ctx, clean, false)
		if err == nil {
			b.snap.RecordOpSuccess()
		} else if b.shouldFallback(ctx, err, false) {
			blob, err = b.readHeadFallback(ctx, clean)
		}
	}
	if (errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound")) && dependencyPath(clean) {
		// Strict mode may inspect Git metadata, but must not substitute disk
		// contents for a tracked file missing from the LayerFS projection.
		if b.isStrict() && b.snap.GitDir != "" && b.snap.HeadSHA != "" {
			files, e := b.env.treeBlobs(ctx, b.snap.HeadSHA, false, clean)
			if e != nil {
				return FileBlob{}, e
			}
			if len(files) > 0 {
				failure := errors.New("tracked dependency missing from LayerFS snapshot")
				b.snap.Fail(failure)
				return FileBlob{}, failure
			}
		}
		// In strict worktree projection mode (HeadSHA == ""), never fall back
		// to live disk mainDir.
		if b.mainDir != "" && (!b.isStrict() || b.snap.HeadSHA != "") {
			root, e := fileRoot(b.mainDir)
			if e != nil {
				return FileBlob{}, e
			}
			path, e := b.env.secureJoin(root, clean)
			if e != nil {
				return FileBlob{}, e
			}
			if data, e := os.ReadFile(path); e == nil {
				if bytes.IndexByte(data, 0) >= 0 {
					return FileBlob{Size: int64(len(data)), Binary: true, Local: true}, nil
				}
				return FileBlob{Content: string(data), Size: int64(len(data)), Local: true}, nil
			}
		}
		if b.snap.BaseSHA != "" {
			blob, err = b.ReadBase(ctx, clean)
			blob.FromBase = true
		}
	}
	return blob, err
}

func (b *layerfsBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Reads.Add(1)
	}
	if b.snap == nil || b.snap.BaseSHA == "" {
		return FileBlob{}, os.ErrNotExist
	}
	clean, err := b.env.cleanRel(rel)
	if err != nil {
		return FileBlob{}, err
	}
	if b.useLatchedFallback(true) {
		if err := ctx.Err(); err != nil {
			return FileBlob{}, err
		}
		return b.fallback.ReadBase(ctx, clean)
	}
	blob, err := b.read(ctx, clean, true)
	if err == nil {
		b.snap.RecordOpSuccess()
		return blob, nil
	}
	if b.shouldFallback(ctx, err, true) {
		return b.fallback.ReadBase(ctx, clean)
	}
	return blob, err
}

func (b *layerfsBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return b.preloadBaseInto(ctx, nil, rels)
}

func (b *layerfsBackend) preloadBaseInto(ctx context.Context, cache *fileReadCache, rels []string) map[string]error {
	// The batch workers load misses concurrently, including external snapshots.
	if b.isStrict() || b.fallback == nil || b.snap.GitDir == "" || b.snap.BaseSHA == "" {
		return nil
	}
	blobs, err := b.env.treeBlobs(ctx, b.snap.BaseSHA, false, rels...)
	if err != nil || len(blobs) != len(rels) {
		return nil
	}
	if bp, ok := b.fallback.(baseCachePreloader); ok {
		return bp.preloadBaseInto(ctx, cache, rels)
	}
	if p, ok := b.fallback.(codefs.Preloader); ok {
		return p.PreloadBase(ctx, rels)
	}
	return nil
}

type layerRow struct {
	Path, Type, Text, Commit, Message, Change string
	Line, Count                               int
	Context, Binary                           bool
	Truncated                                 bool `json:"line_truncated"`
}

func (b *layerfsBackend) pages(ctx context.Context, args []string, visit func(layerRow) bool) error {
	return b.pagesWithBinaryFallback(ctx, args, false, visit)
}

func (b *layerfsBackend) pagesWithBinaryFallback(ctx context.Context, args []string, allowBinaryFallback bool, visit func(layerRow) bool) error {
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
		if err := b.snap.Client.Call(ctx, nil, &page, cmd...); err != nil {
			return err
		}
		if page.Items == nil || seen[page.Next] {
			return errors.New("invalid layerfs result page")
		}
		if page.Skipped > 0 && allowBinaryFallback {
			return errSkippedBinary
		}
		for _, row := range page.Items {
			if row.Path != "" {
				row.Path = strings.TrimPrefix(row.Path, "/")
				if rel, err := b.env.cleanRel(row.Path); err != nil || rel != row.Path {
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

func (b *layerfsBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	if b.useLatchedFallback(false) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b.fallback.FindFiles(ctx, glob)
	}
	var files []string
	err := b.pages(ctx, b.args("glob", glob, false), func(row layerRow) bool {
		if row.Type == "file" && codefs.MatchGlobSegments(glob, row.Path) {
			files = append(files, row.Path)
		}
		return true
	})
	if err == nil {
		b.snap.RecordOpSuccess()
		return files, nil
	}
	if !b.shouldFallback(ctx, err, false) {
		return files, err
	}
	return b.fallback.FindFiles(ctx, glob)
}

func (b *layerfsBackend) grepFallback(ctx context.Context, base bool, o GrepRequest) ([]GrepMatch, error) {
	if b.fallback != nil && !b.isStrict() {
		if s, ok := b.fallback.(codefs.Searcher); ok {
			if base {
				return s.GrepBase(ctx, o)
			}
			return s.Grep(ctx, o)
		}
		return codefs.FallbackGrep(ctx, b.fallback, base, o)
	}
	if b.snap.GitDir == "" {
		return nil, errSkippedBinary
	}
	if base {
		if b.snap.BaseSHA == "" {
			return nil, errSkippedBinary
		}
		return grepGitTree(ctx, b.env, b.snap.BaseSHA, o)
	}
	if b.snap.HeadSHA != "" {
		return grepGitTree(ctx, b.env, b.snap.HeadSHA, o)
	}
	if b.isStrict() {
		return nil, errSkippedBinary
	}
	return (&localBackend{env: Env{
		RepoDir:        b.snap.GitDir,
		MainDir:        b.mainDir,
		Base:           b.snap.BaseSHA,
		Worktree:       true,
		SensitivePaths: b.env.SensitivePaths,
	}.withSensitivePaths()}).Grep(ctx, o)
}

func (b *layerfsBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Searches.Add(1)
	}
	if b.useLatchedFallback(false) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b.grepFallback(ctx, false, o)
	}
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
	err := b.pagesWithBinaryFallback(ctx, args, b.canBinaryGrepFallback(false), func(row layerRow) bool {
		if row.Path == "" || o.Glob != "" && !codefs.MatchGlobSegments(o.Glob, row.Path) {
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
	if err == nil {
		b.snap.RecordOpSuccess()
	}
	if err != nil && ((err == errSkippedBinary && b.canBinaryGrepFallback(false)) || b.shouldFallback(ctx, err, false)) {
		return b.grepFallback(ctx, false, o)
	}
	if err != nil {
		return nil, formatGrepError(err, o.Pattern)
	}
	if (o.Mode == "" || o.Mode == "content") && b.fallback != nil && !b.isStrict() {
		matchRe := compileGrepRegex(o.Pattern, o.IgnoreCase)
		for _, m := range matches {
			if !m.IsHit || m.Binary || m.Column > 0 || len(m.Text) <= maxGrepSnippetBytes {
				continue
			}
			if col, _ := locateGrepMatch(matchRe, m.Text, 0); col <= 0 {
				if fallbackMatches, fallbackErr := b.grepFallback(ctx, false, o); fallbackErr == nil {
					return fallbackMatches, nil
				}
				break
			}
		}
	}
	return matches, nil
}

func (b *layerfsBackend) PeekFirstNonBlankLine(ctx context.Context, rel string, base bool) (string, bool) {
	clean, err := b.env.cleanRel(rel)
	if err != nil || b.snap == nil || b.snap.Client == nil {
		return "", false
	}
	if base && b.snap.BaseSHA == "" {
		return "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if b.useLatchedFallback(base) {
		if ctx.Err() != nil {
			return "", false
		}
		if qp, ok := b.fallback.(codefs.QuickPeeker); ok {
			return qp.PeekFirstNonBlankLine(ctx, clean, base)
		}
		return "", false
	}
	branch := b.snap.Head
	if base {
		branch = b.snap.Base
	}
	if branch != "" {
		callCtx, cancel := context.WithTimeout(ctx, filepeek.GitTimeout)
		defer cancel()
		args := append(b.args("read", "/"+clean, base), "--line", "1", "--limit", "32")
		var page struct {
			Text   *string
			Binary bool
		}
		if err := b.snap.Client.Call(callCtx, nil, &page, args...); err == nil {
			b.snap.RecordOpSuccess()
			if page.Binary || page.Text == nil {
				return "", false
			}
			return filepeek.FirstNonBlankLine(*page.Text), true
		} else if b.isStrict() && ctx.Err() == nil && !layerfs.IsCode(err, "NotFound") && !layerfs.IsCode(err, "InvalidInput") {
			b.snap.Fail(err)
		} else if b.canFallback(base) && isDependencyTimeout(ctx, err) {
			b.recordTimeout(ctx, err)
		}
	}
	if !b.isStrict() && b.fallback != nil {
		if qp, ok := b.fallback.(codefs.QuickPeeker); ok {
			return qp.PeekFirstNonBlankLine(ctx, clean, base)
		}
	}
	return "", false
}

func (b *layerfsBackend) FindBaseFiles(ctx context.Context, glob string) ([]string, error) {
	if b.snap == nil || b.snap.BaseSHA == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	if b.useLatchedFallback(true) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b.fallback.FindBaseFiles(ctx, glob)
	}
	var files []string
	err := b.pages(ctx, b.args("glob", glob, true), func(row layerRow) bool {
		if row.Type == "file" && codefs.MatchGlobSegments(glob, row.Path) {
			files = append(files, row.Path)
		}
		return true
	})
	if err == nil {
		b.snap.RecordOpSuccess()
		return files, nil
	}
	if !b.shouldFallback(ctx, err, true) {
		return files, err
	}
	return b.fallback.FindBaseFiles(ctx, glob)
}

func (b *layerfsBackend) GrepBase(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.Searches.Add(1)
	}
	if b.snap == nil || b.snap.BaseSHA == "" {
		return nil, fmt.Errorf("no base version is available")
	}
	if b.useLatchedFallback(true) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return b.grepFallback(ctx, true, o)
	}
	args := append(b.args("grep", o.Pattern, true), "--detail")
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
	err := b.pagesWithBinaryFallback(ctx, args, b.canBinaryGrepFallback(true), func(row layerRow) bool {
		if row.Path == "" || (row.Type != "" && row.Type != "file") || o.Glob != "" && !codefs.MatchGlobSegments(o.Glob, row.Path) {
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
	if err == nil {
		b.snap.RecordOpSuccess()
	}
	if err != nil && ((err == errSkippedBinary && b.canBinaryGrepFallback(true)) || b.shouldFallback(ctx, err, true)) {
		return b.grepFallback(ctx, true, o)
	}
	if err != nil {
		return nil, formatGrepError(err, o.Pattern)
	}
	return matches, nil
}
