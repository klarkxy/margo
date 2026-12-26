package source

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/pathx"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/repopath"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/tools"
)

type Mode int

const (
	ModeWorktree Mode = iota
	ModeRange
	ModePR
	ModeLayerFS
)

const LiveInputNotice = "Live working tree input: edits made during review may differ from the captured diff."

type IssueComment struct {
	Author string
	Body   string
}

type LinkedIssue struct {
	CreatedAt       string
	UpdatedAt       string
	Relation        string
	Source          string
	ReadError       string
	CommentCount    int
	DiscussionError string
	Number          int
	Title           string
	State           string
	Author          string
	Body            string
	Comments        []IssueComment
}

func (i LinkedIssue) IsRequirement() bool {
	// Evaluation fixtures predating the directory contain fully loaded issues.
	return i.Relation == "" || i.Relation == "closing" || i.Relation == "requirement"
}

type PRRef struct {
	Owner         string
	Repo          string
	Number        int
	Title         string
	Body          string
	Author        string
	Issues        []LinkedIssue
	DiscoveryNote string
}

type RuleFile struct {
	Path    string
	Content string
}

type ThreadReply struct {
	Author string
	Body   string
}

type PriorFinding struct {
	Finding finding.Finding
	Replies []ThreadReply
}

type ReviewInput struct {
	FS                codefs.Backend
	Mode              Mode
	RepoDir           string
	MainDir           string
	Base              string
	Head              string
	Diff              *diff.Set
	PR                *PRRef
	Rules             []RuleFile
	Checklists        *ChecklistConfig
	ChecklistWarnings []string
	MergeBase         string
	BaseTip           string
	BaseRef           string
	BehindBase        int
	BehindBaseKnown   bool
	MergeStatus       MergeStatus
	ConflictFiles     []string
	Prior             []PriorFinding
	Known             []finding.Finding
	Since             string
	Anchor            *diff.Set
	FullReason        string
	IncrementalReason string
}

// IsFrozen reports whether the review input is backed by an immutable snapshot
// rather than a live working tree on disk.
func (input *ReviewInput) IsFrozen() bool {
	return input != nil && (input.Mode != ModeWorktree || (input.FS != nil && input.FS.IsFrozen()))
}

func (input *ReviewInput) SensitivePaths() []string {
	paths := make(map[string]bool)
	for _, set := range []*diff.Set{input.Diff, input.Anchor} {
		if set == nil {
			continue
		}
		for _, f := range set.Files {
			if f.ExcludedReason == sensitivePathReason {
				paths[f.Path] = true
				if f.OldPath != "" {
					paths[f.OldPath] = true
				}
			}
		}
	}
	out := make([]string, 0, len(paths))
	for path := range paths {
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

type Options struct {
	FSBackend      string
	LayerFS        layerfs.Config
	LayerFSProject string
	LayerFSBranch  string
	LayerFSRoot    string
	RepoDir        string
	Base           string
	Head           string
	GeneratedGlobs []string
}

type PROptions struct {
	OriginalHead   string // Published commit required by a targeted recheck.
	TargetOnly     bool
	FSBackend      string
	LayerFS        layerfs.Config
	RepoDir        string
	Remote         string
	PR             *PRRef
	Since          string
	SinceMergeBase string
	HeadSHA        string
	BaseSHA        string
	BaseRef        string
	GeneratedGlobs []string

	// Size exclusions of the last published review. Nil means unknown.
	SinceSizeExcluded map[string]bool
}

const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var gitRun = gitRunExec

func gitRunExec(ctx context.Context, dir string, args ...string) (string, error) {
	canRefreshToken := gitx.IsNetworkSubcommand(args) && gitx.IsCachedCloneDir(dir)
	for attempt := 0; attempt < 2; attempt++ {
		cmd, err := gitx.Command(ctx, dir, args...)
		if err != nil {
			return "", err
		}
		// A killed git can leave its transport child holding the output pipes,
		// so without a wait delay a finished context would still block here.
		cmd.WaitDelay = gitWaitDelay
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err = perf.Run(ctx, cmd)
		if err == nil {
			return stdout.String(), nil
		}
		msg := strings.TrimSpace(stderr.String())
		if attempt == 0 && canRefreshToken && ctx.Err() == nil && gitx.IsAuthFailure(msg) {
			gitx.InvalidateCloneTokenCache()
			continue
		}
		if msg == "" {
			msg = err.Error()
		}
		runErr := fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
		if ctx.Err() == nil && gitx.IsNetworkSubcommand(args) && gitx.IsTransientOutput(msg) {
			return stdout.String(), &gitx.TransientError{Err: runErr}
		}
		return stdout.String(), runErr
	}
	return "", fmt.Errorf("git %s: failed", strings.Join(args, " "))
}

// A review must not sit on the whole job timeout behind a stalled remote or a
// busy repository lock, so fetch, cleanup and process waits each get a bound.
var (
	fetchTimeout       = 5 * time.Minute
	fetchLowSpeedLimit = 1000
	fetchLowSpeedTime  = 60
	cleanupLockTimeout = 2 * time.Minute
	cleanupSlowAfter   = time.Minute
	gitWaitDelay       = 5 * time.Second
)

var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "margo: "+format+"\n", args...)
}

// gitFetch runs one network fetch under its own deadline. A fetch that runs out
// of its own time is reported as transient, so the policy layer retries it
// instead of the caller waiting again; a cancelled parent context is not.
func gitFetch(ctx context.Context, dir string, args ...string) (string, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	full := append([]string{
		"-c", fmt.Sprintf("http.lowSpeedLimit=%d", fetchLowSpeedLimit),
		"-c", fmt.Sprintf("http.lowSpeedTime=%d", fetchLowSpeedTime),
	}, args...)
	out, err := gitRun(fetchCtx, dir, full...)
	if err != nil && ctx.Err() == nil && fetchCtx.Err() != nil {
		return out, &gitx.TransientError{Err: fmt.Errorf("git %s: timed out after %s", strings.Join(args, " "), fetchTimeout)}
	}
	return out, err
}

