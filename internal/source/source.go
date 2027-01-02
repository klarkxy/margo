package source

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/layerfs"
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
	WorktreeReused    bool
	FSStats           *perf.FSStats
	FS                codefs.Backend
	Mode              Mode
	RepoDir           string
	MainDir           string
	Base              string
	Head              string
	Diff              *diff.Set
	PR                *PRRef
	Readme            string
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
	// Previously oversized patches currently excluded for another reason.
	DeferredSizePaths []string

	// Cached recursive base tree listing reused to pre-seed tools.treeCache
	// during Prepare, then cleared so ReviewInput never retains duplicate slices.
	baseTreeRev   string
	baseTreeBlobs []tools.TreeBlob
	baseTreeBytes int
}

func (input *ReviewInput) seedAndClearBaseTree(backend codefs.Backend) {
	if input == nil {
		return
	}
	if input.baseTreeRev != "" && len(input.baseTreeBlobs) > 0 {
		tools.SeedGitTreeCache(backend, input.baseTreeRev, input.baseTreeBlobs, input.baseTreeBytes)
	}
	input.baseTreeRev = ""
	input.baseTreeBlobs = nil
	input.baseTreeBytes = 0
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
	OriginalHead   string // Previous published head for a targeted recheck or forced full review.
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

	// Full patches awaiting review at the last published head. Nil means unknown.
	SinceSizeExcluded SizeExclusions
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
		if ctx.Err() == nil && gitx.IsNetworkSubcommand(args) {
			runErr = gitx.WrapNetworkError(runErr, msg)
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
	gitWaitDelay       = 5 * time.Second
)

var logf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "margo: "+format+"\n", args...)
}

