package tools

import (
	"context"
	"fmt"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/codefs"
)

// ---- Go module parsing & GOMODCACHE resolution ----

type goModReplace struct {
	newMod    string
	newVer    string
	localPath string
}

type goModVerKey struct {
	mod string
	ver string
}

type goModFile struct {
	dir                 string
	requires            map[string]string
	versionedReplaces   map[goModVerKey]goModReplace
	unversionedReplaces map[string]goModReplace
}

type goModResolution struct {
	origMod   string
	cacheMod  string
	cacheVer  string
	localDir  string // repo-relative dir for local replace ("" means repo root when isLocal is true)
	isLocal   bool
	subPath   string
	isReplace bool
}

func parseGoMod(dir, content string) *goModFile {
	m := &goModFile{
		dir:                 dir,
		requires:            map[string]string{},
		versionedReplaces:   map[goModVerKey]goModReplace{},
		unversionedReplaces: map[string]goModReplace{},
	}
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")

	block := ""
	for _, rawLine := range strings.Split(content, "\n") {
		toks := tokenizeGoModLine(rawLine)
		if len(toks) == 0 {
			continue
		}
		if block != "" {
			if toks[0] == ")" {
				block = ""
				continue
			}
			closing := false
			if toks[len(toks)-1] == ")" {
				closing = true
				toks = toks[:len(toks)-1]
			}
			m.applyDirective(block, toks)
			if closing {
				block = ""
			}
			continue
		}
		kw := toks[0]
		if len(toks) >= 2 && toks[1] == "(" {
			if toks[len(toks)-1] == ")" {
				m.applyDirective(kw, toks[2:len(toks)-1])
				continue
			}
			if kw == "require" || kw == "replace" {
				block = kw
			} else {
				block = "other"
			}
			if len(toks) > 2 {
				m.applyDirective(block, toks[2:])
			}
			continue
		}
		if kw == "require" || kw == "replace" {
			m.applyDirective(kw, toks[1:])
		}
	}
	return m
}

func (m *goModFile) applyDirective(kind string, toks []string) {
	if len(toks) == 0 {
		return
	}
	switch kind {
	case "require":
		if len(toks) >= 2 {
			m.requires[toks[0]] = toks[1]
		}
	case "replace":
		arrow := slices.Index(toks, "=>")
		if arrow < 1 || arrow+1 >= len(toks) {
			return
		}
		left := toks[:arrow]
		right := toks[arrow+1:]
		oldMod := left[0]
		oldVer := ""
		if len(left) >= 2 {
			oldVer = left[1]
		}
		var rep goModReplace
		if len(right) >= 2 {
			rep.newMod = right[0]
			rep.newVer = right[1]
		} else {
			rep.localPath = right[0]
		}
		if oldVer != "" {
			m.versionedReplaces[goModVerKey{mod: oldMod, ver: oldVer}] = rep
		} else {
			m.unversionedReplaces[oldMod] = rep
		}
	}
}

func tokenizeGoModLine(line string) []string {
	var toks []string
	i := 0
	n := len(line)
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		if line[i] == '/' && i+1 < n && line[i+1] == '/' {
			break
		}
		if line[i] == '(' || line[i] == ')' {
			toks = append(toks, line[i:i+1])
			i++
			continue
		}
		if line[i] == '"' {
			i++
			var sb strings.Builder
			for i < n && line[i] != '"' {
				if line[i] == '\\' && i+1 < n {
					i++
				}
				sb.WriteByte(line[i])
				i++
			}
			if i < n && line[i] == '"' {
				i++
			}
			toks = append(toks, sb.String())
			continue
		}
		if line[i] == '`' {
			i++
			start := i
			for i < n && line[i] != '`' {
				i++
			}
			toks = append(toks, line[start:i])
			if i < n && line[i] == '`' {
				i++
			}
			continue
		}
		start := i
		for i < n && line[i] != ' ' && line[i] != '\t' && line[i] != '(' && line[i] != ')' {
			if line[i] == '/' && i+1 < n && line[i+1] == '/' {
				break
			}
			i++
		}
		toks = append(toks, line[start:i])
	}
	return toks
}

func (m *goModFile) knownModules() []string {
	seen := make(map[string]bool, len(m.requires)+len(m.unversionedReplaces)+len(m.versionedReplaces))
	var mods []string
	add := func(mod string) {
		if !seen[mod] {
			seen[mod] = true
			mods = append(mods, mod)
		}
	}
	for mod := range m.requires {
		add(mod)
	}
	for mod := range m.unversionedReplaces {
		add(mod)
	}
	for k := range m.versionedReplaces {
		add(k.mod)
	}
	sort.Strings(mods)
	return mods
}

