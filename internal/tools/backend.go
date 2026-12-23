package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

type FileBlob struct {
	Content                 string
	Size                    int64
	Binary, FromBase, Local bool
}

type GrepRequest struct {
	Pattern, Glob string
	IgnoreCase    bool
	Context       int
	Mode          string
}

type GrepMatch struct {
	Path          string
	Line, Column  int
	Text          string
	IsHit, Binary bool
	Count         int
}

type SnapshotBackend interface {
	Name() string
	ReadHead(context.Context, string) (FileBlob, error)
	ReadBase(context.Context, string) (FileBlob, error)
	PreloadBase(context.Context, []string) map[string]error
	FindFiles(context.Context, string) ([]string, error)
	FindBaseFiles(context.Context, string) ([]string, error)
	Grep(context.Context, GrepRequest) ([]GrepMatch, error)
	GrepBase(context.Context, GrepRequest) ([]GrepMatch, error)
	GitLog(context.Context, string, int) (string, error)
	Blame(context.Context, string, int, int) (string, error)
}

func (env Env) backend() SnapshotBackend {
	if s := env.Snapshot; s != nil {
		env.RepoDir, env.Base, env.Worktree = s.GitDir, s.BaseSHA, false
		return layerfsBackend{worktreeBackend{env, s.HeadSHA}}
	}
	return worktreeBackend{Env: env}
}

// A revision selects the immutable Git tree for runtime fallback.
type worktreeBackend struct {
	Env
	rev string
}

func (worktreeBackend) Name() string { return "worktree" }

func (env worktreeBackend) PreloadBase(ctx context.Context, rels []string) map[string]error {
	return env.preloadBaseFiles(ctx, rels)
}

func (env worktreeBackend) ReadBase(ctx context.Context, rel string) (FileBlob, error) {
	out, err := env.git(ctx, env.RepoDir, "show", env.Base+":"+rel)
	var ge *gitError
	if errors.As(err, &ge) {
		return FileBlob{}, fmt.Errorf("read base %s: %s", rel, ge.Output)
	}
	return FileBlob{Content: out, Size: int64(len(out))}, err
}

type headNotFoundError struct {
	msg string
}

func (e headNotFoundError) Error() string        { return e.msg }
func (e headNotFoundError) Is(target error) bool { return target == os.ErrNotExist }

func (env worktreeBackend) ReadHead(ctx context.Context, rel string) (FileBlob, error) {
	root, err := fileRoot(env.RepoDir)
	if err != nil {
		return FileBlob{}, err
	}
	path, err := env.secureJoin(root, rel)
	if err != nil {
		return FileBlob{}, err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) && env.canFallbackDependency(rel) {
		blobs, treeErr := env.baseDependencyBlobs(ctx, rel, false)
		if treeErr != nil {
			return FileBlob{}, treeErr
		}
		if len(blobs) == 1 && blobs[0].path == rel {
			content, err := env.git(ctx, env.RepoDir, "cat-file", "blob", blobs[0].oid)
			if err != nil {
				return FileBlob{}, err
			}
			return FileBlob{Content: content, Size: int64(len(content)), FromBase: true}, nil
		}
	}
	if err != nil {
		msg := fmt.Sprintf("read %s: %s", rel, env.sanitize(err.Error()))
		if os.IsNotExist(err) {
			return FileBlob{}, headNotFoundError{msg: msg}
		}
		return FileBlob{}, errors.New(msg)
	}
	return FileBlob{Content: string(data), Size: int64(len(data))}, nil
}

func (env worktreeBackend) history(ctx context.Context, rel string, args ...string) (string, error) {
	if env.rev != "" {
		args = append(args, env.rev)
	}
	args = append([]string{"--literal-pathspecs"}, args...)
	return env.git(ctx, env.RepoDir, append(args, "--", rel)...)
}

func (env worktreeBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	return env.history(ctx, rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
}

func (env worktreeBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	return env.history(ctx, rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
}

func (env worktreeBackend) FindFiles(ctx context.Context, glob string) ([]string, error) {
	out, err := env.git(ctx, env.RepoDir, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ":(glob)"+glob)
	return strings.Split(strings.TrimSuffix(out, "\x00"), "\x00"), err
}

func (env worktreeBackend) Grep(ctx context.Context, o GrepRequest) ([]GrepMatch, error) {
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
	if env.Worktree {
		args = append(args, "--untracked")
	}
	args = append(args, "-e", o.Pattern)
	if env.rev != "" {
		args = append(args, env.rev)
	}
	args = append(args, "--")
	if o.Glob != "" {
		args = append(args, ":(glob)"+o.Glob)
	}
	for _, path := range env.SensitivePaths {
		args = append(args, ":(exclude,literal,icase)"+path)
	}
	out, err := env.git(ctx, env.RepoDir, args...)
	if err != nil {
		var ge *gitError
		if !errors.As(err, &ge) || ge.ExitCode != 1 {
			return nil, formatGrepError(err, o.Pattern)
		}
		out = ""
	}

	if env.rev != "" {
		lines := splitLines(out)
		for i, line := range lines {
			lines[i] = strings.Replace(line, env.rev+":", "", 1)
		}
		out = strings.Join(lines, "\n")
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
			entries, _ = parseGrepContent(out, env.knownPaths(ctx, o.Glob))
		}
		for _, e := range entries {
			matches = append(matches, GrepMatch{Path: e.path, Line: e.line, Column: e.column, Text: e.text, Binary: e.binary, IsHit: e.match})
		}
	}
	return matches, nil
}