func resolveCommit(ctx context.Context, dir, rev string) (string, error) {
	out, err := gitRun(ctx, dir, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func headCommit(ctx context.Context, dir string) (string, bool) {
	out, err := gitRun(ctx, dir, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(out), true
}

func Prepare(ctx context.Context, opts Options) (*ReviewInput, func(), error) {
	if opts.LayerFSProject != "" {
		return prepareExternal(ctx, opts)
	}
	dir := opts.RepoDir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return nil, nil, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	top, err := gitRun(ctx, abs, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, nil, err
	}
	top = strings.TrimSuffix(strings.TrimSuffix(top, "\n"), "\r")
	top = filepath.Clean(top)
	if abs != top {
		givenInfo, givenErr := os.Stat(abs)
		rootInfo, rootErr := os.Stat(top)
		if givenErr != nil || rootErr != nil || !os.SameFile(givenInfo, rootInfo) {
			abs = top
		}
	}
	if opts.Head != "" {
		return prepareRange(ctx, abs, opts)
	}
	return prepareWorktree(ctx, abs, opts)
}

func prepareWorktree(ctx context.Context, dir string, opts Options) (*ReviewInput, func(), error) {
	head, hasHead := headCommit(ctx, dir)
	base := emptyTree
	if hasHead {
		base = head
	}
	if opts.Base != "" {
		// An explicit --base compares the working tree against
		// merge-base(base, HEAD), the same revision git diff <base> uses.
		if !hasHead {
			return nil, nil, fmt.Errorf("--base %s requires a repository with at least one commit", opts.Base)
		}
		baseSHA, err := resolveCommit(ctx, dir, opts.Base)
		if err != nil {
			return nil, nil, err
		}
		out, err := gitRun(ctx, dir, "merge-base", baseSHA, head)
		if err != nil {
			return nil, nil, err
		}
		base = strings.TrimSpace(out)
		if base == "" {
			return nil, nil, fmt.Errorf("--base %s and HEAD have no common ancestor", opts.Base)
		}
	}
	set, err := readDiff(ctx, dir, base)
	if err != nil {
		return nil, nil, err
	}
	if err := addUntracked(ctx, dir, set); err != nil {
		return nil, nil, err
	}
	set.Sort()
	if err := applyExclusions(ctx, dir, set, opts.GeneratedGlobs); err != nil {
		return nil, nil, err
	}
	rules, err := loadRules(ctx, dir, base)
	if err != nil {
		return nil, nil, err
	}
	checklists, checklistWarnings, err := loadChecklistConfig(ctx, dir, base)
	if err != nil {
		return nil, nil, err
	}
	input := &ReviewInput{Mode: ModeWorktree, RepoDir: dir, MainDir: dir, Base: base, MergeBase: base, Diff: set, Rules: rules, Checklists: checklists, ChecklistWarnings: checklistWarnings}
	if opts.FSBackend == "layerfs" || opts.FSBackend == "layerfs-strict" {
		snap, release, err := syncWorktreeSnapshot(ctx, input, head, hasHead, opts)
		if err == nil {
			var fallback codefs.Backend
			if opts.FSBackend == "layerfs" {
				fallback = tools.NewLocalBackend(dir, dir, base, true, input.SensitivePaths())
			}
			input.FS = tools.NewLayerFSBackend(snap, fallback, dir, input.SensitivePaths())
			return input, release, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if opts.FSBackend == "layerfs-strict" {
			return nil, nil, fmt.Errorf("prepare LayerFS worktree snapshot: %w", err)
		}
		logf("warning: LayerFS worktree snapshot unavailable, using local filesystem: %v", err)
	}
	input.FS = tools.NewLocalBackend(dir, dir, base, true, input.SensitivePaths())
	return input, func() {}, nil
}

var (
	repoLocksMu sync.Mutex
	repoLocks   = map[string]chan struct{}{}
	worktreeSeq atomic.Uint64
)

func canonicalLockKey(dir string) string {
	key := filepath.Clean(dir)
	if abs, err := filepath.Abs(key); err == nil {
		key = abs
	}
	if evaluated, err := pathx.EvalLinks(key); err == nil {
		key = filepath.Clean(evaluated)
	}
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	return key
}

func repoSem(dir string) chan struct{} {
	key := canonicalLockKey(dir)
	repoLocksMu.Lock()
	sem := repoLocks[key]
	if sem == nil {
		sem = make(chan struct{}, 1)
		repoLocks[key] = sem
	}
	repoLocksMu.Unlock()
	return sem
}

func lockRepo(ctx context.Context, dir string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sem := repoSem(dir)
	select {
	case sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-sem
			return nil, err
		}
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func PreparePR(ctx context.Context, opts PROptions) (*ReviewInput, func(), error) {
	if opts.PR == nil || opts.PR.Number <= 0 {
		return nil, nil, fmt.Errorf("PR metadata is required")
	}
	if opts.HeadSHA == "" || opts.BaseSHA == "" {
		return nil, nil, fmt.Errorf("PR head and base SHAs are required")
	}
	dir := opts.RepoDir
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return nil, nil, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, err
	}
	if _, err := gitRun(ctx, abs, "rev-parse", "--is-inside-work-tree"); err != nil {
		return nil, nil, err
	}
	remote := opts.Remote
	if remote == "" {
		remote = "origin"
	}
	headRef := fmt.Sprintf("refs/margo/pull/%d/head", opts.PR.Number)
	fetchSpec := fmt.Sprintf("+refs/pull/%d/head:%s", opts.PR.Number, headRef)
	unlock, err := lockRepo(ctx, abs)
	if err != nil {
		return nil, nil, err
	}
	fetchArgs := []string{"fetch", "--no-tags", "--no-write-fetch-head", remote, fetchSpec}
	needBase := !commitExists(ctx, abs, opts.BaseSHA)
	if needBase {
		fetchArgs = append(fetchArgs, opts.BaseSHA)
	}
	_, fetchErr := gitFetch(ctx, abs, fetchArgs...)
	if fetchErr != nil && needBase && ctx.Err() == nil && !gitx.IsTransient(fetchErr) {
		// Fall back to fetching PR head and base separately if the remote
		// rejects combined refspec + raw SHA fetch. A transient network
		// failure is not that rejection, and fetching again here would only
		// multiply the wait, so it goes back to the policy retry instead.
		_, fetchErr = gitFetch(ctx, abs, "fetch", "--no-tags", "--no-write-fetch-head", remote, fetchSpec)
		if fetchErr == nil && ctx.Err() == nil && !commitExists(ctx, abs, opts.BaseSHA) {
			_, fetchErr = gitFetch(ctx, abs, "fetch", "--no-tags", "--no-write-fetch-head", remote, opts.BaseSHA)
		}
	}
	if fetchErr != nil {
		unlock()
		return nil, nil, fetchErr
	}
	fetchedHead, err := resolveCommit(ctx, abs, headRef)
	if err == nil && opts.TargetOnly && strings.EqualFold(fetchedHead, opts.HeadSHA) {
		if evidenceErr := prepareRecheckHead(ctx, abs, remote, opts.OriginalHead); evidenceErr != nil {
			unlock()
			return nil, nil, fmt.Errorf("target recheck incomplete: original published commit unavailable: %w", evidenceErr)
		}
	}
	unlock()
	if err != nil {
		return nil, nil, fmt.Errorf("resolve fetched PR head: %w", err)
	}
	if !strings.EqualFold(fetchedHead, opts.HeadSHA) {
		return nil, nil, fmt.Errorf("PR head changed while fetching; run again")
	}
	opts.Remote = remote
	return prepareCommittedRange(ctx, abs, opts)
}

// Caller holds the repository lock. A force push can leave the original
// commit outside both fetched histories, even after a successful PR fetch.
func prepareRecheckHead(ctx context.Context, dir, remote, sha string) error {
	if len(sha) != 40 && len(sha) != 64 {
		return fmt.Errorf("expected a full commit SHA")
	}
	if _, err := hex.DecodeString(sha); err != nil {
		return fmt.Errorf("invalid commit SHA")
	}
	if !commitExists(ctx, dir, sha) {
		if _, err := gitFetch(ctx, dir, "fetch", "--no-tags", "--no-write-fetch-head", remote, sha); err != nil {
			return err
		}
	}
	got, err := resolveCommit(ctx, dir, sha)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, sha) {
		return fmt.Errorf("published SHA did not resolve to the original commit")
	}
	return nil
}

func prepareSince(ctx context.Context, abs, remote string, opts PROptions, input *ReviewInput) error {
	const recoveredSize = "a file skipped by the last published review now fits the size limits"
	reason := ""
	rebased := false
	switch {
	case strings.EqualFold(opts.Since, opts.HeadSHA):
		reason = "no new commits since the last published review"
	case !commitExists(ctx, abs, opts.Since):
		unlockSince, lockErr := lockRepo(ctx, abs)
		if lockErr != nil {
			return lockErr
		}
		_, fetchErr := gitFetch(ctx, abs, "fetch", "--no-tags", "--no-write-fetch-head", remote, opts.Since)
		unlockSince()
		if fetchErr != nil || !commitExists(ctx, abs, opts.Since) {
			reason = "last reviewed head is not available"
		}
	}
	if reason == "" && opts.SinceMergeBase != "" && !strings.EqualFold(opts.SinceMergeBase, input.MergeBase) {
		reason = "merge base changed since the last published review"
		rebased = true
	}
	if reason == "" {
		if _, err := gitRun(ctx, abs, "merge-base", "--is-ancestor", opts.Since, opts.HeadSHA); err != nil {
			reason = "last reviewed head is not an ancestor (force push)"
			rebased = true
		}
	}
	if reason == "" {
		merges, err := gitRun(ctx, abs, "rev-list", "--merges", opts.Since+".."+opts.HeadSHA)
		if err != nil {
			return err
		}
		if strings.TrimSpace(merges) != "" {
			reason = "merge commits since the last published review"
			rebased = true
		}
	}
	if reason != "" {
		if rebased {
			restored, err := restoredSizeAfterRebase(ctx, abs, opts, input.Diff)
			if err != nil {
				// Without a trustworthy rename comparison, retain the full PR.
				input.FullReason = reason
				return ctx.Err()
			}
			if restored {
				input.FullReason = recoveredSize
				return nil
			}
			if incremental, incErr := interdiffAfterRebase(ctx, abs, remote, opts, input.Diff); incErr == nil && incremental != nil {
				propagateSensitiveExclusions(incremental, input.Diff, false)
				propagateSensitiveExclusions(input.Diff, incremental, true)
				input.Anchor = input.Diff
				input.Diff = incremental
				input.Since = opts.Since
				input.IncrementalReason = reason
				return nil
			}
		}
		input.FullReason = reason
		return nil
	}
	set, err := readDiff(ctx, abs, opts.Since, opts.HeadSHA)
	if err != nil {
		return err
	}
	set.Sort()
	if err := committedExclusions(ctx, input, set, opts.GeneratedGlobs); err != nil {
		return err
	}
	propagateSensitiveExclusions(set, input.Diff, false)
	propagateSensitiveExclusions(input.Diff, set, true)
	if restoredSizePath(opts.SinceSizeExcluded, input.Diff, set) {
		input.FullReason = recoveredSize
		return nil
	}
	input.Anchor = input.Diff
	input.Diff = set
	input.Base = opts.Since
	input.Since = opts.Since
	return nil
}

func propagateSensitiveExclusions(dst, src *diff.Set, includeMissing bool) {
	excluded := make(map[string]*diff.File)
	sensitiveNames := make(map[string]bool)
	for _, f := range src.Files {
		if f.ExcludedReason == sensitivePathReason {
			excluded[f.Path] = f
			sensitiveNames[f.Path] = true
			if f.OldPath != "" {
				sensitiveNames[f.OldPath] = true
			}
		}
	}
	seen := make(map[string]bool)
	for _, f := range dst.Files {
		seen[f.Path] = true
		if sensitiveNames[f.Path] || (f.OldPath != "" && sensitiveNames[f.OldPath]) || f.ExcludedReason == sensitivePathReason || repopath.DeniedAny(f.Path, f.OldPath) {
			*f = sensitiveDiffFile(f)
		}
	}
	if includeMissing {
		for path, f := range excluded {
			if !seen[path] {
				sanitized := sensitiveDiffFile(f)
				dst.Files = append(dst.Files, &sanitized)
			}
		}
		dst.Sort()
	}
}

func interdiffAfterRebase(ctx context.Context, dir, remote string, opts PROptions, newSet *diff.Set) (*diff.Set, error) {
	if opts.SinceMergeBase == "" {
		return nil, fmt.Errorf("last review merge base is not recorded")
	}
	if !commitExists(ctx, dir, opts.Since) {
		return nil, fmt.Errorf("last reviewed head is not available")
	}
	if !commitExists(ctx, dir, opts.SinceMergeBase) {
		unlock, lockErr := lockRepo(ctx, dir)
		if lockErr != nil {
			return nil, lockErr
		}
		_, fetchErr := gitFetch(ctx, dir, "fetch", "--no-tags", "--no-write-fetch-head", remote, opts.SinceMergeBase)
		unlock()
		if fetchErr != nil || !commitExists(ctx, dir, opts.SinceMergeBase) {
			return nil, fmt.Errorf("last review merge base is not available")
		}
	}
	oldSet, err := readDiff(ctx, dir, opts.SinceMergeBase, opts.Since)
	if err != nil {
		return nil, err
	}
	oldSet.Sort()
	// Evaluate linguist-generated against the last reviewed commit, not HeadSHA.
	if err := applyExclusionsAt(ctx, dir, opts.Since, oldSet, opts.GeneratedGlobs); err != nil {
		return nil, err
	}
	oldByPath := make(map[string]*diff.File, len(oldSet.Files))
	for _, f := range oldSet.Files {
		oldByPath[f.Path] = f
	}
	changed := &diff.Set{}
	for _, f := range newSet.Files {
		// Keep changed approval blockers visible to incremental no-op detection.
		// A pure rebase with the same excluded patch still has no new work.
		if f.ExcludedReason != "" && !f.ExcludedReason.BlocksApproval() {
			continue
		}
		old := oldByPath[f.Path]
		sameScope := old != nil && old.ExcludedReason == f.ExcludedReason
		// Reapplying today's policy to both patches can hide a newly
		// blocking exclusion. Prefer the scope actually published.
		if f.ExcludedReason == diff.ExclusionSizeLimit && opts.SinceSizeExcluded != nil {
			sameScope = opts.SinceSizeExcluded[f.Path]
		}
		if old == nil || !sameScope || !sameRebasedPatch(old, f) {
			changed.Files = append(changed.Files, f)
		}
	}
	changed.Sort()
	return changed, nil
}

// Compare patch content without line offsets or copies of oversized deletions.
func sameRebasedPatch(a, b *diff.File) bool {
	if a.Status != b.Status || a.OldPath != b.OldPath || a.Path != b.Path ||
		a.OldMode != b.OldMode || a.NewMode != b.NewMode || a.Added != b.Added || a.Deleted != b.Deleted {
		return false
	}
	return slices.EqualFunc(a.Hunks, b.Hunks, func(x, y *diff.Hunk) bool {
		return slices.EqualFunc(x.Lines, y.Lines, func(l, r diff.Line) bool {
			return l.Kind == r.Kind && l.Text == r.Text && l.NoEOL == r.NoEOL
		})
	})
}

func commitExists(ctx context.Context, dir, sha string) bool {
	_, err := gitRun(ctx, dir, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

func prepareRange(ctx context.Context, dir string, opts Options) (*ReviewInput, func(), error) {
	if opts.Base == "" {
		return nil, nil, fmt.Errorf("--base is required in range mode")
	}
	headRev := opts.Head
	if headRev == "" {
		headRev = "HEAD"
	}
	baseSHA, err := resolveCommit(ctx, dir, opts.Base)
	if err != nil {
		return nil, nil, err
	}
	headSHA, err := resolveCommit(ctx, dir, headRev)
	if err != nil {
		return nil, nil, err
	}
	return prepareCommittedRange(ctx, dir, PROptions{BaseSHA: baseSHA, BaseRef: opts.Base, HeadSHA: headSHA, FSBackend: opts.FSBackend, LayerFS: opts.LayerFS, GeneratedGlobs: opts.GeneratedGlobs})
}

var verifyGitTree = verifyGitTreeObjects

func verifyGitTreeObjects(ctx context.Context, dir, baseSHA, headSHA string) error {
	for _, rev := range []string{baseSHA, headSHA} {
		if rev == "" {
			return fmt.Errorf("missing commit SHA")
		}
		if _, err := gitRun(ctx, dir, "cat-file", "-e", rev+"^{commit}"); err != nil {
			return err
		}
		if _, err := gitRun(ctx, dir, "cat-file", "-e", rev+"^{tree}"); err != nil {
			return err
		}
	}
	return nil
}

func PruneWorktrees(ctx context.Context, repoDir string) {
	cache, err := store.CacheDir()
	if err != nil {
		return
	}
	unlock, err := lockRepo(ctx, repoDir)
	if err != nil {
		return
	}
	_, _ = gitRun(ctx, repoDir, "worktree", "prune")
	unlock()
	cleanStaleWorktrees(filepath.Join(cache, "worktrees"), 24*time.Hour)
}

func prepareCommittedRange(ctx context.Context, dir string, opts PROptions) (*ReviewInput, func(), error) {
	baseSHA, headSHA := opts.BaseSHA, opts.HeadSHA
	mergeBase, err := gitRun(ctx, dir, "merge-base", baseSHA, headSHA)
	if err != nil {
		return nil, nil, err
	}
	mergeBase = strings.TrimSpace(mergeBase)
	switch opts.FSBackend {
	case "git-tree":
		err := verifyGitTree(ctx, dir, mergeBase, headSHA)
		var input *ReviewInput
		if err == nil {
			input, err = committedInput(ctx, dir, dir, mergeBase, opts)
		}
		if err == nil {
			input.FS = tools.NewGitTreeBackend(dir, input.Base, headSHA, input.SensitivePaths())
			return input, func() {}, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		logf("warning: git-tree unavailable, using local worktree: %v", err)
	case "layerfs", "layerfs-strict":
		input, err := committedInput(ctx, dir, dir, mergeBase, opts)
		if err == nil {
			var snap *layerfs.Snapshot
			var release func()
			snap, release, err = syncSnapshot(ctx, input, opts)
			if err == nil {
				var fallback codefs.Backend
				if opts.FSBackend == "layerfs" {
					fallback = tools.NewGitTreeBackend(dir, input.Base, headSHA, input.SensitivePaths())
				}
				input.FS = tools.NewLayerFSBackend(snap, fallback, dir, input.SensitivePaths())
				return input, release, nil
			}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if opts.FSBackend == "layerfs-strict" {
			return nil, nil, fmt.Errorf("prepare LayerFS snapshot: %w", err)
		}
		logf("warning: LayerFS unavailable, using local worktree: %v", err)
	}
	path, cleanup, err := addWorktree(ctx, dir, headSHA)
	if err != nil {
		return nil, nil, err
	}
	input, err := committedInput(ctx, dir, path, mergeBase, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	input.FS = tools.NewLocalBackend(path, dir, input.Base, false, input.SensitivePaths())
	return input, cleanup, nil
}

func newWorktreeDirName(rev string) string {
	return formatWorktreeDirName(os.Getpid(), worktreeSeq.Add(1), randomWorktreeTag(rev))
}

func formatWorktreeDirName(pid int, seq uint64, tag string) string {
	return fmt.Sprintf("w%s-%s-%s", strconv.FormatInt(int64(pid), 36), strconv.FormatUint(seq, 36), tag)
}

func randomWorktreeTag(rev string) string {
	var buf [3]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", rev, time.Now().UnixNano(), os.Getpid())))
	return hex.EncodeToString(sum[:3])
}

func addWorktree(ctx context.Context, dir, headSHA string) (string, func(), error) {
	cache, err := store.CacheDir()
	if err != nil {
		return "", nil, err
	}
	worktrees := filepath.Join(cache, "worktrees")
	if err := ensurePrivateDir(worktrees); err != nil {
		return "", nil, err
	}
	path := filepath.Join(worktrees, newWorktreeDirName(headSHA))
	unlock, err := lockRepo(ctx, dir)
	if err != nil {
		return "", nil, err
	}
	_, _ = gitRun(ctx, dir, "worktree", "prune")
	_, wtErr := gitRun(ctx, dir, "-c", "core.longpaths=true", "worktree", "add", "--detach", path, headSHA)
	if wtErr != nil {
		_ = os.RemoveAll(path)
		pruneCtx, cancelPrune := context.WithTimeout(context.Background(), 30*time.Second)
		_, _ = gitRun(pruneCtx, dir, "worktree", "prune")
		cancelPrune()
	}
	unlock()
	cleanStaleWorktrees(worktrees, 24*time.Hour)
	if wtErr != nil {
		return "", nil, wtErr
	}
	_ = os.Chmod(path, 0o700)
	cleanup := func() { removeWorktree(dir, path) }
	return path, cleanup, nil
}

func committedInput(ctx context.Context, dir, path, mergeBase string, opts PROptions) (*ReviewInput, error) {
	if opts.TargetOnly {
		// Preserve sensitive rename boundaries without materializing a PR patch.
		raw, err := gitRun(ctx, dir, "diff", "--raw", "-z", "--find-renames", "--no-relative", "--no-ext-diff", mergeBase, opts.HeadSHA)
		if err != nil {
			return nil, err
		}
		set, err := parseReviewPaths(raw)
		if err != nil {
			return nil, err
		}
		return &ReviewInput{Mode: ModePR, RepoDir: path, MainDir: dir, Base: mergeBase, MergeBase: mergeBase, BaseTip: opts.BaseSHA, BaseRef: opts.BaseRef, Head: opts.HeadSHA, Diff: set}, nil
	}
	set, err := readDiff(ctx, dir, mergeBase, opts.HeadSHA)
	if err != nil {
		return nil, err
	}
	set.Sort()
	freshness := inspectBaseFreshness(ctx, dir, opts.BaseSHA, mergeBase, opts.HeadSHA)
	input := &ReviewInput{
		Mode:            ModeRange,
		RepoDir:         path,
		MainDir:         dir,
		Base:            mergeBase,
		MergeBase:       mergeBase,
		BaseTip:         opts.BaseSHA,
		BaseRef:         opts.BaseRef,
		BehindBase:      freshness.BehindBase,
		BehindBaseKnown: freshness.BehindBaseKnown,
		MergeStatus:     freshness.MergeStatus,
		ConflictFiles:   freshness.ConflictFiles,
		Head:            opts.HeadSHA,
		Diff:            set,
	}
	if err := committedExclusions(ctx, input, set, opts.GeneratedGlobs); err != nil {
		return nil, err
	}
	input.Rules, err = loadRules(ctx, dir, mergeBase)
	if err != nil {
		return nil, err
	}
	input.Checklists, input.ChecklistWarnings, err = loadChecklistConfig(ctx, dir, mergeBase)
	if err != nil {
		return nil, err
	}
	if opts.PR != nil {
		prCopy := *opts.PR
		input.PR = &prCopy
		input.Mode = ModePR
		if opts.Since != "" {
			if err := prepareSince(ctx, dir, opts.Remote, opts, input); err != nil {
				return nil, err
			}
		}
	}
	return input, nil
}

func committedExclusions(ctx context.Context, input *ReviewInput, set *diff.Set, globs []string) error {
	if input.RepoDir != input.MainDir {
		return applyExclusions(ctx, input.RepoDir, set, globs)
	}
	return applyExclusionsAt(ctx, input.MainDir, input.Head, set, globs)
}

// removeWorktree drops a temporary worktree. The repository lock is waited for
// only briefly: a finished review must not sit behind a long fetch, and
// cleanStaleWorktrees removes whatever this leaves behind.
func removeWorktree(dir, path string) {
	started := time.Now()
	lockCtx, cancelLock := context.WithTimeout(context.Background(), cleanupLockTimeout)
	unlock, err := lockRepo(lockCtx, dir)
	cancelLock()
	if err != nil {
		logf("cleanup of %s skipped: repository lock is busy (%v); cleanStaleWorktrees will remove it", path, err)
		return
	}
	defer unlock()
	removeCtx, cancelRemove := context.WithTimeout(context.Background(), 30*time.Second)
	_, _ = gitRun(removeCtx, dir, "-c", "core.longpaths=true", "worktree", "remove", "--force", path)
	cancelRemove()
	_ = os.RemoveAll(path)
	pruneCtx, cancelPrune := context.WithTimeout(context.Background(), 30*time.Second)
	_, _ = gitRun(pruneCtx, dir, "worktree", "prune")
	cancelPrune()
	if elapsed := time.Since(started); elapsed > cleanupSlowAfter {
		logf("cleanup of %s took %s", path, elapsed)
	}
}

const deadWorktreeMinAge = 5 * time.Minute

func isLowerHex(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func parseWorktreePID(name string) (int, bool) {
	parts := strings.Split(name, "-")
	if len(parts) == 3 && strings.HasPrefix(parts[0], "w") && len(parts[0]) > 1 {
		pid, err1 := strconv.ParseInt(parts[0][1:], 36, 64)
		seq, err2 := strconv.ParseUint(parts[1], 36, 64)
		if err1 == nil && err2 == nil && pid > 0 && pid <= math.MaxInt && seq > 0 && len(parts[2]) >= 4 && len(parts[2]) <= 12 && isLowerHex(parts[2]) {
			return int(pid), true
		}
		return 0, false
	}
	if len(parts) < 4 {
		return 0, false
	}
	ns, err1 := strconv.ParseInt(parts[len(parts)-3], 10, 64)
	pid, err2 := strconv.Atoi(parts[len(parts)-2])
	seq, err3 := strconv.ParseUint(parts[len(parts)-1], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || ns <= 0 || pid <= 0 || seq == 0 {
		return 0, false
	}
	return pid, true
}

func cleanStaleWorktrees(dir string, age time.Duration) {
	cleanStaleWorktreesAt(dir, time.Now(), age, deadWorktreeMinAge, processAlive)
}

func cleanStaleWorktreesAt(dir string, now time.Time, maxAge, deadAge time.Duration, alive func(int) bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	maxCutoff := now.Add(-maxAge)
	deadCutoff := now.Add(-deadAge)
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if pid, ok := parseWorktreePID(entry.Name()); ok && alive != nil {
			if alive(pid) {
				continue
			}
			if info.ModTime().Before(deadCutoff) {
				_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
			}
			continue
		}
		if info.ModTime().Before(maxCutoff) {
			_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}

const sensitivePathReason = "sensitive path"

func sensitiveDiffFile(f *diff.File) diff.File {
	return diff.File{Path: f.Path, OldPath: f.OldPath, Status: f.Status, ExcludedReason: sensitivePathReason}
}

func readDiff(ctx context.Context, dir string, revisions ...string) (*diff.Set, error) {
	args := []string{"diff", "--patch-with-raw", "-z", "--no-color", "--no-ext-diff",
		"--find-renames", "--no-relative", "--src-prefix=a/", "--dst-prefix=b/", "--line-prefix=", "--submodule=short", "-U3"}
	out, err := gitRun(ctx, dir, append(args, revisions...)...)
	if err != nil {
		return nil, err
	}
	return parseReviewDiff(out)
}

func parseReviewDiff(out string) (*diff.Set, error) {
	if out == "" {
		return &diff.Set{}, nil
	}
	// Raw names are NUL-delimited and unaffected by patch quoting or hunk text.
	raw, patch, found := strings.Cut(out, "\x00\x00")
	if !found {
		return nil, fmt.Errorf("missing raw path records in Git diff")
	}
	set, err := diff.Parse([]byte(patch))
	if err != nil {
		return nil, err
	}
	oldPaths, sensitivePaths, err := rawReviewPaths(raw)
	if err != nil {
		return nil, err
	}
	return applyReviewPaths(set, oldPaths, sensitivePaths)
}

type rawKey struct {
	path string
	move byte
}

func parseReviewPaths(raw string) (*diff.Set, error) {
	old, sensitive, err := rawReviewPaths(strings.TrimSuffix(raw, "\x00"))
	if err != nil {
		return nil, err
	}
	set := &diff.Set{}
	for key, src := range old {
		if sensitive[key.path] {
			set.Files = append(set.Files, &diff.File{Path: key.path, OldPath: src, ExcludedReason: sensitivePathReason})
		}
	}
	return set, nil
}

func rawReviewPaths(raw string) (map[rawKey]string, map[string]bool, error) {
	var fields []string
	if raw != "" {
		fields = strings.Split(raw, "\x00")
	}
	oldPaths := make(map[rawKey]string)
	sensitivePaths := make(map[string]bool)
	for len(fields) >= 2 && strings.HasPrefix(fields[0], ":") {
		header := fields[0]
		status := header[strings.LastIndexByte(header, ' ')+1:]
		path, oldPath := fields[1], ""
		fields = fields[2:]
		var move byte
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if len(fields) == 0 {
				return nil, nil, fmt.Errorf("missing destination path in Git diff")
			}
			oldPath, path, fields = path, fields[0], fields[1:]
			move = status[0]
		}
		oldPaths[rawKey{path, move}] = oldPath
		if repopath.DeniedAny(path, oldPath) {
			sensitivePaths[path] = true
		}
	}
	if len(fields) != 0 {
		return nil, nil, fmt.Errorf("raw path records do not match Git diff")
	}
	return oldPaths, sensitivePaths, nil
}

func applyReviewPaths(set *diff.Set, oldPaths map[rawKey]string, sensitivePaths map[string]bool) (*diff.Set, error) {
	seenSensitive := make(map[string]*diff.File)
	kept := set.Files[:0]
	for _, f := range set.Files {
		key := rawKey{path: f.Path}
		switch f.Status {
		case diff.StatusRenamed:
			key.move = 'R'
		case diff.StatusCopied:
			key.move = 'C'
		}
		oldPath, ok := oldPaths[key]
		if !ok && key.move == 0 {
			key.move = 'C'
			oldPath, ok = oldPaths[key]
		}
		if !ok || (key.move == 'R' && f.OldPath != oldPath) || (key.move == 'C' && f.OldPath != "" && f.OldPath != oldPath) {
			return nil, fmt.Errorf("raw path records do not match Git diff")
		}
		if key.move != 0 {
			f.OldPath = oldPath
		}
		if sensitivePaths[f.Path] || repopath.DeniedAny(f.Path, f.OldPath) {
			*f = sensitiveDiffFile(f)
			if prev := seenSensitive[f.Path]; prev != nil {
				if f.OldPath != "" {
					*prev = *f
				}
				continue
			}
			seenSensitive[f.Path] = f
		}
		kept = append(kept, f)
	}
	set.Files = kept
	return set, nil
}

const maxUntrackedBytes = 1024 * 1024

func addUntracked(ctx context.Context, dir string, set *diff.Set) error {
	out, err := gitRun(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	if out == "" {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if f := untrackedFile(root, p); f != nil {
			set.Files = append(set.Files, f)
		}
	}
	return nil
}

func untrackedFile(root *os.Root, path string) *diff.File {
	if path == "" {
		return nil
	}
	excluded := &diff.File{Path: path, Status: diff.StatusAdded}
	if repopath.Denied(path) {
		excluded.ExcludedReason = sensitivePathReason
		return excluded
	}
	rootDir := root
	defer func() {
		if rootDir != root {
			rootDir.Close()
		}
	}()
	parts := strings.Split(path, "/")
	for _, part := range parts[:len(parts)-1] {
		before, err := rootDir.Lstat(part)
		if err != nil || !before.IsDir() {
			return nil
		}
		next, err := rootDir.OpenRoot(part)
		if err != nil {
			return nil
		}
		info, err := next.Stat(".")
		if err != nil || !os.SameFile(before, info) {
			next.Close()
			return nil
		}
		if rootDir != root {
			rootDir.Close()
		}
		rootDir = next
	}
	name := parts[len(parts)-1]
	before, err := rootDir.Lstat(name)
	if err != nil || !before.Mode().IsRegular() {
		return nil
	}
	if before.Size() > maxUntrackedBytes {
		excluded.ExcludedReason = diff.ExclusionSizeLimit
		return excluded
	}
	f, err := rootDir.Open(name)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUntrackedBytes+1))
	if err != nil {
		return nil
	}
	if len(data) > maxUntrackedBytes {
		excluded.ExcludedReason = diff.ExclusionSizeLimit
		return excluded
	}
	return diff.NewAddedFile(path, data)
}

var lockfiles = map[string]bool{
	"package-lock.json": true,
	"pnpm-lock.yaml":    true,
	"yarn.lock":         true,
	"bun.lock":          true,
	"bun.lockb":         true,
	"go.sum":            true,
	"Cargo.lock":        true,
	"poetry.lock":       true,
	"uv.lock":           true,
	"composer.lock":     true,
	"Gemfile.lock":      true,
}

func applyExclusions(ctx context.Context, dir string, set *diff.Set, globs []string) error {
	return applyExclusionsAt(ctx, dir, "", set, globs)
}

func applyExclusionsAt(ctx context.Context, dir, sourceRev string, set *diff.Set, globs []string) error {
	generated, explicitFalse, err := generatedAttrs(ctx, dir, sourceRev, set.Files)
	if err != nil {
		return err
	}
	detectGeneratedFiles(ctx, dir, sourceRev, set.Files, globs, generated, explicitFalse)
	return excludeFiles(set, generated)
}

// ExcludeDiffSet applies source-consistent sensitive-path stripping and
// binary/generated/lockfile/size exclusions to an offline diff.Set.
func ExcludeDiffSet(set *diff.Set) {
	if set == nil {
		return
	}
	_ = excludeFiles(set, nil)
}

func excludeFiles(set *diff.Set, generated map[string]bool) error {
	const maxFileLines, maxReviewLines = 3000, 20000
	total := 0
	for _, f := range set.Files {
		switch {
		case f.ExcludedReason != "":
			continue
		case repopath.DeniedAny(f.Path, f.OldPath):
			*f = sensitiveDiffFile(f)
		case f.Binary:
			f.ExcludedReason = "binary"
		case lockfiles[filepath.Base(filepath.FromSlash(f.Path))]:
			f.ExcludedReason = "lockfile"
		case generated[f.Path] || f.Generated:
			f.Generated = true
			f.ExcludedReason = diff.ExclusionGenerated
		case f.ChangedLines() > maxFileLines:
			f.ExcludedReason = diff.ExclusionSizeLimit
		}
		if f.ExcludedReason == "" {
			total += f.ChangedLines()
		}
	}
	if total > maxReviewLines {
		limitReviewLines(set, maxReviewLines)
	}
	return nil
}

func generatedAttrs(ctx context.Context, dir, sourceRev string, files []*diff.File) (map[string]bool, map[string]bool, error) {
	if sourceRev == "" {
		return checkGeneratedAttrs(ctx, dir, "", files)
	}
	got, explicitFalse, err := checkGeneratedAttrs(ctx, dir, sourceRev, files)
	if err == nil {
		return got, explicitFalse, nil
	}
	if !unsupportedCheckAttrSource(err) {
		return nil, nil, err
	}
	return generatedAttrsViaWorktree(ctx, dir, sourceRev, files)
}

func checkGeneratedAttrs(ctx context.Context, dir, sourceRev string, files []*diff.File) (map[string]bool, map[string]bool, error) {
	out := map[string]bool{}
	explicitFalse := map[string]bool{}
	for start := 0; start < len(files); start += 50 {
		end := start + 50
		if end > len(files) {
			end = len(files)
		}
		args := []string{"check-attr", "-z"}
		if sourceRev != "" {
			args = append(args, "--source", sourceRev)
		}
		args = append(args, "linguist-generated", "linguist-vendored", "--")
		for _, f := range files[start:end] {
			args = append(args, f.Path)
		}
		text, err := gitRun(ctx, dir, args...)
		if err != nil {
			return nil, nil, err
		}
		fields := strings.Split(text, "\x00")
		for i := 0; i+2 < len(fields); i += 3 {
			path := fields[i]
			attr := fields[i+1]
			value := fields[i+2]
			if path == "" {
				continue
			}
			if value != "unspecified" && value != "unset" && value != "false" {
				out[path] = true
			} else if attr == "linguist-generated" && (value == "false" || value == "unset") {
				explicitFalse[path] = true
			}
		}
	}
	return out, explicitFalse, nil
}

func unsupportedCheckAttrSource(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown option") ||
		strings.Contains(msg, "unknown switch") ||
		strings.Contains(msg, "unknown argument")
}

func generatedAttrsViaWorktree(ctx context.Context, dir, sourceRev string, files []*diff.File) (map[string]bool, map[string]bool, error) {
	path, cleanup, err := addWorktree(ctx, dir, sourceRev)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	return checkGeneratedAttrs(ctx, path, "", files)
}

func loadRules(ctx context.Context, dir, base string) ([]RuleFile, error) {
	if base == "" || base == emptyTree {
		return nil, nil
	}
	out, err := gitRun(ctx, dir, "ls-tree", "-r", "-z", base)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range strings.Split(out, "\x00") {
		metadata, p, ok := strings.Cut(entry, "\t")
		mode, _, _ := strings.Cut(metadata, " ")
		if !ok || mode != "100644" && mode != "100755" {
			continue
		}
		if repopath.Denied(p) || strings.ContainsAny(p, "\r\n") {
			continue
		}
		name := filepath.Base(filepath.FromSlash(p))
		if name == "REVIEW.md" || name == "AGENTS.md" || name == "CLAUDE.md" {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return nil, nil
	}
	rules, consumed, err := batchReadBlobs(ctx, dir, base, paths)
	if err == nil {
		return rules, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, p := range paths[consumed:] {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		body, showErr := gitRun(ctx, dir, "show", base+":"+p)
		if showErr != nil || len(body) > MaxRuleFileBytes {
			continue
		}
		rules = append(rules, RuleFile{Path: p, Content: body})
	}
	return rules, nil
}

func batchReadBlobs(ctx context.Context, dir, rev string, paths []string) ([]RuleFile, int, error) {
	cmd, err := gitx.Command(ctx, dir, "cat-file", "--batch")
	if err != nil {
		return nil, 0, err
	}
	var stdin bytes.Buffer
	for _, p := range paths {
		stdin.WriteString(rev)
		stdin.WriteByte(':')
		stdin.WriteString(p)
		stdin.WriteByte('\n')
	}
	cmd.Stdin = &stdin
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	runErr := perf.Run(ctx, cmd)
	rules, consumed, parseErr := parseBatchBlobs(&stdout, paths)
	if runErr != nil {
		return rules, consumed, runErr
	}
	return rules, consumed, parseErr
}

func parseBatchBlobs(rd io.Reader, paths []string) ([]RuleFile, int, error) {
	r := bufio.NewReader(rd)
	rules := make([]RuleFile, 0, len(paths))
	for i, p := range paths {
		header, err := r.ReadString('\n')
		if err != nil {
			return rules, i, fmt.Errorf("cat-file header for %s: %w", p, err)
		}
		header = strings.TrimRight(header, "\r\n")
		if strings.HasSuffix(header, " missing") || strings.HasSuffix(header, " ambiguous") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) != 3 {
			return rules, i, fmt.Errorf("unexpected cat-file header %q for %s", header, p)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 {
			return rules, i, fmt.Errorf("invalid cat-file size %q for %s", fields[2], p)
		}
		if size > MaxRuleFileBytes {
			if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
				return rules, i, fmt.Errorf("short cat-file payload for %s: %w", p, err)
			}
			if b, err := r.ReadByte(); err != nil || b != '\n' {
				return rules, i, fmt.Errorf("missing cat-file trailing newline for %s", p)
			}
			continue
		}
		buf := make([]byte, size)
		if _, err := io.ReadFull(r, buf); err != nil {
			return rules, i, fmt.Errorf("short cat-file payload for %s: %w", p, err)
		}
		if b, err := r.ReadByte(); err != nil || b != '\n' {
			return rules, i, fmt.Errorf("missing cat-file trailing newline for %s", p)
		}
		if fields[1] == "blob" {
			rules = append(rules, RuleFile{Path: p, Content: string(buf)})
		}
	}
	return rules, len(paths), nil
}