func (m *goModFile) resolveModule(mod, explicitVer string) (goModResolution, bool, error) {
	reqVer, hasReq := m.requires[mod]
	var rep goModReplace
	hasRep := false
	matchedOldVer := reqVer
	if hasReq {
		if r, ok := m.versionedReplaces[goModVerKey{mod: mod, ver: reqVer}]; ok {
			rep, hasRep = r, true
		}
	}
	if !hasRep {
		if r, ok := m.unversionedReplaces[mod]; ok {
			rep, hasRep = r, true
		}
	}
	// Support standalone versioned replace for transitive modules without a direct require.
	if !hasReq && !hasRep {
		if explicitVer != "" {
			if r, ok := m.versionedReplaces[goModVerKey{mod: mod, ver: explicitVer}]; ok {
				rep, hasRep, matchedOldVer = r, true, explicitVer
			}
		} else {
			var vers []string
			for k := range m.versionedReplaces {
				if k.mod == mod {
					vers = append(vers, k.ver)
				}
			}
			if len(vers) == 1 {
				matchedOldVer = vers[0]
				rep, hasRep = m.versionedReplaces[goModVerKey{mod: mod, ver: matchedOldVer}], true
			} else if len(vers) > 1 {
				sort.Strings(vers)
				return goModResolution{}, true, fmt.Errorf("multiple versioned replaces for %s in go.mod (%s); specify gomod/%s@<version>/...", mod, strings.Join(vers, ", "), mod)
			}
		}
	}
	if !hasReq && !hasRep {
		return goModResolution{}, false, nil
	}
	if hasRep {
		if rep.localPath != "" {
			if explicitVer != "" && matchedOldVer != "" && explicitVer != matchedOldVer {
				return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod pins %s", mod, explicitVer, matchedOldVer)
			}
			localClean, err := cleanLocalReplaceDir(m.dir, rep.localPath)
			if err != nil {
				return goModResolution{}, true, err
			}
			return goModResolution{origMod: mod, localDir: localClean, isLocal: true, isReplace: true}, true, nil
		}
		if explicitVer != "" && explicitVer != matchedOldVer && explicitVer != rep.newVer {
			return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod resolves to %s@%s", mod, explicitVer, rep.newMod, rep.newVer)
		}
		return goModResolution{origMod: mod, cacheMod: rep.newMod, cacheVer: rep.newVer, isReplace: true}, true, nil
	}
	if explicitVer != "" && explicitVer != reqVer {
		return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod pins %s", mod, explicitVer, reqVer)
	}
	return goModResolution{origMod: mod, cacheMod: mod, cacheVer: reqVer}, true, nil
}

// cleanLocalReplaceDir validates a relative go.mod local replace path against
// the repository root. Returns "" for the repository root itself ("." / "./").
func cleanLocalReplaceDir(modDir, target string) (string, error) {
	if target == "" {
		return "", policyErrorf("empty go.mod replace target")
	}
	if strings.ContainsRune(target, 0) || strings.ContainsAny(target, "\r\n") {
		return "", policyErrorf("invalid go.mod replace target")
	}
	slashed := strings.ReplaceAll(target, "\\", "/")
	if filepath.IsAbs(target) || pathpkg.IsAbs(slashed) || (len(slashed) > 1 && slashed[1] == ':') || strings.HasPrefix(slashed, "//") {
		return "", policyErrorf("go.mod local replace escapes the repository")
	}
	joined := pathpkg.Clean(pathpkg.Join(modDir, slashed))
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", policyErrorf("go.mod local replace escapes the repository")
	}
	if joined == "." {
		return "", nil
	}
	return cleanRel(joined)
}

func splitModAtVersion(seg string) (name, ver string) {
	idx := strings.LastIndexByte(seg, '@')
	if idx <= 0 || idx == len(seg)-1 {
		return seg, ""
	}
	return seg[:idx], seg[idx+1:]
}

// matchGoModPath performs longest-prefix matching of rest against modules in m.
func (m *goModFile) matchPath(rest string) (goModResolution, bool, error) {
	segs := strings.Split(rest, "/")
	for i := len(segs); i >= 1; i-- {
		lastMod, explicitVer := splitModAtVersion(segs[i-1])
		candSegs := make([]string, i)
		copy(candSegs, segs[:i-1])
		candSegs[i-1] = lastMod
		cand := strings.Join(candSegs, "/")
		res, ok, err := m.resolveModule(cand, explicitVer)
		if err != nil {
			return goModResolution{}, true, err
		}
		if ok {
			res.subPath = strings.Join(segs[i:], "/")
			return res, true, nil
		}
	}
	return goModResolution{}, false, nil
}

// escapeGoModPath applies Go module cache !x escaping for ASCII uppercase
// letters and rejects invalid path characters.
func escapeGoModPath(mod string) (string, error) {
	if mod == "" || strings.ContainsRune(mod, 0) || strings.ContainsAny(mod, "\r\n\\:") {
		return "", policyErrorf("invalid Go module path %q", mod)
	}
	segs := strings.Split(mod, "/")
	out := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", policyErrorf("invalid Go module path %q", mod)
		}
		out = append(out, escapeBangUpper(seg))
	}
	return strings.Join(out, "/"), nil
}

func escapeGoModVersion(ver string) (string, error) {
	if ver == "" || ver == "." || ver == ".." || strings.ContainsRune(ver, 0) || strings.ContainsAny(ver, "/\\\r\n:") || strings.Contains(ver, "..") {
		return "", policyErrorf("invalid Go module version %q", ver)
	}
	return escapeBangUpper(ver), nil
}

