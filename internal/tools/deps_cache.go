package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/pathx"
)

type depCacheKind string

const (
	depCacheNone  depCacheKind = ""
	depCacheGoMod depCacheKind = "gomod"
	depCacheCargo depCacheKind = "cargo"
)

func systemCacheTag(pkg, ver string) string {
	return fmt.Sprintf("[system cache: %s@%s]", pkg, ver)
}

func versionMismatchNote(installed, head string) string {
	return fmt.Sprintf("[dependency version mismatch: installed %s != head %s]", installed, head)
}

// systemDepCacheDisabled reports whether host system cache and live-disk
// dependency helpers must be disabled for strict snapshot isolation.
func (env Env) systemDepCacheDisabled() bool {
	if env.isStrictWorktreeFS() {
		return true
	}
	if env.FS != nil && env.FS.Identity().External {
		if lb, ok := env.FS.(*layerfsBackend); ok && lb.isStrict() {
			return true
		}
		if _, strict := env.FS.(codefs.StrictController); strict {
			return true
		}
	}
	return false
}

// systemCacheNamespace detects explicit gomod/<module>/... or cargo/<crate>/...
// dependency paths (including nested module directories such as sub/gomod/...).
func systemCacheNamespace(input string) (kind depCacheKind, baseDir, rest string, ok bool) {
	slashed := strings.ReplaceAll(input, "\\", "/")
	parts := strings.Split(slashed, "/")
	for i, part := range parts {
		if strings.ContainsAny(part, "*?[") {
			break
		}
		if part == "gomod" || part == "cargo" {
			if i+1 >= len(parts) {
				return depCacheNone, "", "", false
			}
			tail := strings.Join(parts[i+1:], "/")
			if tail == "" {
				return depCacheNone, "", "", false
			}
			return depCacheKind(part), strings.Join(parts[:i], "/"), tail, true
		}
	}
	return depCacheNone, "", "", false
}

// vendorNamespace splits <baseDir>/vendor/<rest> paths before any wildcard.
func vendorNamespace(input string) (baseDir, rest string, ok bool) {
	slashed := strings.ReplaceAll(input, "\\", "/")
	parts := strings.Split(slashed, "/")
	for i, part := range parts {
		if strings.ContainsAny(part, "*?[") {
			break
		}
		if part == "vendor" {
			if i+1 >= len(parts) {
				return "", "", false
			}
			tail := strings.Join(parts[i+1:], "/")
			if tail == "" {
				return "", "", false
			}
			return strings.Join(parts[:i], "/"), tail, true
		}
	}
	return "", "", false
}

func (env Env) systemCacheGlob(glob string) bool {
	if env.systemDepCacheDisabled() {
		return false
	}
	_, _, _, ok := systemCacheNamespace(glob)
	return ok
}

// validateDepGlob validates a dependency glob, blocking NULs, newlines,
// absolute paths, drive prefixes, and any ".." segment anywhere in the glob.
func (env Env) validateDepGlob(glob string) (string, error) {
	if glob == "" {
		return "", policyErrorf("glob is required")
	}
	if strings.ContainsRune(glob, 0) {
		return "", policyErrorf("glob contains a NUL byte")
	}
	if strings.ContainsAny(glob, "\r\n") {
		return "", policyErrorf("glob contains a newline")
	}
	slashed := strings.ReplaceAll(glob, "\\", "/")
	if filepath.IsAbs(glob) || pathpkg.IsAbs(slashed) || (len(slashed) > 1 && slashed[1] == ':') || strings.HasPrefix(slashed, "//") {
		return "", policyErrorf("glob must be relative to the repository")
	}
	rawParts := strings.Split(slashed, "/")
	parts := make([]string, 0, len(rawParts))
	for _, seg := range rawParts {
		if seg == ".." {
			return "", policyErrorf("glob escapes the repository")
		}
		if seg == "" || seg == "." {
			continue
		}
		parts = append(parts, seg)
	}
	if len(parts) == 0 {
		return "", policyErrorf("glob is required")
	}
	literal := make([]string, 0, len(parts))
	for _, seg := range parts {
		if strings.ContainsAny(seg, "*?[") {
			break
		}
		literal = append(literal, seg)
	}
	if len(literal) > 0 {
		if _, err := env.cleanRel(strings.Join(literal, "/")); err != nil {
			return "", err
		}
	}
	return strings.Join(parts, "/"), nil
}