// Retry a dropped transfer once with the same refspecs and remaining deadline.
// Stalls, throttling and exhausted retries belong to the policy layer.
func gitFetch(ctx context.Context, dir string, args ...string) (string, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	full := append([]string{
		"-c", fmt.Sprintf("http.lowSpeedLimit=%d", fetchLowSpeedLimit),
		"-c", fmt.Sprintf("http.lowSpeedTime=%d", fetchLowSpeedTime),
	}, args...)
	out, err := gitRun(fetchCtx, dir, full...)
	var transient *gitx.TransientError
	if errors.As(err, &transient) && transient.Interrupted && fetchCtx.Err() == nil {
		out, err = gitRun(fetchCtx, dir, full...)
	}
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	if err != nil && fetchCtx.Err() != nil {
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

func prepareWorktree(ctx context.Context, dir string, opts Options) (prepared *ReviewInput, _ func(), _ error) {
	started := time.Now()
	var fallbackErr error
	defer func() { recordFS(ctx, prepared, opts.FSBackend, fallbackErr, started) }()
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
	var (
		set               *diff.Set
		diffErr           error
		rules             []RuleFile
		checklists        *ChecklistConfig
		checklistWarnings []string
		treeSnap          *baseTreeSnapshot
		rulesErr          error
	)
	var wg sync.WaitGroup
	wg.Go(func() {
		s, err := readDiff(ctx, dir, base)
		if err != nil {
			diffErr = err
			return
		}
		if err := addUntracked(ctx, dir, s); err != nil {
			diffErr = err
			return
		}
		s.Sort()
		if err := applyExclusions(ctx, dir, s, opts.GeneratedGlobs); err != nil {
			diffErr = err
			return
		}
		set = s
	})
	wg.Go(func() {
		r, c, w, snap, err := loadRulesAndChecklists(ctx, dir, base)
		rules, checklists, checklistWarnings, treeSnap, rulesErr = r, c, w, snap, err
	})
	wg.Wait()
	if diffErr != nil {
		return nil, nil, diffErr
	}
	if rulesErr != nil {
		return nil, nil, rulesErr
	}
	input := &ReviewInput{Mode: ModeWorktree, RepoDir: dir, MainDir: dir, Base: base, MergeBase: base, Diff: set, Rules: rules, Checklists: checklists, ChecklistWarnings: checklistWarnings}
	if treeSnap != nil {
		input.Readme = treeSnap.readme
	}
	if treeSnap != nil && treeSnap.blobsComplete {
		input.baseTreeRev = treeSnap.rev
		input.baseTreeBlobs = treeSnap.blobs
		input.baseTreeBytes = treeSnap.rawBytes
	}
	if opts.FSBackend == "layerfs" || opts.FSBackend == "layerfs-strict" {
		snap, release, err := syncWorktreeSnapshot(ctx, input, head, hasHead, opts)
		if err == nil {
			var fallback codefs.Backend
			if opts.FSBackend == "layerfs" {
				fallback = tools.NewLocalBackend(dir, dir, base, true, input.SensitivePaths())
				input.seedAndClearBaseTree(fallback)
			} else {
				input.seedAndClearBaseTree(nil)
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
		fallbackErr = err
		logf("warning: LayerFS worktree snapshot unavailable, using local filesystem: %v", err)
	}
	localFS := tools.NewLocalBackend(dir, dir, base, true, input.SensitivePaths())
	input.seedAndClearBaseTree(localFS)
	input.FS = localFS
	return input, func() {}, nil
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
		restored := input.trackSizeExclusions(ctx, opts.Since, opts.SinceSizeExcluded, nil)
		if rebased {
			if restored {
				input.FullReason = recoveredSize
				return nil
			}
			if incremental, incErr := interdiffAfterRebase(ctx, input, opts); incErr == nil && incremental != nil {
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
	if input.trackSizeExclusions(ctx, opts.Since, opts.SinceSizeExcluded, set) {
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

func interdiffAfterRebase(ctx context.Context, input *ReviewInput, opts PROptions) (*diff.Set, error) {
	dir, remote := input.MainDir, opts.Remote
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
	for _, f := range input.Diff.Files {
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
			sameScope = sameScope && opts.SinceSizeExcluded[f.Path]
		}
		if old == nil || !sameScope || !input.sameRebasedPatch(ctx, opts.SinceMergeBase, old, f) {
			changed.Files = append(changed.Files, f)
		}
	}
	changed.Sort()
	return changed, nil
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
	if baseSHA == "" || headSHA == "" {
		return fmt.Errorf("missing commit SHA")
	}
	specs := [4]string{
		baseSHA + "^{commit}",
		baseSHA + "^{tree}",
		headSHA + "^{commit}",
		headSHA + "^{tree}",
	}
	wantTypes := [4]string{"commit", "tree", "commit", "tree"}
	cmd, err := gitx.Command(ctx, dir, "cat-file", "--batch-check=%(objecttype)")
	if err != nil {
		return err
	}
	cmd.WaitDelay = gitWaitDelay
	cmd.Stdin = strings.NewReader(strings.Join(specs[:], "\n") + "\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := perf.Run(ctx, cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("git cat-file --batch-check: %s", msg)
	}
	lines := strings.Split(strings.TrimRight(stdout.String(), "\r\n"), "\n")
	if len(lines) != len(specs) {
		return fmt.Errorf("git cat-file --batch-check: got %d lines, want %d", len(lines), len(specs))
	}
	for i, line := range lines {
		got := strings.TrimSpace(line)
		if got != wantTypes[i] {
			return fmt.Errorf("git cat-file %s: got %q, want %q", specs[i], got, wantTypes[i])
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
	trimWorktrees(filepath.Join(cache, "checkout-pool"))
}

func prepareCommittedRange(ctx context.Context, dir string, opts PROptions) (prepared *ReviewInput, _ func(), _ error) {
	started := time.Now()
	var fallbackErr error
	defer func() { recordFS(ctx, prepared, opts.FSBackend, fallbackErr, started) }()
	baseSHA, headSHA := opts.BaseSHA, opts.HeadSHA
	mergeBase, err := gitRun(ctx, dir, "merge-base", baseSHA, headSHA)
	if err != nil {
		return nil, nil, err
	}
	mergeBase = strings.TrimSpace(mergeBase)
	if opts.FSBackend == "" {
		opts.FSBackend = store.DefaultFSBackend
	}
	lazy := &reviewCheckout{dir: dir, sha: headSHA}
	if opts.PR != nil {
		lazy.pr = opts.PR.Number
	}
	switch opts.FSBackend {
	case "git-tree":
		var verifyErr, inputErr error
		var input *ReviewInput
		var wg sync.WaitGroup
		wg.Go(func() { verifyErr = verifyGitTree(ctx, dir, mergeBase, headSHA) })
		wg.Go(func() { input, inputErr = committedInput(ctx, dir, dir, mergeBase, opts) })
		wg.Wait()
		err := verifyErr
		if err == nil {
			err = inputErr
		}
		if err == nil {
			gt := tools.WithCheckoutFallback(tools.NewGitTreeBackend(dir, input.Base, headSHA, input.SensitivePaths()), lazy.get)
			input.seedAndClearBaseTree(gt)
			input.FS = gt
			return input, lazy.close, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		fallbackErr = err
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
					fallback = tools.WithCheckoutFallback(tools.NewGitTreeBackend(dir, input.Base, headSHA, input.SensitivePaths()), lazy.get)
					input.seedAndClearBaseTree(fallback)
				} else {
					input.seedAndClearBaseTree(nil)
				}
				input.FS = tools.NewLayerFSBackend(snap, fallback, dir, input.SensitivePaths())
				return input, func() { lazy.close(); release() }, nil
			}
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if opts.FSBackend == "layerfs-strict" {
			return nil, nil, fmt.Errorf("prepare LayerFS snapshot: %w", err)
		}
		fallbackErr = err
		if input != nil {
			if gtErr := verifyGitTree(ctx, dir, input.Base, headSHA); gtErr == nil {
				logf("warning: LayerFS unavailable, using git-tree: %v", err)
				gt := tools.WithCheckoutFallback(tools.NewGitTreeBackend(dir, input.Base, headSHA, input.SensitivePaths()), lazy.get)
				input.seedAndClearBaseTree(gt)
				input.FS = gt
				return input, lazy.close, nil
			} else if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			} else {
				logf("warning: LayerFS unavailable (%v) and git-tree unavailable (%v), using local worktree", err, gtErr)
			}
		} else {
			logf("warning: LayerFS unavailable, using local worktree: %v", err)
		}
	}
	pr := 0
	if opts.PR != nil {
		pr = opts.PR.Number
	}
	path, cleanup, reused, err := leaseWorktree(ctx, dir, headSHA, pr)
	if err != nil {
		return nil, nil, err
	}
	input, err := committedInput(ctx, dir, path, mergeBase, opts)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	input.WorktreeReused = reused
	localFS := tools.NewLocalBackend(path, dir, input.Base, false, input.SensitivePaths())
	input.seedAndClearBaseTree(localFS)
	input.FS = localFS
	return input, cleanup, nil
}

func formatWorktreeDirName(pid int, seq uint64, tag string) string {
	return fmt.Sprintf("w%s-%s-%s", strconv.FormatInt(int64(pid), 36), strconv.FormatUint(seq, 36), tag)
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
		_, readme, err := loadRepositoryContext(ctx, dir, mergeBase, false)
		if err != nil {
			return nil, err
		}
		return &ReviewInput{Mode: ModePR, RepoDir: path, MainDir: dir, Base: mergeBase, MergeBase: mergeBase, BaseTip: opts.BaseSHA, BaseRef: opts.BaseRef, Head: opts.HeadSHA, Diff: set, Readme: readme}, nil
	}
	input := &ReviewInput{
		Mode:      ModeRange,
		RepoDir:   path,
		MainDir:   dir,
		Base:      mergeBase,
		MergeBase: mergeBase,
		BaseTip:   opts.BaseSHA,
		BaseRef:   opts.BaseRef,
		Head:      opts.HeadSHA,
	}
	var (
		set               *diff.Set
		diffErr           error
		freshness         baseFreshness
		rules             []RuleFile
		checklists        *ChecklistConfig
		checklistWarnings []string
		treeSnap          *baseTreeSnapshot
		rulesErr          error
	)
	var wg sync.WaitGroup
	wg.Go(func() {
		s, err := readDiff(ctx, dir, mergeBase, opts.HeadSHA)
		if err != nil {
			diffErr = err
			return
		}
		s.Sort()
		if err := committedExclusions(ctx, input, s, opts.GeneratedGlobs); err != nil {
			diffErr = err
			return
		}
		set = s
	})
	wg.Go(func() {
		freshness = inspectBaseFreshness(ctx, dir, opts.BaseSHA, mergeBase, opts.HeadSHA)
	})
	wg.Go(func() {
		r, c, w, snap, err := loadRulesAndChecklists(ctx, dir, mergeBase)
		rules, checklists, checklistWarnings, treeSnap, rulesErr = r, c, w, snap, err
	})
	wg.Wait()
	if diffErr != nil {
		return nil, diffErr
	}
	if rulesErr != nil {
		return nil, rulesErr
	}
	input.Diff = set
	input.BehindBase = freshness.BehindBase
	input.BehindBaseKnown = freshness.BehindBaseKnown
	input.MergeStatus = freshness.MergeStatus
	input.ConflictFiles = freshness.ConflictFiles
	input.Rules = rules
	input.Checklists = checklists
	input.ChecklistWarnings = checklistWarnings
	if treeSnap != nil {
		input.Readme = treeSnap.readme
	}
	if treeSnap != nil && treeSnap.blobsComplete {
		input.baseTreeRev = treeSnap.rev
		input.baseTreeBlobs = treeSnap.blobs
		input.baseTreeBytes = treeSnap.rawBytes
	}
	if opts.PR != nil {
		prCopy := *opts.PR
		input.PR = &prCopy
		input.Mode = ModePR
		if opts.Since != "" {
			if err := prepareSince(ctx, dir, opts.Remote, opts, input); err != nil {
				return nil, err
			}
		} else if len(opts.SinceSizeExcluded) > 0 {
			// A forced full review still cannot cover generated files.
			input.trackSizeExclusions(ctx, opts.OriginalHead, opts.SinceSizeExcluded, nil)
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

const (
	MaxDiffFileLines   = 3000
	MaxDiffReviewLines = 20000
)

func excludeFiles(set *diff.Set, generated map[string]bool) error {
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
		case f.ChangedLines() > MaxDiffFileLines:
			f.ExcludedReason = diff.ExclusionSizeLimit
		}
		if f.ExcludedReason == "" {
			total += f.ChangedLines()
		}
	}
	if total > MaxDiffReviewLines {
		limitReviewLines(set, MaxDiffReviewLines)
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
	path, cleanup, _, err := leaseWorktree(ctx, dir, sourceRev, 0)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	return checkGeneratedAttrs(ctx, path, "", files)
}

func loadRulesAndChecklists(ctx context.Context, dir, base string) ([]RuleFile, *ChecklistConfig, []string, *baseTreeSnapshot, error) {
	if base == "" || base == emptyTree {
		return nil, nil, nil, nil, nil
	}
	snap, err := loadBaseTreeSnapshot(ctx, dir, base, true)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	var (
		rules             []RuleFile
		rulesErr          error
		checklists        *ChecklistConfig
		checklistWarnings []string
		checklistsErr     error
	)
	var wg sync.WaitGroup
	wg.Go(func() { rules, rulesErr = loadRulesFromPaths(ctx, dir, base, snap.contextPaths) })
	wg.Go(func() {
		checklists, checklistWarnings, checklistsErr = loadChecklistConfigFromTree(ctx, dir, base, snap)
	})
	wg.Wait()
	if rulesErr != nil {
		return nil, nil, nil, snap, rulesErr
	}
	if checklistsErr != nil {
		return nil, nil, nil, snap, checklistsErr
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, err
	}
	rules, snap.readme = splitRepositoryFiles(rules)
	return rules, checklists, checklistWarnings, snap, nil
}

// TrimReadme removes surrounding whitespace and a leading byte order mark.
func TrimReadme(body string) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(body), "\uFEFF"))
}

var readmeNames = []string{"readme.md", "readme", "readme.rst", "readme.txt", "readme.markdown", "readme.adoc"}

func readmeRank(path string) int {
	if strings.Contains(path, "/") {
		return -1
	}
	return slices.Index(readmeNames, strings.ToLower(path))
}

func loadRepositoryContext(ctx context.Context, dir, base string, includeRules bool) ([]RuleFile, string, error) {
	snap, err := loadBaseTreeSnapshot(ctx, dir, base, includeRules)
	if err != nil || snap == nil {
		return nil, "", err
	}
	files, err := loadRulesFromPaths(ctx, dir, base, snap.contextPaths)
	if err != nil {
		return nil, "", err
	}
	rules, readme := splitRepositoryFiles(files)
	return rules, readme, nil
}

func splitRepositoryFiles(files []RuleFile) ([]RuleFile, string) {
	best := len(readmeNames)
	var readme string
	var rules []RuleFile
	for _, file := range files {
		rank := readmeRank(file.Path)
		if rank < 0 {
			rules = append(rules, file)
			continue
		}
		if rank < best && TrimReadme(file.Content) != "" && utf8.ValidString(file.Content) && !strings.ContainsRune(file.Content, 0) {
			best, readme = rank, file.Content
		}
	}
	return rules, readme
}

func loadRulesFromPaths(ctx context.Context, dir, base string, paths []string) ([]RuleFile, error) {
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
	specs := make([]string, len(paths))
	for i, p := range paths {
		specs[i] = rev + ":" + p
	}
	batch, err := gitx.OpenBatch(ctx, dir, specs, gitx.BatchOptions{})
	if err != nil {
		return nil, 0, err
	}
	defer batch.Abort()

	rules, consumed, parseErr := readBatchBlobs(batch, paths)
	if parseErr != nil {
		if errors.Is(parseErr, io.EOF) || errors.Is(parseErr, io.ErrUnexpectedEOF) {
			if closeErr := batch.Close(); closeErr != nil {
				if stderr := batch.Stderr(); stderr != "" {
					return rules, consumed, fmt.Errorf("%w: %s", closeErr, stderr)
				}
				return rules, consumed, closeErr
			}
			if stderr := batch.Stderr(); stderr != "" {
				return rules, consumed, fmt.Errorf("%w: %s", parseErr, stderr)
			}
		}
		_ = batch.Abort()
		return rules, consumed, parseErr
	}
	if err := batch.Close(); err != nil {
		if stderr := batch.Stderr(); stderr != "" {
			return rules, consumed, fmt.Errorf("%w: %s", err, stderr)
		}
		return rules, consumed, err
	}
	return rules, consumed, nil
}

func parseBatchBlobs(rd io.Reader, paths []string) ([]RuleFile, int, error) {
	return readBatchBlobs(gitx.NewBatchStream(rd), paths)
}

func readBatchBlobs(batch *gitx.BatchReader, paths []string) ([]RuleFile, int, error) {
	rules := make([]RuleFile, 0, len(paths))
	for i, p := range paths {
		entry, err := batch.Next()
		if err != nil {
			return rules, i, fmt.Errorf("cat-file header for %s: %w", p, err)
		}
		if entry.Status != gitx.BatchFound {
			continue
		}
		if entry.Size > MaxRuleFileBytes {
			if err := batch.FinishEntry(); err != nil {
				return rules, i, fmt.Errorf("short cat-file payload for %s: %w", p, err)
			}
			continue
		}
		buf := make([]byte, entry.Size)
		if _, err := io.ReadFull(entry.Body, buf); err != nil {
			return rules, i, fmt.Errorf("short cat-file payload for %s: %w", p, err)
		}
		if err := batch.FinishEntry(); err != nil {
			return rules, i, fmt.Errorf("missing cat-file trailing newline for %s: %w", p, err)
		}
		if entry.Type == "blob" {
			rules = append(rules, RuleFile{Path: p, Content: string(buf)})
		}
	}
	return rules, len(paths), nil
}