func escapeBangUpper(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (env Env) loadGoMod(ctx context.Context, baseDir string) (*goModFile, error) {
	candidates := []string{"go.mod"}
	if baseDir != "" {
		candidates = []string{pathpkg.Join(baseDir, "go.mod"), "go.mod"}
	}
	for _, rel := range candidates {
		if env.cache != nil {
			if cached, ok := env.cache.goMods.get(rel); ok {
				if cached != nil {
					return cached, nil
				}
				continue
			}
		}
		content, found, err := env.readHeadManifest(ctx, rel)
		if err != nil {
			return nil, err
		}
		if !found {
			if env.cache != nil {
				env.cache.goMods.put(rel, nil)
			}
			continue
		}
		modDir := pathpkg.Dir(rel)
		if modDir == "." {
			modDir = ""
		}
		parsed := parseGoMod(modDir, content)
		if env.cache != nil {
			env.cache.goMods.put(rel, parsed)
		}
		return parsed, nil
	}
	return nil, nil
}

// goModCacheDirs returns the read-only Go module cache root matching Go's own
// precedence without spawning any subprocess:
// env GOMODCACHE -> go/env GOMODCACHE -> first GOPATH entry -> first go/env GOPATH entry -> ~/go/pkg/mod.
func (env Env) goModCacheDirs() []string {
	firstGoPathMod := func(gp string) string {
		for _, p := range filepath.SplitList(gp) {
			p = strings.TrimSpace(p)
			if p != "" {
				return filepath.Clean(filepath.Join(p, "pkg", "mod"))
			}
		}
		return ""
	}
	if v := strings.TrimSpace(os.Getenv("GOMODCACHE")); v != "" {
		return []string{filepath.Clean(v)}
	}
	goEnvMap := env.readGoEnvFile()
	if v := strings.TrimSpace(goEnvMap["GOMODCACHE"]); v != "" {
		return []string{filepath.Clean(v)}
	}
	if gp := strings.TrimSpace(os.Getenv("GOPATH")); gp != "" {
		if d := firstGoPathMod(gp); d != "" {
			return []string{d}
		}
	}
	if gp := strings.TrimSpace(goEnvMap["GOPATH"]); gp != "" {
		if d := firstGoPathMod(gp); d != "" {
			return []string{d}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return []string{filepath.Clean(filepath.Join(home, "go", "pkg", "mod"))}
	}
	return nil
}

func (env Env) readGoEnvFile() map[string]string {
	goenvPath := strings.TrimSpace(os.Getenv("GOENV"))
	if strings.EqualFold(goenvPath, "off") {
		return nil
	}
	if goenvPath == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil || cfgDir == "" {
			return nil
		}
		goenvPath = filepath.Join(cfgDir, "go", "env")
	}
	if env.cache != nil {
		if m, ok := env.cache.goEnvs.get(goenvPath); ok {
			return m
		}
	}
	data, err := os.ReadFile(goenvPath)
	out := map[string]string{}
	if err == nil {
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
				v = v[1 : len(v)-1]
			}
			if k != "" {
				out[k] = v
			}
		}
	}
	if env.cache != nil {
		env.cache.goEnvs.put(goenvPath, out)
	}
	return out
}

func (env Env) locateGoModDir(mod, ver string) (cacheRoot, pkgRoot string, found bool, err error) {
	escMod, err := escapeGoModPath(mod)
	if err != nil {
		return "", "", false, err
	}
	escVer, err := escapeGoModVersion(ver)
	if err != nil {
		return "", "", false, err
	}
	relDir := filepath.FromSlash(escMod + "@" + escVer)
	for _, dir := range env.goModCacheDirs() {
		st, statErr := os.Stat(dir)
		if statErr != nil || !st.IsDir() {
			continue
		}
		canonCache, rootErr := fileRoot(dir)
		if rootErr != nil {
			continue
		}
		candidate := filepath.Join(canonCache, relDir)
		canonPkg, rerr := resolvePathStrict(candidate)
		if rerr != nil {
			continue
		}
		if _, err := env.allowedTarget(canonCache, canonPkg); err != nil {
			return canonCache, "", false, err
		}
		pkgSt, pkgErr := os.Stat(canonPkg)
		if pkgErr != nil || !pkgSt.IsDir() {
			continue
		}
		return canonCache, canonPkg, true, nil
	}
	return "", "", false, nil
}