func sanitizeCachePath(s string, roots ...string) string {
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			abs = root
		}
		forms := []string{
			filepath.Clean(root),
			filepath.ToSlash(filepath.Clean(root)),
			filepath.Clean(abs),
			filepath.ToSlash(filepath.Clean(abs)),
			resolvePath(abs),
			filepath.ToSlash(resolvePath(abs)),
		}
		for _, form := range forms {
			if form == "" || form == "." {
				continue
			}
			s = strings.ReplaceAll(s, form, "[system-cache]")
		}
	}
	return s
}

func sanitizeCacheError(err error, roots ...string) error {
	if err == nil {
		return nil
	}
	var pe *pathPolicyError
	if errors.As(err, &pe) {
		return &pathPolicyError{msg: sanitizeCachePath(pe.msg, roots...)}
	}
	return errors.New(sanitizeCachePath(err.Error(), roots...))
}

func validateCacheSegment(s string) error {
	if s == "" || s == "." || s == ".." || strings.ContainsRune(s, 0) || strings.ContainsAny(s, "/\\\r\n:") || strings.Contains(s, "..") {
		return policyErrorf("invalid cache package segment %q", s)
	}
	return nil
}

// readHeadManifest reads a manifest/lockfile strictly from PR head via env.FS
// without polluting env.cache.head (callers cache parsed manifests in
// fileReadCache's dedicated manifest maps).
func (env Env) readHeadManifest(ctx context.Context, rel string) (string, bool, error) {
	clean, err := env.cleanRel(rel)
	if err != nil {
		return "", false, err
	}
	blob, err := env.backend().ReadHead(ctx, clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound") {
			return "", false, nil
		}
		return "", false, err
	}
	if blob.Binary || blob.FromBase || blob.Local {
		return "", false, nil
	}
	return blob.Content, true, nil
}

// hasVendorDir reports whether <baseDir>/vendor exists in PR head, local disk,
// or committed base. When true, vendor/ queries must not mix non-vendored
// GOMODCACHE modules into the repo's vendored dependency tree.
func (env Env) hasVendorDir(ctx context.Context, baseDir string) bool {
	vendorPrefix := "vendor"
	if baseDir != "" {
		vendorPrefix = baseDir + "/vendor"
	}
	if env.cache != nil {
		if exists, ok := env.cache.vendorDirs.get(vendorPrefix); ok {
			return exists
		}
	}
	exists := false
	snapshotFS := env.usesSnapshotFS()
	gitDir, headSHA, baseSHA := env.pinnedGitRepo()

	// 1. Check PR head tree (git-tree / pinned LayerFS).
	if snapshotFS && gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		if blobs, err := gitEnv.treeBlobs(ctx, headSHA, true, vendorPrefix); err == nil && len(blobs) > 0 {
			exists = true
		}
	}

	// 2. Check local disk root (RepoDir for local mode, MainDir for snapshot mode).
	if !exists {
		fsRoot := env.RepoDir
		if snapshotFS {
			fsRoot = env.MainDir
		}
		if fsRoot != "" {
			if root, err := fileRoot(fsRoot); err == nil {
				if vendorDisk, err := env.secureJoin(root, vendorPrefix); err == nil {
					if st, err := os.Stat(vendorDisk); err == nil && st.IsDir() {
						exists = true
					}
				}
			}
		}
	}

	// 3. Check committed base fallback when applicable.
	if !exists && env.canFallbackDependency(vendorPrefix) {
		baseEnv := env
		canCheckBase := !snapshotFS
		if snapshotFS && gitDir != "" && baseSHA != "" {
			baseEnv.RepoDir, baseEnv.Base = gitDir, baseSHA
			canCheckBase = true
		}
		if canCheckBase {
			if blobs, err := baseEnv.baseDependencyBlobs(ctx, vendorPrefix, true); err == nil && len(blobs) > 0 {
				exists = true
			}
		}
	}

	if env.cache != nil {
		env.cache.vendorDirs.put(vendorPrefix, exists)
	}
	return exists
}

// ---- Shared package directory reading & walking ----