func (env Env) readGoModCacheFile(ctx context.Context, baseDir, rest, logicalRel string, silentIfUndeclared bool) (cachedHeadFile, bool, error) {
	gm, err := env.loadGoMod(ctx, baseDir)
	if err != nil {
		return cachedHeadFile{}, true, err
	}
	if gm == nil {
		if silentIfUndeclared {
			return cachedHeadFile{}, false, nil
		}
		return cachedHeadFile{}, true, headNotFoundError{msg: fmt.Sprintf("read %s: go.mod not found in repository head", logicalRel)}
	}
	res, matched, err := gm.matchPath(rest)
	if err != nil {
		return cachedHeadFile{}, true, fmt.Errorf("read %s: %w", logicalRel, err)
	}
	if !matched {
		if silentIfUndeclared {
			return cachedHeadFile{}, false, nil
		}
		return cachedHeadFile{}, true, headNotFoundError{msg: fmt.Sprintf("read %s: module is not declared in go.mod", logicalRel)}
	}
	if res.isLocal {
		if res.subPath == "" {
			return cachedHeadFile{}, true, fmt.Errorf("read %s: path is a directory; specify a file path or use find_files", logicalRel)
		}
		joined := res.subPath
		displayDir := "."
		if res.localDir != "" {
			joined = pathpkg.Join(res.localDir, res.subPath)
			displayDir = res.localDir
		}
		repoRel, err := env.cleanRel(joined)
		if err != nil {
			return cachedHeadFile{}, true, err
		}
		blob, err := env.backend().ReadHead(ctx, repoRel)
		if err != nil {
			return cachedHeadFile{}, true, err
		}
		entry := cachedHeadFile{
			blob:        blob,
			origin:      fmt.Sprintf("[dependency replace: %s -> %s]", res.origMod, displayDir),
			systemCache: true,
		}
		if !env.usesSnapshotFS() && env.RepoDir != "" && (env.FS == nil || !env.FS.IsFrozen()) {
			if root, rerr := fileRoot(env.RepoDir); rerr == nil {
				entry.cacheRoot = root
				entry.cacheSubRel = repoRel
			}
		}
		return entry, true, nil
	}
	cacheRoot, pkgRoot, found, err := env.locateGoModDir(res.cacheMod, res.cacheVer)
	if err != nil {
		return cachedHeadFile{}, true, sanitizeCacheError(err, cacheRoot)
	}
	if !found {
		return cachedHeadFile{}, true, headNotFoundError{
			msg: fmt.Sprintf("read %s: dependency %s@%s is not present in local Go module cache", logicalRel, res.cacheMod, res.cacheVer),
		}
	}
	blob, err := env.readPackageFile(pkgRoot, res.subPath, logicalRel, cacheRoot)
	if err != nil {
		return cachedHeadFile{}, true, err
	}
	return cachedHeadFile{
		blob:        blob,
		origin:      systemCacheTag(res.cacheMod, res.cacheVer),
		systemCache: true,
		cacheRoot:   pkgRoot,
		cacheSubRel: res.subPath,
	}, true, nil
}

func (env Env) walkGoModGlob(ctx context.Context, baseDir, ns, restGlob, fullGlob string, silentIfUndeclared bool) (depWalkResult, error) {
	if env.systemDepCacheDisabled() {
		return depWalkResult{}, nil
	}
	cleanFull, err := env.validateDepGlob(fullGlob)
	if err != nil {
		return depWalkResult{}, err
	}
	fullGlob = cleanFull
	gm, err := env.loadGoMod(ctx, baseDir)
	if err != nil {
		return depWalkResult{}, err
	}
	if gm == nil {
		if silentIfUndeclared {
			return depWalkResult{}, nil
		}
		return depWalkResult{notes: []string{"[system cache: go.mod not found in repository head]"}}, nil
	}
	litRest, _ := splitGlobLiteralPrefix(restGlob)

	type target struct {
		res         goModResolution
		logicalBase string
		subPrefix   string
	}
	var targets []target
	if litRest != "" {
		res, matched, err := gm.matchPath(litRest)
		if err != nil {
			return depWalkResult{}, err
		}
		if matched {
			modSegCount := len(strings.Split(res.origMod, "/"))
			litSegs := strings.Split(litRest, "/")
			logicalMod := res.origMod
			if modSegCount <= len(litSegs) {
				logicalMod = strings.Join(litSegs[:modSegCount], "/")
			}
			targets = append(targets, target{
				res:         res,
				logicalBase: joinLogicalPrefix(baseDir, ns, logicalMod),
				subPrefix:   res.subPath,
			})
		}
	}
	if len(targets) == 0 {
		for _, mod := range gm.knownModules() {
			if litRest != "" && !strings.HasPrefix(mod+"/", litRest+"/") {
				continue
			}
			modLogical := joinLogicalPrefix(baseDir, ns, mod)
			if !globMayMatchDir(fullGlob, modLogical) {
				continue
			}
			res, ok, err := gm.resolveModule(mod, "")
			if err != nil || !ok {
				continue
			}
			targets = append(targets, target{
				res:         res,
				logicalBase: modLogical,
			})
		}
	}
	if len(targets) == 0 {
		if silentIfUndeclared {
			return depWalkResult{}, nil
		}
		if litRest != "" {
			return depWalkResult{notes: []string{fmt.Sprintf("[system cache: module %q is not declared in go.mod]", litRest)}}, nil
		}
		return depWalkResult{notes: []string{"[system cache: no matching modules declared in go.mod]"}}, nil
	}

	var out depWalkResult
	noteSeen := map[string]bool{}
	addNote := func(n string) {
		if n != "" && !noteSeen[n] {
			noteSeen[n] = true
			out.notes = append(out.notes, n)
		}
	}
	count := 0
	for _, t := range targets {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if t.res.isLocal {
			localFiles, hit, err := env.walkLocalReplace(ctx, t.res.localDir, t.logicalBase, fullGlob, &count)
			if err != nil {
				return out, err
			}
			if hit {
				out.hit = true
			}
			if len(localFiles) > 0 {
				displayDir := "."
				if t.res.localDir != "" {
					displayDir = t.res.localDir
				}
				addNote(fmt.Sprintf("[dependency replace: %s -> %s]", t.res.origMod, displayDir))
				out.files = append(out.files, localFiles...)
			}
			if out.hit {
				break
			}
			continue
		}
		cacheRoot, pkgRoot, found, err := env.locateGoModDir(t.res.cacheMod, t.res.cacheVer)
		if err != nil {
			return out, sanitizeCacheError(err, cacheRoot)
		}
		if !found {
			addNote(fmt.Sprintf("[system cache: %s@%s not present in local Go module cache]", t.res.cacheMod, t.res.cacheVer))
			continue
		}
		tag := systemCacheTag(t.res.cacheMod, t.res.cacheVer)
		files, hit, err := env.walkPackageRoot(ctx, pkgRoot, t.logicalBase, t.subPrefix, fullGlob, "", cacheRoot, &count)
		if err != nil {
			return out, err
		}
		if hit {
			out.hit = true
		}
		addNote(tag)
		out.files = append(out.files, files...)
		if out.hit {
			break
		}
	}
	sort.Slice(out.files, func(i, j int) bool { return out.files[i].path < out.files[j].path })
	return out, nil
}