func (env Env) readPackageFile(pkgRoot, subRel, logicalRel, cacheRoot string) (FileBlob, error) {
	if subRel == "" {
		return FileBlob{}, fmt.Errorf("read %s: path is a directory; specify a file path or use find_files", logicalRel)
	}
	target, err := env.secureJoin(pkgRoot, subRel)
	if err != nil {
		return FileBlob{}, sanitizeCacheError(err, cacheRoot, pkgRoot)
	}
	info, err := os.Stat(target)
	if err != nil {
		if os.IsNotExist(err) {
			return FileBlob{}, headNotFoundError{msg: fmt.Sprintf("read %s: %s", logicalRel, sanitizeCachePath(env.sanitize(err.Error()), cacheRoot, pkgRoot))}
		}
		return FileBlob{}, fmt.Errorf("read %s: %s", logicalRel, sanitizeCachePath(env.sanitize(err.Error()), cacheRoot, pkgRoot))
	}
	if info.IsDir() {
		return FileBlob{}, fmt.Errorf("read %s: path is a directory; specify a file path or use find_files", logicalRel)
	}
	if !info.Mode().IsRegular() {
		return FileBlob{}, fmt.Errorf("read %s: not a regular file", logicalRel)
	}
	if info.Size() > maxBatchBlobBytes {
		return FileBlob{}, fmt.Errorf("read %s: file size %d exceeds %d-byte limit", logicalRel, info.Size(), maxBatchBlobBytes)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return FileBlob{}, fmt.Errorf("read %s: %s", logicalRel, sanitizeCachePath(env.sanitize(err.Error()), cacheRoot, pkgRoot))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return FileBlob{Size: int64(len(data)), Binary: true}, nil
	}
	return FileBlob{Content: string(data), Size: int64(len(data))}, nil
}

func (env Env) walkPackageRoot(ctx context.Context, pkgRoot, logicalBase, subPrefix, fullGlob, tag, cacheRoot string, count *int) ([]dependencyFile, bool, error) {
	var startDir string
	if subPrefix == "" {
		startDir = pkgRoot
	} else {
		var err error
		startDir, err = env.secureJoin(pkgRoot, subPrefix)
		if err != nil {
			if isPolicyError(err) {
				return nil, false, sanitizeCacheError(err, cacheRoot, pkgRoot)
			}
			return nil, false, nil
		}
	}
	st, err := os.Stat(startDir)
	if err != nil {
		return nil, false, nil
	}
	if !st.IsDir() {
		if st.Mode().IsRegular() && subPrefix != "" {
			logicalRel := logicalBase + "/" + subPrefix
			if !env.deniedPath(subPrefix) && !env.deniedPath(logicalRel) && codefs.MatchGlobSegments(fullGlob, logicalRel) {
				return []dependencyFile{{
					path:   logicalRel,
					root:   pkgRoot,
					subRel: subPrefix,
					tag:    tag,
				}}, false, nil
			}
		}
		return nil, false, nil
	}

	var files []dependencyFile
	hit := false
	active := map[string]bool{}
	var walk func(dir, relInPkg string)
	walk = func(dir, relInPkg string) {
		if *count >= walkEntryCap {
			hit = true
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
			if *count >= walkEntryCap {
				hit = true
				return
			}
			*count++
			subRel := entry.Name()
			if relInPkg != "" {
				subRel = relInPkg + "/" + entry.Name()
			}
			logicalRel := logicalBase + "/" + subRel
			if env.deniedPath(subRel) || env.deniedPath(logicalRel) {
				continue
			}
			full := filepath.Join(dir, entry.Name())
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
			if _, err := env.allowedTarget(pkgRoot, full); err != nil {
				continue
			}
			if isLink {
				info, err = os.Stat(full)
				if err != nil {
					continue
				}
			}
			if info.IsDir() {
				walk(full, subRel)
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if codefs.MatchGlobSegments(fullGlob, logicalRel) {
				files = append(files, dependencyFile{
					path:   logicalRel,
					root:   pkgRoot,
					subRel: subRel,
					tag:    tag,
				})
			}
		}
	}
	walk(startDir, subPrefix)
	if err := ctx.Err(); err != nil {
		return nil, hit, err
	}
	return files, hit, nil
}

// ---- System cache file reads & glob dispatch ----

func (env Env) readSystemDepCacheFile(ctx context.Context, rel string, vendorFallback bool) (cachedHeadFile, bool, error) {
	if env.systemDepCacheDisabled() {
		return cachedHeadFile{}, false, nil
	}
	if vendorFallback {
		baseDir, rest, ok := vendorNamespace(rel)
		if !ok || env.hasVendorDir(ctx, baseDir) {
			return cachedHeadFile{}, false, nil
		}
		return env.readGoModCacheFile(ctx, baseDir, rest, rel, true)
	}
	kind, baseDir, rest, ok := systemCacheNamespace(rel)
	if !ok {
		return cachedHeadFile{}, false, nil
	}
	switch kind {
	case depCacheGoMod:
		return env.readGoModCacheFile(ctx, baseDir, rest, rel, false)
	case depCacheCargo:
		return env.readCargoCacheFile(ctx, baseDir, rest, rel)
	default:
		return cachedHeadFile{}, false, nil
	}
}

func splitGlobLiteralPrefix(glob string) (literal, remainder string) {
	parts := strings.Split(glob, "/")
	i := 0
	for i < len(parts) && !strings.ContainsAny(parts[i], "*?[") {
		i++
	}
	return strings.Join(parts[:i], "/"), strings.Join(parts[i:], "/")
}

func joinLogicalPrefix(baseDir, ns, pkg string) string {
	if baseDir == "" {
		return ns + "/" + pkg
	}
	return baseDir + "/" + ns + "/" + pkg
}

func (env Env) repoHasNamespaceFiles(ctx context.Context, baseDir, ns, cleanGlob string) ([]string, bool, bool, error) {
	nsPrefix := ns
	if baseDir != "" {
		nsPrefix = baseDir + "/" + ns
	}
	if !env.usesSnapshotFS() {
		if env.RepoDir == "" {
			return nil, false, false, nil
		}
		root, err := fileRoot(env.RepoDir)
		if err != nil {
			return nil, false, false, nil
		}
		nsDisk, err := env.secureJoin(root, nsPrefix)
		if err != nil {
			if isPolicyError(err) {
				return nil, false, false, err
			}
			return nil, false, false, nil
		}
		if _, err := os.Stat(nsDisk); err != nil {
			return nil, false, false, nil
		}
		files, err := env.backend().FindFiles(ctx, cleanGlob)
		if err != nil {
			return nil, false, false, nil
		}
		files = env.filterAllowedPaths(files)
		sort.Strings(files)
		return files, len(files) > 0, false, nil
	}
	if gitDir, headSHA, _ := env.pinnedGitRepo(); gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		blobs, err := gitEnv.treeBlobs(ctx, headSHA, true, nsPrefix)
		if err != nil {
			return nil, false, false, err
		}
		var files []string
		hit := false
		for i, b := range blobs {
			if err := ctx.Err(); err != nil {
				return nil, false, hit, err
			}
			if i >= walkEntryCap {
				hit = true
				break
			}
			if codefs.MatchGlobSegments(cleanGlob, b.path) && !env.deniedPath(b.path) {
				files = append(files, b.path)
			}
		}
		sort.Strings(files)
		return files, len(files) > 0, hit, nil
	}
	files, err := env.backend().FindFiles(ctx, cleanGlob)
	if err != nil {
		if env.strictErr() != nil || ctx.Err() != nil {
			return nil, false, false, err
		}
		return nil, false, false, nil
	}
	files = env.filterAllowedPaths(files)
	sort.Strings(files)
	return files, len(files) > 0, false, nil
}