func (env Env) walkLocalReplace(ctx context.Context, localDir, logicalBase, fullGlob string, count *int) ([]dependencyFile, bool, error) {
	if gitDir, headSHA, _ := env.pinnedGitRepo(); gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		var blobs []dependencyFile
		var err error
		if localDir == "" {
			blobs, err = gitEnv.treeBlobs(ctx, headSHA, true)
		} else {
			blobs, err = gitEnv.treeBlobs(ctx, headSHA, true, localDir)
		}
		if err != nil {
			return nil, false, err
		}
		var out []dependencyFile
		hit := false
		for _, b := range blobs {
			if err := ctx.Err(); err != nil {
				return out, hit, err
			}
			if *count >= walkEntryCap {
				hit = true
				break
			}
			*count++
			sub := b.path
			if localDir != "" {
				var ok bool
				sub, ok = strings.CutPrefix(b.path, localDir+"/")
				if !ok {
					continue
				}
			}
			if env.deniedPath(b.path) || env.deniedPath(sub) {
				continue
			}
			logicalRel := logicalBase + "/" + sub
			if codefs.MatchGlobSegments(fullGlob, logicalRel) {
				out = append(out, dependencyFile{path: logicalRel, oid: b.oid, fromSnapshot: true})
			}
		}
		return out, hit, nil
	}
	findGlob := "**/*"
	if localDir != "" {
		findGlob = localDir + "/**"
	}
	files, err := env.backend().FindFiles(ctx, findGlob)
	if err != nil {
		if !env.usesSnapshotFS() && env.RepoDir != "" {
			root, rerr := fileRoot(env.RepoDir)
			if rerr != nil {
				return nil, false, rerr
			}
			pkgRoot := root
			if localDir != "" {
				pkgRoot, err = env.secureJoin(root, localDir)
				if err != nil {
					return nil, false, err
				}
			}
			return env.walkPackageRoot(ctx, pkgRoot, logicalBase, "", fullGlob, "", root, count)
		}
		return nil, false, err
	}
	relFiles := env.filterAllowedPaths(files)
	var out []dependencyFile
	hit := false
	for _, p := range relFiles {
		if err := ctx.Err(); err != nil {
			return out, hit, err
		}
		if *count >= walkEntryCap {
			hit = true
			break
		}
		*count++
		sub := p
		if localDir != "" {
			var ok bool
			sub, ok = strings.CutPrefix(p, localDir+"/")
			if !ok {
				continue
			}
		}
		if env.deniedPath(sub) {
			continue
		}
		logicalRel := logicalBase + "/" + sub
		if codefs.MatchGlobSegments(fullGlob, logicalRel) {
			out = append(out, dependencyFile{path: logicalRel, repoRel: p, fromSnapshot: true})
		}
	}
	return out, hit, nil
}

// ---- Rust Cargo.lock parsing & CARGO_HOME/registry/src resolution ----

type cargoPackage struct {
	name         string
	version      string
	source       string
	dependencies []string
}

type cargoLockFile struct {
	packages []cargoPackage
}