func (env Env) systemCacheDependencyFiles(ctx context.Context, glob string) (depWalkResult, bool, error) {
	if env.systemDepCacheDisabled() {
		return depWalkResult{}, false, nil
	}
	cleanGlob, err := env.validateDepGlob(glob)
	if err != nil {
		return depWalkResult{}, false, err
	}
	kind, baseDir, restGlob, ok := systemCacheNamespace(cleanGlob)
	if !ok {
		return depWalkResult{}, false, nil
	}
	// Tracked repository files under gomod/ or cargo/ always take precedence.
	repoFiles, hasRepo, hit, err := env.repoHasNamespaceFiles(ctx, baseDir, string(kind), cleanGlob)
	if err != nil {
		return depWalkResult{}, false, err
	}
	if hasRepo {
		out := depWalkResult{files: make([]dependencyFile, len(repoFiles)), hit: hit}
		for i, p := range repoFiles {
			out.files[i] = dependencyFile{path: p, fromSnapshot: true}
		}
		return out, true, nil
	}

	switch kind {
	case depCacheGoMod:
		res, err := env.walkGoModGlob(ctx, baseDir, "gomod", restGlob, cleanGlob, false)
		return res, false, err
	case depCacheCargo:
		res, err := env.walkCargoGlob(ctx, baseDir, restGlob, cleanGlob)
		return res, false, err
	default:
		return depWalkResult{}, false, nil
	}
}

// globMayMatchDir reports whether fullGlob could possibly match any file
// beneath dirPath (used to filter pinned Go modules for wildcard globs).
func globMayMatchDir(fullGlob, dirPath string) bool {
	gp := strings.Split(fullGlob, "/")
	dp := strings.Split(dirPath, "/")
	for i := 0; i < len(gp) && i < len(dp); i++ {
		if gp[i] == "**" {
			return true
		}
		ok, err := pathpkg.Match(gp[i], dp[i])
		if err != nil || !ok {
			return false
		}
	}
	return len(gp) >= len(dp) || (len(gp) > 0 && gp[len(gp)-1] == "**")
}