func parseCargoLock(content string) *cargoLockFile {
	lf := &cargoLockFile{}
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")

	var cur *cargoPackage
	inDeps := false
	flush := func() {
		if cur != nil && cur.name != "" && cur.version != "" {
			lf.packages = append(lf.packages, *cur)
		}
		cur = nil
		inDeps = false
	}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(stripTOMLComment(rawLine))
		if line == "" {
			continue
		}
		if line == "[[package]]" {
			flush()
			cur = &cargoPackage{}
			continue
		}
		if strings.HasPrefix(line, "[") {
			flush()
			continue
		}
		if cur == nil {
			continue
		}
		if inDeps {
			strs, closed := extractTOMLStringsAndClose(line)
			cur.dependencies = append(cur.dependencies, strs...)
			if closed {
				inDeps = false
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "name":
			cur.name = parseTOMLString(v)
		case "version":
			cur.version = parseTOMLString(v)
		case "source":
			cur.source = parseTOMLString(v)
		case "dependencies":
			if idx := strings.IndexByte(v, '['); idx >= 0 {
				strs, closed := extractTOMLStringsAndClose(v[idx+1:])
				cur.dependencies = append(cur.dependencies, strs...)
				if !closed {
					inDeps = true
				}
			}
		}
	}
	flush()
	return lf
}

func stripTOMLComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDouble {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		if c == '"' {
			inDouble = true
		} else if c == '\'' {
			inSingle = true
		} else if c == '#' {
			return s[:i]
		}
	}
	return s
}

func parseTOMLString(v string) string {
	v = strings.TrimSpace(v)
	if len(v) < 2 {
		return ""
	}
	if v[0] == '"' {
		var sb strings.Builder
		for i := 1; i < len(v); i++ {
			if v[i] == '\\' && i+1 < len(v) {
				i++
				switch v[i] {
				case 'n':
					sb.WriteByte('\n')
				case 't':
					sb.WriteByte('\t')
				case 'r':
					sb.WriteByte('\r')
				default:
					sb.WriteByte(v[i])
				}
				continue
			}
			if v[i] == '"' {
				return sb.String()
			}
			sb.WriteByte(v[i])
		}
		return sb.String()
	}
	if v[0] == '\'' {
		if end := strings.IndexByte(v[1:], '\''); end >= 0 {
			return v[1 : 1+end]
		}
	}
	return ""
}

func extractTOMLStringsAndClose(s string) ([]string, bool) {
	var out []string
	i := 0
	for i < len(s) {
		switch s[i] {
		case '"':
			i++
			var sb strings.Builder
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				sb.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '"' {
				i++
			}
			out = append(out, sb.String())
		case '\'':
			i++
			start := i
			for i < len(s) && s[i] != '\'' {
				i++
			}
			out = append(out, s[start:i])
			if i < len(s) && s[i] == '\'' {
				i++
			}
		case ']':
			return out, true
		default:
			i++
		}
	}
	return out, false
}

func normalizeCargoName(name string) string {
	return strings.ReplaceAll(strings.ToLower(name), "_", "-")
}

func isCargoRegistrySource(src string) bool {
	return strings.HasPrefix(src, "registry+") || strings.HasPrefix(src, "sparse+")
}

func (lf *cargoLockFile) resolveCrate(rawName, explicitVer string) (name, version, source string, found bool, err error) {
	var exactMatches []cargoPackage
	var normMatches []cargoPackage
	wantNorm := normalizeCargoName(rawName)
	for _, pkg := range lf.packages {
		if !isCargoRegistrySource(pkg.source) {
			continue
		}
		if pkg.name == rawName {
			exactMatches = append(exactMatches, pkg)
		} else if normalizeCargoName(pkg.name) == wantNorm {
			normMatches = append(normMatches, pkg)
		}
	}
	matches := exactMatches
	if len(matches) == 0 {
		matches = normMatches
	}
	if len(matches) == 0 {
		return "", "", "", false, nil
	}
	type triple struct{ name, ver, src string }
	seen := map[triple]bool{}
	var uniq []triple
	for _, pkg := range matches {
		t := triple{pkg.name, pkg.version, pkg.source}
		if !seen[t] {
			seen[t] = true
			uniq = append(uniq, t)
		}
	}
	sort.Slice(uniq, func(i, j int) bool {
		if uniq[i].name != uniq[j].name {
			return uniq[i].name < uniq[j].name
		}
		if uniq[i].ver != uniq[j].ver {
			return uniq[i].ver < uniq[j].ver
		}
		return uniq[i].src < uniq[j].src
	})
	if explicitVer != "" {
		var verMatches []triple
		for _, u := range uniq {
			if u.ver == explicitVer {
				verMatches = append(verMatches, u)
			}
		}
		if len(verMatches) == 1 {
			return verMatches[0].name, verMatches[0].ver, verMatches[0].src, true, nil
		}
		if len(verMatches) > 1 {
			return "", "", "", true, fmt.Errorf("crate %q version %s appears in multiple registries in Cargo.lock", verMatches[0].name, explicitVer)
		}
		vers := make([]string, len(uniq))
		for i, u := range uniq {
			vers[i] = u.ver
		}
		return "", "", "", true, fmt.Errorf("crate %q version %s is not pinned in Cargo.lock (pinned: %s)", uniq[0].name, explicitVer, strings.Join(vers, ", "))
	}
	if len(uniq) == 1 {
		return uniq[0].name, uniq[0].ver, uniq[0].src, true, nil
	}
	// Disambiguate multiple versions via direct workspace dependencies.
	var direct []triple
	directSeen := map[triple]bool{}
	for _, pkg := range lf.packages {
		if pkg.source != "" {
			continue
		}
		for _, dep := range pkg.dependencies {
			fields := strings.Fields(dep)
			if len(fields) < 2 {
				continue
			}
			if normalizeCargoName(fields[0]) == wantNorm {
				depSrc := ""
				if len(fields) >= 3 && strings.HasPrefix(fields[2], "(") && strings.HasSuffix(fields[2], ")") {
					depSrc = fields[2][1 : len(fields[2])-1]
				}
				for _, u := range uniq {
					if u.ver == fields[1] && (depSrc == "" || depSrc == u.src) && !directSeen[u] {
						directSeen[u] = true
						direct = append(direct, u)
					}
				}
			}
		}
	}
	if len(direct) == 1 {
		return direct[0].name, direct[0].ver, direct[0].src, true, nil
	}
	vers := make([]string, len(uniq))
	for i, u := range uniq {
		vers[i] = u.ver
	}
	return "", "", "", true, fmt.Errorf("multiple versions of crate %q in Cargo.lock (%s); specify cargo/%s@<version>/...", uniq[0].name, strings.Join(vers, ", "), uniq[0].name)
}

func (env Env) loadCargoLock(ctx context.Context, baseDir string) (*cargoLockFile, error) {
	candidates := []string{"Cargo.lock"}
	if baseDir != "" {
		candidates = []string{pathpkg.Join(baseDir, "Cargo.lock"), "Cargo.lock"}
	}
	for _, rel := range candidates {
		if env.cache != nil {
			if cached, ok := env.cache.cargoLocks.get(rel); ok {
				if cached != nil {
					return cached, nil
				}
				continue
			}
		}
		content, found, err := env.readHeadManifest(ctx, rel)
		if err != nil {
			return nil, err
		}
		if !found {
			if env.cache != nil {
				env.cache.cargoLocks.put(rel, nil)
			}
			continue
		}
		parsed := parseCargoLock(content)
		if env.cache != nil {
			env.cache.cargoLocks.put(rel, parsed)
		}
		return parsed, nil
	}
	return nil, nil
}

func cargoRegistrySrcDir() string {
	if ch := strings.TrimSpace(os.Getenv("CARGO_HOME")); ch != "" {
		return filepath.Join(filepath.Clean(ch), "registry", "src")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cargo", "registry", "src")
	}
	return ""
}

// cargoIndexDirMatchesSource checks whether a Cargo registry/src index
// directory name matches the Cargo.lock package source URL.
func cargoIndexDirMatchesSource(idxName, source string) (matches bool, priority int) {
	lowerIdx := strings.ToLower(idxName)
	rawURL := source
	rawURL = strings.TrimPrefix(rawURL, "registry+")
	rawURL = strings.TrimPrefix(rawURL, "sparse+")
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return true, 2
	}
	host := strings.ToLower(u.Hostname())
	// crates.io uses registry+https://github.com/rust-lang/crates.io-index in Cargo.lock
	// but caches under index.crates.io-* (sparse) or github.com-* (git index).
	isCratesIO := (host == "github.com" && strings.Contains(strings.ToLower(u.Path), "crates.io-index")) || host == "index.crates.io"
	if isCratesIO {
		if strings.HasPrefix(lowerIdx, "index.crates.io-") {
			return true, 0
		}
		if strings.HasPrefix(lowerIdx, "github.com-") {
			return true, 1
		}
		return false, 9
	}
	if strings.HasPrefix(lowerIdx, host+"-") {
		return true, 0
	}
	return false, 9
}

func (env Env) locateCargoCrateDir(name, version, source string) (cacheRoot, pkgRoot string, found bool, err error) {
	if err := validateCacheSegment(name); err != nil {
		return "", "", false, err
	}
	if err := validateCacheSegment(version); err != nil {
		return "", "", false, err
	}
	regSrc := cargoRegistrySrcDir()
	if regSrc == "" {
		return "", "", false, nil
	}
	st, statErr := os.Stat(regSrc)
	if statErr != nil || !st.IsDir() {
		return "", "", false, nil
	}
	canonReg, rootErr := fileRoot(regSrc)
	if rootErr != nil {
		return "", "", false, nil
	}
	entries, readErr := os.ReadDir(canonReg)
	if readErr != nil {
		return "", "", false, nil
	}
	type idxCandidate struct {
		name     string
		priority int
	}
	var dirs []idxCandidate
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if ok, prio := cargoIndexDirMatchesSource(e.Name(), source); ok {
			dirs = append(dirs, idxCandidate{name: e.Name(), priority: prio})
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		if dirs[i].priority != dirs[j].priority {
			return dirs[i].priority < dirs[j].priority
		}
		return dirs[i].name < dirs[j].name
	})
	crateDirName := name + "-" + version
	var matched []string
	bestPrio := -1
	for _, idx := range dirs {
		if bestPrio >= 0 && idx.priority > bestPrio {
			break
		}
		candidate := filepath.Join(canonReg, idx.name, crateDirName)
		canonPkg, rerr := resolvePathStrict(candidate)
		if rerr != nil {
			continue
		}
		if _, err := env.allowedTarget(canonReg, canonPkg); err != nil {
			return canonReg, "", false, err
		}
		pkgSt, pkgErr := os.Stat(canonPkg)
		if pkgErr != nil || !pkgSt.IsDir() {
			continue
		}
		if bestPrio < 0 {
			bestPrio = idx.priority
		}
		matched = append(matched, canonPkg)
	}
	if len(matched) == 0 {
		return "", "", false, nil
	}
	if len(matched) > 1 {
		// Multiple directories for the same crates.io host (e.g. Cargo 1.85 hash
		// migration) carry identical crates.io content; return the first deterministically.
		// For custom registries with multiple matching hosts at equal priority, still prefer deterministic match.
		return canonReg, matched[0], true, nil
	}
	return canonReg, matched[0], true, nil
}

func (env Env) readCargoCacheFile(ctx context.Context, baseDir, rest, logicalRel string) (cachedHeadFile, bool, error) {
	cl, err := env.loadCargoLock(ctx, baseDir)
	if err != nil {
		return cachedHeadFile{}, true, err
	}
	if cl == nil {
		return cachedHeadFile{}, true, headNotFoundError{msg: fmt.Sprintf("read %s: Cargo.lock not found in repository head", logicalRel)}
	}
	firstSeg, subPath, _ := strings.Cut(rest, "/")
	crateRaw, explicitVer := splitModAtVersion(firstSeg)
	name, ver, src, foundInLock, err := cl.resolveCrate(crateRaw, explicitVer)
	if err != nil {
		return cachedHeadFile{}, true, fmt.Errorf("read %s: %w", logicalRel, err)
	}
	if !foundInLock {
		return cachedHeadFile{}, true, headNotFoundError{msg: fmt.Sprintf("read %s: crate %q is not declared in Cargo.lock", logicalRel, crateRaw)}
	}
	cacheRoot, pkgRoot, foundOnDisk, err := env.locateCargoCrateDir(name, ver, src)
	if err != nil {
		return cachedHeadFile{}, true, sanitizeCacheError(err, cacheRoot)
	}
	if !foundOnDisk {
		return cachedHeadFile{}, true, headNotFoundError{
			msg: fmt.Sprintf("read %s: dependency %s@%s is not present in local Cargo registry cache", logicalRel, name, ver),
		}
	}
	blob, err := env.readPackageFile(pkgRoot, subPath, logicalRel, cacheRoot)
	if err != nil {
		return cachedHeadFile{}, true, err
	}
	return cachedHeadFile{
		blob:        blob,
		origin:      systemCacheTag(name, ver),
		systemCache: true,
		cacheRoot:   pkgRoot,
		cacheSubRel: subPath,
	}, true, nil
}

func (env Env) walkCargoGlob(ctx context.Context, baseDir, restGlob, fullGlob string) (depWalkResult, error) {
	if env.systemDepCacheDisabled() {
		return depWalkResult{}, nil
	}
	cl, err := env.loadCargoLock(ctx, baseDir)
	if err != nil {
		return depWalkResult{}, err
	}
	if cl == nil {
		return depWalkResult{notes: []string{"[system cache: Cargo.lock not found in repository head]"}}, nil
	}
	litRest, _ := splitGlobLiteralPrefix(restGlob)
	firstSeg, subPrefix, _ := strings.Cut(litRest, "/")
	if firstSeg == "" {
		return depWalkResult{notes: []string{"[system cache: specify a crate name under cargo/<crate>/...]"}}, nil
	}
	crateRaw, explicitVer := splitModAtVersion(firstSeg)
	name, ver, src, foundInLock, err := cl.resolveCrate(crateRaw, explicitVer)
	if err != nil {
		return depWalkResult{notes: []string{fmt.Sprintf("[system cache: %s]", err.Error())}}, nil
	}
	if !foundInLock {
		return depWalkResult{notes: []string{fmt.Sprintf("[system cache: crate %q is not declared in Cargo.lock]", crateRaw)}}, nil
	}
	cacheRoot, pkgRoot, foundOnDisk, err := env.locateCargoCrateDir(name, ver, src)
	if err != nil {
		return depWalkResult{}, sanitizeCacheError(err, cacheRoot)
	}
	if !foundOnDisk {
		return depWalkResult{notes: []string{fmt.Sprintf("[system cache: %s@%s not present in local Cargo registry cache]", name, ver)}}, nil
	}
	logicalBase := joinLogicalPrefix(baseDir, "cargo", firstSeg)
	count := 0
	files, hit, err := env.walkPackageRoot(ctx, pkgRoot, logicalBase, subPrefix, fullGlob, "", cacheRoot, &count)
	if err != nil {
		return depWalkResult{}, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return depWalkResult{
		files: files,
		hit:   hit,
		notes: []string{systemCacheTag(name, ver)},
	}, nil
}
