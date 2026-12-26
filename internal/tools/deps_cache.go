package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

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
	if env.isStrictWorktreeFS() {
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

// readHeadManifest reads a manifest/lockfile strictly from PR head via env.FS
// (never live disk in snapshot mode and never committed-base fallback).
func (env Env) readHeadManifest(ctx context.Context, rel string) (string, bool, error) {
	clean, err := env.cleanRel(rel)
	if err != nil {
		return "", false, err
	}
	if env.cache != nil {
		if entry, ok := env.cache.getHead(clean); ok {
			if entry.blob.Binary || entry.blob.FromBase || entry.blob.Local || entry.systemCache {
				return "", false, nil
			}
			return entry.blob.Content, true, nil
		}
	}
	entry, err := env.cache.loadHead(ctx, clean, func(lctx context.Context) (cachedHeadFile, error) {
		blob, berr := env.backend().ReadHead(lctx, clean)
		if berr != nil {
			return cachedHeadFile{}, berr
		}
		return cachedHeadFile{blob: blob}, nil
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || layerfs.IsCode(err, "NotFound") {
			return "", false, nil
		}
		return "", false, err
	}
	if entry.blob.Binary || entry.blob.FromBase || entry.blob.Local || entry.systemCache {
		return "", false, nil
	}
	return entry.blob.Content, true, nil
}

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
	localDir  string // repo-relative dir for local replace (empty for cache)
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
	seen := make(map[string]bool, len(m.requires)+len(m.unversionedReplaces))
	var mods []string
	for mod := range m.requires {
		if !seen[mod] {
			seen[mod] = true
			mods = append(mods, mod)
		}
	}
	for mod := range m.unversionedReplaces {
		if !seen[mod] {
			seen[mod] = true
			mods = append(mods, mod)
		}
	}
	sort.Strings(mods)
	return mods
}

func (m *goModFile) resolveModule(mod, explicitVer string) (goModResolution, bool, error) {
	reqVer, hasReq := m.requires[mod]
	var rep goModReplace
	hasRep := false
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
	if !hasReq && !hasRep {
		return goModResolution{}, false, nil
	}
	if hasRep {
		if rep.localPath != "" {
			if explicitVer != "" && explicitVer != reqVer {
				return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod pins %s", mod, explicitVer, reqVer)
			}
			localClean, err := cleanLocalReplaceDir(m.dir, rep.localPath)
			if err != nil {
				return goModResolution{}, true, err
			}
			return goModResolution{origMod: mod, localDir: localClean, isReplace: true}, true, nil
		}
		if explicitVer != "" && explicitVer != reqVer && explicitVer != rep.newVer {
			return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod resolves to %s@%s", mod, explicitVer, rep.newMod, rep.newVer)
		}
		return goModResolution{origMod: mod, cacheMod: rep.newMod, cacheVer: rep.newVer, isReplace: true}, true, nil
	}
	if explicitVer != "" && explicitVer != reqVer {
		return goModResolution{}, true, fmt.Errorf("version mismatch for %s: requested %s, go.mod pins %s", mod, explicitVer, reqVer)
	}
	return goModResolution{origMod: mod, cacheMod: mod, cacheVer: reqVer}, true, nil
}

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
	if joined == "." || joined == ".." || strings.HasPrefix(joined, "../") {
		return "", policyErrorf("go.mod local replace escapes the repository")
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

// escapeGoModSegment applies Go module cache !x escaping for ASCII uppercase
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
			if cached, ok := env.cache.getGoMod(rel); ok {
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
				env.cache.putGoMod(rel, nil)
			}
			continue
		}
		modDir := pathpkg.Dir(rel)
		if modDir == "." {
			modDir = ""
		}
		parsed := parseGoMod(modDir, content)
		if env.cache != nil {
			env.cache.putGoMod(rel, parsed)
		}
		return parsed, nil
	}
	return nil, nil
}

// goModCacheDirs returns candidate read-only Go module cache roots without
// spawning any subprocess.
func (env Env) goModCacheDirs() []string {
	var dirs []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if v := strings.TrimSpace(os.Getenv("GOMODCACHE")); v != "" {
		add(v)
		return dirs
	}
	// Check Go's user env file ($GOENV or <UserConfigDir>/go/env) with zero subprocesses.
	// In Go, GOMODCACHE configured in go/env takes precedence over GOPATH/pkg/mod.
	goEnvMap := env.readGoEnvFile()
	if v := strings.TrimSpace(goEnvMap["GOMODCACHE"]); v != "" {
		add(v)
		return dirs
	}
	if gp := strings.TrimSpace(os.Getenv("GOPATH")); gp != "" {
		for _, p := range filepath.SplitList(gp) {
			if strings.TrimSpace(p) != "" {
				add(filepath.Join(strings.TrimSpace(p), "pkg", "mod"))
			}
		}
		if len(dirs) > 0 {
			return dirs
		}
	}
	if gp := strings.TrimSpace(goEnvMap["GOPATH"]); gp != "" {
		for _, p := range filepath.SplitList(gp) {
			if strings.TrimSpace(p) != "" {
				add(filepath.Join(strings.TrimSpace(p), "pkg", "mod"))
			}
		}
		if len(dirs) > 0 {
			return dirs
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, "go", "pkg", "mod"))
	}
	return dirs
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
		if m, ok := env.cache.getGoEnv(goenvPath); ok {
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
		env.cache.putGoEnv(goenvPath, out)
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

func (lf *cargoLockFile) resolveCrate(rawName, explicitVer string) (name, version string, found bool, err error) {
	var exactMatches []cargoPackage
	var normMatches []cargoPackage
	wantNorm := normalizeCargoName(rawName)
	for _, pkg := range lf.packages {
		if !strings.HasPrefix(pkg.source, "registry+") {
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
		return "", "", false, nil
	}
	// Deduplicate by (name, version).
	type pair struct{ name, ver string }
	seen := map[pair]bool{}
	var uniq []pair
	for _, pkg := range matches {
		p := pair{pkg.name, pkg.version}
		if !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}
	sort.Slice(uniq, func(i, j int) bool {
		if uniq[i].name != uniq[j].name {
			return uniq[i].name < uniq[j].name
		}
		return uniq[i].ver < uniq[j].ver
	})
	if explicitVer != "" {
		for _, u := range uniq {
			if u.ver == explicitVer {
				return u.name, u.ver, true, nil
			}
		}
		vers := make([]string, len(uniq))
		for i, u := range uniq {
			vers[i] = u.ver
		}
		return "", "", true, fmt.Errorf("crate %q version %s is not pinned in Cargo.lock (pinned: %s)", uniq[0].name, explicitVer, strings.Join(vers, ", "))
	}
	if len(uniq) == 1 {
		return uniq[0].name, uniq[0].ver, true, nil
	}
	// Disambiguate multiple versions via direct workspace dependencies.
	directVers := map[string]string{}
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
				for _, u := range uniq {
					if u.ver == fields[1] {
						directVers[u.ver] = u.name
					}
				}
			}
		}
	}
	if len(directVers) == 1 {
		for ver, nm := range directVers {
			return nm, ver, true, nil
		}
	}
	vers := make([]string, len(uniq))
	for i, u := range uniq {
		vers[i] = u.ver
	}
	return "", "", true, fmt.Errorf("multiple versions of crate %q in Cargo.lock (%s); specify cargo/%s@<version>/...", uniq[0].name, strings.Join(vers, ", "), uniq[0].name)
}

func (env Env) loadCargoLock(ctx context.Context, baseDir string) (*cargoLockFile, error) {
	candidates := []string{"Cargo.lock"}
	if baseDir != "" {
		candidates = []string{pathpkg.Join(baseDir, "Cargo.lock"), "Cargo.lock"}
	}
	for _, rel := range candidates {
		if env.cache != nil {
			if cached, ok := env.cache.getCargoLock(rel); ok {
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
				env.cache.putCargoLock(rel, nil)
			}
			continue
		}
		parsed := parseCargoLock(content)
		if env.cache != nil {
			env.cache.putCargoLock(rel, parsed)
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

func validateCacheSegment(s string) error {
	if s == "" || s == "." || s == ".." || strings.ContainsRune(s, 0) || strings.ContainsAny(s, "/\\\r\n:") || strings.Contains(s, "..") {
		return policyErrorf("invalid cache package segment %q", s)
	}
	return nil
}

func (env Env) locateCargoCrateDir(name, version string) (cacheRoot, pkgRoot string, found bool, err error) {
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
	dirNames := make([]string, 0, len(entries))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dirNames = append(dirNames, e.Name())
	}
	sort.Strings(dirNames)
	crateDirName := name + "-" + version
	for _, idxName := range dirNames {
		candidate := filepath.Join(canonReg, idxName, crateDirName)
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
		return canonReg, canonPkg, true, nil
	}
	return "", "", false, nil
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
			if !env.deniedPath(subPrefix) && !env.deniedPath(logicalRel) && matchGlobSegments(fullGlob, logicalRel) {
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
			if matchGlobSegments(fullGlob, logicalRel) {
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

// ---- System cache file reads (gomod, cargo, vendor Go fallback) ----

func (env Env) readSystemDepCacheFile(ctx context.Context, rel string, vendorFallback bool) (cachedHeadFile, bool, error) {
	if env.isStrictWorktreeFS() {
		return cachedHeadFile{}, false, nil
	}
	if vendorFallback {
		baseDir, rest, ok := vendorNamespace(rel)
		if !ok {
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
	if res.localDir != "" {
		if res.subPath == "" {
			return cachedHeadFile{}, true, fmt.Errorf("read %s: path is a directory; specify a file path or use find_files", logicalRel)
		}
		repoRel, err := env.cleanRel(pathpkg.Join(res.localDir, res.subPath))
		if err != nil {
			return cachedHeadFile{}, true, err
		}
		blob, err := env.backend().ReadHead(ctx, repoRel)
		if err != nil {
			return cachedHeadFile{}, true, err
		}
		entry := cachedHeadFile{
			blob:        blob,
			origin:      fmt.Sprintf("[dependency replace: %s -> %s]", res.origMod, res.localDir),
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
	name, ver, foundInLock, err := cl.resolveCrate(crateRaw, explicitVer)
	if err != nil {
		return cachedHeadFile{}, true, fmt.Errorf("read %s: %w", logicalRel, err)
	}
	if !foundInLock {
		return cachedHeadFile{}, true, headNotFoundError{msg: fmt.Sprintf("read %s: crate %q is not declared in Cargo.lock", logicalRel, crateRaw)}
	}
	cacheRoot, pkgRoot, foundOnDisk, err := env.locateCargoCrateDir(name, ver)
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

// ---- System cache glob walks (find_files & grep) ----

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

func (env Env) repoHasNamespaceFiles(ctx context.Context, baseDir, ns, cleanGlob string) ([]string, bool, error) {
	nsPrefix := ns
	if baseDir != "" {
		nsPrefix = baseDir + "/" + ns
	}
	if !env.usesSnapshotFS() {
		if env.RepoDir == "" {
			return nil, false, nil
		}
		root, err := fileRoot(env.RepoDir)
		if err != nil {
			return nil, false, nil
		}
		nsDisk, err := env.secureJoin(root, nsPrefix)
		if err != nil {
			if isPolicyError(err) {
				return nil, false, err
			}
			return nil, false, nil
		}
		if _, err := os.Stat(nsDisk); err != nil {
			return nil, false, nil
		}
		files, err := env.backend().FindFiles(ctx, cleanGlob)
		if err != nil {
			return nil, false, nil
		}
		files = env.filterAllowedPaths(files)
		sort.Strings(files)
		return files, len(files) > 0, nil
	}
	if gitDir, headSHA, _ := env.pinnedGitRepo(); gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		blobs, err := gitEnv.treeBlobs(ctx, headSHA, true, nsPrefix)
		if err != nil {
			return nil, false, err
		}
		var files []string
		for _, b := range blobs {
			if matchGlobSegments(cleanGlob, b.path) && !env.deniedPath(b.path) {
				files = append(files, b.path)
			}
		}
		sort.Strings(files)
		return files, len(files) > 0, nil
	}
	files, err := env.backend().FindFiles(ctx, cleanGlob)
	if err != nil {
		if env.strictErr() != nil || ctx.Err() != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	files = env.filterAllowedPaths(files)
	sort.Strings(files)
	return files, len(files) > 0, nil
}

func (env Env) systemCacheDependencyFiles(ctx context.Context, glob string) (depWalkResult, bool, error) {
	if env.isStrictWorktreeFS() {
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
	repoFiles, hasRepo, err := env.repoHasNamespaceFiles(ctx, baseDir, string(kind), cleanGlob)
	if err != nil {
		return depWalkResult{}, false, err
	}
	if hasRepo {
		out := depWalkResult{files: make([]dependencyFile, len(repoFiles))}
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

func (env Env) walkGoModGlob(ctx context.Context, baseDir, ns, restGlob, fullGlob string, silentIfUndeclared bool) (depWalkResult, error) {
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
			// Preserve explicit @ver in logical base if caller supplied one.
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
	// If literal prefix didn't identify one module, match pinned modules against glob prefix.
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
		if t.res.localDir != "" {
			localFiles, err := env.walkLocalReplace(ctx, t.res.localDir, t.logicalBase, fullGlob)
			if err != nil {
				return out, err
			}
			if len(localFiles) > 0 {
				addNote(fmt.Sprintf("[dependency replace: %s -> %s]", t.res.origMod, t.res.localDir))
				out.files = append(out.files, localFiles...)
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

func (env Env) walkLocalReplace(ctx context.Context, localDir, logicalBase, fullGlob string) ([]dependencyFile, error) {
	var relFiles []string
	if gitDir, headSHA, _ := env.pinnedGitRepo(); gitDir != "" && headSHA != "" {
		gitEnv := env
		gitEnv.RepoDir = gitDir
		blobs, err := gitEnv.treeBlobs(ctx, headSHA, true, localDir)
		if err != nil {
			return nil, err
		}
		var out []dependencyFile
		for _, b := range blobs {
			sub, ok := strings.CutPrefix(b.path, localDir+"/")
			if !ok || env.deniedPath(b.path) || env.deniedPath(sub) {
				continue
			}
			logicalRel := logicalBase + "/" + sub
			if matchGlobSegments(fullGlob, logicalRel) {
				out = append(out, dependencyFile{path: logicalRel, oid: b.oid, fromSnapshot: true})
			}
		}
		return out, nil
	}
	files, err := env.backend().FindFiles(ctx, localDir+"/**")
	if err != nil {
		// Fall back to direct walk in RepoDir for non-git temp dirs in unit tests.
		if !env.usesSnapshotFS() && env.RepoDir != "" {
			root, rerr := fileRoot(env.RepoDir)
			if rerr != nil {
				return nil, rerr
			}
			pkgRoot, jerr := env.secureJoin(root, localDir)
			if jerr != nil {
				return nil, jerr
			}
			count := 0
			out, _, werr := env.walkPackageRoot(ctx, pkgRoot, logicalBase, "", fullGlob, "", root, &count)
			return out, werr
		}
		return nil, err
	}
	relFiles = env.filterAllowedPaths(files)
	var out []dependencyFile
	for _, p := range relFiles {
		sub, ok := strings.CutPrefix(p, localDir+"/")
		if !ok || env.deniedPath(sub) {
			continue
		}
		logicalRel := logicalBase + "/" + sub
		if matchGlobSegments(fullGlob, logicalRel) {
			out = append(out, dependencyFile{path: logicalRel, repoRel: p, fromSnapshot: true})
		}
	}
	return out, nil
}

func (env Env) walkCargoGlob(ctx context.Context, baseDir, restGlob, fullGlob string) (depWalkResult, error) {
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
	name, ver, foundInLock, err := cl.resolveCrate(crateRaw, explicitVer)
	if err != nil {
		return depWalkResult{notes: []string{fmt.Sprintf("[system cache: %s]", err.Error())}}, nil
	}
	if !foundInLock {
		return depWalkResult{notes: []string{fmt.Sprintf("[system cache: crate %q is not declared in Cargo.lock]", crateRaw)}}, nil
	}
	cacheRoot, pkgRoot, foundOnDisk, err := env.locateCargoCrateDir(name, ver)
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

// ---- JS/TS node_modules version verification & .pnpm exact-version lookup ----

type nodeModulesTarget struct {
	nmParentDir  string // dir containing the outermost node_modules ("" for root)
	pkgDirRel    string // repo-relative dir of the package (e.g. "packages/app/node_modules/@scope/pkg")
	pkgName      string // e.g. "foo" or "@scope/pkg"
	subPath      string // path inside the package (may be "" for directory globs)
	isDirectPnpm bool   // true when path already traverses node_modules/.pnpm/
}

func parseNodeModulesTarget(rel string) (nodeModulesTarget, bool) {
	slashed := strings.ReplaceAll(rel, "\\", "/")
	parts := strings.Split(slashed, "/")
	firstNM := -1
	lastNM := -1
	for i, p := range parts {
		if strings.ContainsAny(p, "*?[") {
			break
		}
		if p == "node_modules" {
			if firstNM < 0 {
				firstNM = i
			}
			lastNM = i
		}
	}
	if lastNM < 0 || lastNM+1 >= len(parts) {
		return nodeModulesTarget{}, false
	}
	next := parts[lastNM+1]
	if next == "" || strings.HasPrefix(next, ".") || strings.ContainsAny(next, "*?[") {
		return nodeModulesTarget{}, false
	}
	var pkgName string
	var subStart int
	if strings.HasPrefix(next, "@") {
		if lastNM+2 >= len(parts) {
			return nodeModulesTarget{}, false
		}
		second := parts[lastNM+2]
		if second == "" || strings.ContainsAny(second, "*?[") {
			return nodeModulesTarget{}, false
		}
		pkgName = next + "/" + second
		subStart = lastNM + 3
	} else {
		pkgName = next
		subStart = lastNM + 2
	}
	isDirectPnpm := false
	for i := firstNM + 1; i < lastNM; i++ {
		if parts[i] == ".pnpm" {
			isDirectPnpm = true
			break
		}
	}
	return nodeModulesTarget{
		nmParentDir:  strings.Join(parts[:firstNM], "/"),
		pkgDirRel:    strings.Join(parts[:subStart], "/"),
		pkgName:      pkgName,
		subPath:      strings.Join(parts[subStart:], "/"),
		isDirectPnpm: isDirectPnpm,
	}, true
}

type jsHeadVersion struct {
	exact     string
	allowed   []string
	specifier string
	display   string
}

type parsedPackageJSON struct {
	deps map[string]string
}

type parsedPackageLock struct {
	packages map[string]string // path key -> version
	deps     map[string]string // v1 dependencies -> version
}

type parsedPnpmLock struct {
	importers map[string]map[string]string // importer path (e.g. "." or "packages/app") -> pkg -> version
	packages  map[string][]string          // pkg -> sorted unique versions
}

func parsePackageJSON(content string) *parsedPackageJSON {
	var raw struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
	}
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return nil
	}
	deps := map[string]string{}
	// Priority order: dependencies > devDependencies > optionalDependencies > peerDependencies.
	for _, m := range []map[string]string{raw.PeerDependencies, raw.OptionalDependencies, raw.DevDependencies, raw.Dependencies} {
		for k, v := range m {
			if strings.TrimSpace(v) != "" {
				deps[k] = strings.TrimSpace(v)
			}
		}
	}
	return &parsedPackageJSON{deps: deps}
}

func parsePackageLock(content string) *parsedPackageLock {
	var raw struct {
		Packages map[string]struct {
			Version string `json:"version"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Version string `json:"version"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return nil
	}
	out := &parsedPackageLock{
		packages: make(map[string]string, len(raw.Packages)),
		deps:     make(map[string]string, len(raw.Dependencies)),
	}
	for k, v := range raw.Packages {
		if ver := strings.TrimSpace(v.Version); ver != "" {
			out.packages[strings.ReplaceAll(k, "\\", "/")] = ver
		}
	}
	for k, v := range raw.Dependencies {
		if ver := strings.TrimSpace(v.Version); ver != "" {
			out.deps[k] = ver
		}
	}
	return out
}

func parsePnpmLock(content string) *parsedPnpmLock {
	out := &parsedPnpmLock{
		importers: map[string]map[string]string{},
		packages:  map[string][]string{},
	}
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")

	section := ""
	importerIndent := -1
	depSectionIndent := -1
	inDepSection := false
	pkgIndent := -1
	pkgKeyIndent := -1
	curImporter := ""
	curPkg := ""
	pkgSeen := map[string]map[string]bool{}

	recordImporter := func(imp, pkg, rawVer string) {
		ver := cleanPnpmVersion(rawVer)
		if imp == "" || pkg == "" || ver == "" {
			return
		}
		if out.importers[imp] == nil {
			out.importers[imp] = map[string]string{}
		}
		if _, exists := out.importers[imp][pkg]; !exists {
			out.importers[imp][pkg] = ver
		}
	}
	recordPackage := func(pkg, ver string) {
		if pkg == "" || ver == "" {
			return
		}
		if pkgSeen[pkg] == nil {
			pkgSeen[pkg] = map[string]bool{}
		}
		if !pkgSeen[pkg][ver] {
			pkgSeen[pkg][ver] = true
			out.packages[pkg] = append(out.packages[pkg], ver)
		}
	}

	for _, rawLine := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(stripYAMLComment(rawLine))
		if trimmed == "" {
			continue
		}
		indent := countLeadingSpaces(rawLine)
		if indent == 0 {
			key, _, ok := splitYAMLKeyVal(trimmed)
			if !ok {
				section = ""
				continue
			}
			importerIndent, depSectionIndent, pkgIndent, pkgKeyIndent = -1, -1, -1, -1
			inDepSection = false
			curImporter, curPkg = "", ""
			switch key {
			case "importers":
				section = "importers"
			case "dependencies", "devDependencies", "optionalDependencies", "peerDependencies":
				section = "rootDeps"
				curImporter = "."
				depSectionIndent = 0
				inDepSection = true
			case "packages":
				section = "packages"
			default:
				section = ""
			}
			continue
		}

		switch section {
		case "importers":
			if importerIndent < 0 || indent <= importerIndent {
				key, _, ok := splitYAMLKeyVal(trimmed)
				if !ok {
					continue
				}
				importerIndent = indent
				curImporter = normalizeImporterKey(key)
				depSectionIndent, pkgIndent = -1, -1
				inDepSection = false
				curPkg = ""
				continue
			}
			if depSectionIndent < 0 || indent <= depSectionIndent {
				key, _, ok := splitYAMLKeyVal(trimmed)
				if !ok {
					continue
				}
				depSectionIndent = indent
				inDepSection = isJSDepSection(key)
				pkgIndent = -1
				curPkg = ""
				continue
			}
			if !inDepSection {
				continue
			}
			if pkgIndent < 0 || indent <= pkgIndent {
				key, val, ok := splitYAMLKeyVal(trimmed)
				if !ok {
					continue
				}
				pkgIndent = indent
				curPkg = key
				if val != "" {
					recordImporter(curImporter, curPkg, val)
				}
				continue
			}
			key, val, ok := splitYAMLKeyVal(trimmed)
			if ok && key == "version" && val != "" && curPkg != "" {
				recordImporter(curImporter, curPkg, val)
			}

		case "rootDeps":
			if pkgIndent < 0 || indent <= pkgIndent {
				key, val, ok := splitYAMLKeyVal(trimmed)
				if !ok {
					continue
				}
				pkgIndent = indent
				curPkg = key
				if val != "" {
					recordImporter(".", curPkg, val)
				}
				continue
			}
			key, val, ok := splitYAMLKeyVal(trimmed)
			if ok && key == "version" && val != "" && curPkg != "" {
				recordImporter(".", curPkg, val)
			}

		case "packages":
			if pkgKeyIndent < 0 || indent <= pkgKeyIndent {
				key, _, ok := splitYAMLKeyVal(trimmed)
				if !ok {
					continue
				}
				pkgKeyIndent = indent
				pkgName, ver := parsePnpmPackageKey(key)
				recordPackage(pkgName, ver)
			}
		}
	}
	for pkg := range out.packages {
		sort.Strings(out.packages[pkg])
	}
	return out
}

func isJSDepSection(k string) bool {
	return k == "dependencies" || k == "devDependencies" || k == "optionalDependencies" || k == "peerDependencies"
}

func normalizeImporterKey(k string) string {
	k = strings.TrimSpace(strings.ReplaceAll(k, "\\", "/"))
	if k == "" || k == "." || k == "./" {
		return "."
	}
	return pathpkg.Clean(k)
}

func countLeadingSpaces(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func stripYAMLComment(s string) string {
	inSingle, inDouble := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inSingle {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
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
		if c == '\'' {
			inSingle = true
		} else if c == '"' {
			inDouble = true
		} else if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			return s[:i]
		}
	}
	return s
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return s
	}
	if s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	if s[0] == '"' && s[len(s)-1] == '"' {
		var sb strings.Builder
		inner := s[1 : len(s)-1]
		for i := 0; i < len(inner); i++ {
			if inner[i] == '\\' && i+1 < len(inner) {
				i++
			}
			sb.WriteByte(inner[i])
		}
		return sb.String()
	}
	return s
}

func splitYAMLKeyVal(trimmed string) (key, val string, ok bool) {
	if trimmed == "" {
		return "", "", false
	}
	if trimmed[0] == '\'' {
		end := -1
		for i := 1; i < len(trimmed); i++ {
			if trimmed[i] == '\'' {
				if i+1 < len(trimmed) && trimmed[i+1] == '\'' {
					i++
					continue
				}
				end = i
				break
			}
		}
		if end < 0 {
			return "", "", false
		}
		rest := strings.TrimSpace(trimmed[end+1:])
		if !strings.HasPrefix(rest, ":") {
			return "", "", false
		}
		return unquoteYAML(trimmed[:end+1]), unquoteYAML(strings.TrimSpace(rest[1:])), true
	}
	if trimmed[0] == '"' {
		end := -1
		for i := 1; i < len(trimmed); i++ {
			if trimmed[i] == '\\' && i+1 < len(trimmed) {
				i++
				continue
			}
			if trimmed[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			return "", "", false
		}
		rest := strings.TrimSpace(trimmed[end+1:])
		if !strings.HasPrefix(rest, ":") {
			return "", "", false
		}
		return unquoteYAML(trimmed[:end+1]), unquoteYAML(strings.TrimSpace(rest[1:])), true
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == ':' && (i+1 == len(trimmed) || trimmed[i+1] == ' ' || trimmed[i+1] == '\t') {
			return strings.TrimSpace(trimmed[:i]), unquoteYAML(strings.TrimSpace(trimmed[i+1:])), true
		}
	}
	return "", "", false
}

func cleanPnpmVersion(raw string) string {
	v := unquoteYAML(raw)
	if v == "" {
		return ""
	}
	for _, pref := range []string{"link:", "file:", "workspace:", "portal:", "patch:", "git+", "http://", "https://"} {
		if strings.HasPrefix(v, pref) {
			return ""
		}
	}
	if idx := strings.IndexByte(v, '('); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '_'); idx >= 0 {
		v = v[:idx]
	}
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" || v[0] < '0' || v[0] > '9' {
		return ""
	}
	return v
}

func parsePnpmPackageKey(rawKey string) (pkgName, ver string) {
	key := strings.TrimPrefix(unquoteYAML(rawKey), "/")
	if idx := strings.IndexByte(key, '('); idx >= 0 {
		key = key[:idx]
	}
	if key == "" {
		return "", ""
	}
	splitNameVer := func(prefix, rest string) (string, string) {
		at := strings.IndexByte(rest, '@')
		slash := strings.IndexByte(rest, '/')
		switch {
		case at > 0 && (slash < 0 || at < slash):
			return prefix + rest[:at], cleanPnpmVersion(rest[at+1:])
		case slash > 0:
			return prefix + rest[:slash], cleanPnpmVersion(rest[slash+1:])
		default:
			return "", ""
		}
	}
	if strings.HasPrefix(key, "@") {
		scope, rest, ok := strings.Cut(key, "/")
		if !ok || scope == "@" || rest == "" {
			return "", ""
		}
		return splitNameVer(scope+"/", rest)
	}
	return splitNameVer("", key)
}

func ancestorDirs(dir string) []string {
	var dirs []string
	cur := dir
	for {
		dirs = append(dirs, cur)
		if cur == "" || cur == "." {
			break
		}
		parent := pathpkg.Dir(cur)
		if parent == "." {
			parent = ""
		}
		if parent == cur {
			break
		}
		cur = parent
	}
	return dirs
}

func (env Env) loadPackageLock(ctx context.Context, rel string) (*parsedPackageLock, error) {
	if env.cache != nil {
		if v, ok := env.cache.getPackageLock(rel); ok {
			return v, nil
		}
	}
	content, found, err := env.readHeadManifest(ctx, rel)
	if err != nil {
		return nil, err
	}
	var parsed *parsedPackageLock
	if found {
		parsed = parsePackageLock(content)
	}
	if env.cache != nil {
		env.cache.putPackageLock(rel, parsed)
	}
	return parsed, nil
}

func (env Env) loadPnpmLock(ctx context.Context, rel string) (*parsedPnpmLock, error) {
	if env.cache != nil {
		if v, ok := env.cache.getPnpmLock(rel); ok {
			return v, nil
		}
	}
	content, found, err := env.readHeadManifest(ctx, rel)
	if err != nil {
		return nil, err
	}
	var parsed *parsedPnpmLock
	if found {
		parsed = parsePnpmLock(content)
	}
	if env.cache != nil {
		env.cache.putPnpmLock(rel, parsed)
	}
	return parsed, nil
}

func (env Env) loadPackageJSON(ctx context.Context, rel string) (*parsedPackageJSON, error) {
	if env.cache != nil {
		if v, ok := env.cache.getPackageJSON(rel); ok {
			return v, nil
		}
	}
	content, found, err := env.readHeadManifest(ctx, rel)
	if err != nil {
		return nil, err
	}
	var parsed *parsedPackageJSON
	if found {
		parsed = parsePackageJSON(content)
	}
	if env.cache != nil {
		env.cache.putPackageJSON(rel, parsed)
	}
	return parsed, nil
}

func relBetweenSlash(base, target string) string {
	if base == "" {
		if target == "" {
			return "."
		}
		return target
	}
	if target == base {
		return "."
	}
	if rest, ok := strings.CutPrefix(target, base+"/"); ok {
		return rest
	}
	return target
}

func (env Env) resolveHeadJSVersion(ctx context.Context, t nodeModulesTarget) (jsHeadVersion, error) {
	dirs := ancestorDirs(t.nmParentDir)

	// 1. package-lock.json (exact)
	for _, dir := range dirs {
		lockRel := "package-lock.json"
		if dir != "" {
			lockRel = dir + "/package-lock.json"
		}
		pl, err := env.loadPackageLock(ctx, lockRel)
		if err != nil {
			return jsHeadVersion{}, err
		}
		if pl == nil {
			continue
		}
		pkgKey := relBetweenSlash(dir, t.pkgDirRel)
		if ver := pl.packages[pkgKey]; ver != "" {
			return jsHeadVersion{exact: ver, display: ver}, nil
		}
		if ver := pl.packages["node_modules/"+t.pkgName]; ver != "" {
			return jsHeadVersion{exact: ver, display: ver}, nil
		}
		if ver := pl.deps[t.pkgName]; ver != "" {
			return jsHeadVersion{exact: ver, display: ver}, nil
		}
	}

	// 2. pnpm-lock.yaml (exact importer or packages list)
	for _, dir := range dirs {
		lockRel := "pnpm-lock.yaml"
		if dir != "" {
			lockRel = dir + "/pnpm-lock.yaml"
		}
		pl, err := env.loadPnpmLock(ctx, lockRel)
		if err != nil {
			return jsHeadVersion{}, err
		}
		if pl == nil {
			continue
		}
		impKey := relBetweenSlash(dir, t.nmParentDir)
		if imp := pl.importers[impKey]; imp != nil {
			if ver := imp[t.pkgName]; ver != "" {
				return jsHeadVersion{exact: ver, display: ver}, nil
			}
		}
		if impKey != "." {
			if imp := pl.importers["."]; imp != nil {
				if ver := imp[t.pkgName]; ver != "" {
					return jsHeadVersion{exact: ver, display: ver}, nil
				}
			}
		}
		if vers := pl.packages[t.pkgName]; len(vers) == 1 {
			return jsHeadVersion{exact: vers[0], display: vers[0]}, nil
		} else if len(vers) > 1 {
			return jsHeadVersion{allowed: vers, display: strings.Join(vers, " | ")}, nil
		}
	}

	// 3. package.json (exact or semver range)
	for _, dir := range dirs {
		pkgRel := "package.json"
		if dir != "" {
			pkgRel = dir + "/package.json"
		}
		pj, err := env.loadPackageJSON(ctx, pkgRel)
		if err != nil {
			return jsHeadVersion{}, err
		}
		if pj == nil {
			continue
		}
		spec, ok := pj.deps[t.pkgName]
		if !ok || spec == "" {
			continue
		}
		if strings.HasPrefix(spec, "npm:") {
			if at := strings.LastIndexByte(spec, '@'); at > 4 {
				spec = strings.TrimSpace(spec[at+1:])
			} else {
				continue
			}
		}
		if exact, isExact := parseExactSemverSpec(spec); isExact {
			return jsHeadVersion{exact: exact, specifier: spec, display: exact}, nil
		}
		if isComparableSemverRange(spec) {
			return jsHeadVersion{specifier: spec, display: spec}, nil
		}
		return jsHeadVersion{}, nil
	}
	return jsHeadVersion{}, nil
}

func (env Env) readInstalledJSVersion(fsRoot, pkgDirRel string) string {
	if fsRoot == "" || pkgDirRel == "" {
		return ""
	}
	canonRoot, err := fileRoot(fsRoot)
	if err != nil {
		return ""
	}
	pkgJSONPath, err := env.secureJoin(canonRoot, pathpkg.Join(pkgDirRel, "package.json"))
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(pkgJSONPath)
	if err != nil {
		return ""
	}
	var meta struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.Version)
}

func (env Env) readPackageJSONVersion(pkgRoot string) string {
	pkgJSONPath, err := env.secureJoin(pkgRoot, "package.json")
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(pkgJSONPath)
	if err != nil {
		return ""
	}
	var meta struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return ""
	}
	return strings.TrimSpace(meta.Version)
}

func matchesJSHeadVersion(installed string, head jsHeadVersion) bool {
	inst := strings.TrimPrefix(strings.TrimSpace(installed), "v")
	if inst == "" || head.display == "" {
		return true
	}
	if head.exact != "" {
		return inst == strings.TrimPrefix(head.exact, "v")
	}
	if len(head.allowed) > 0 {
		for _, v := range head.allowed {
			if inst == strings.TrimPrefix(v, "v") {
				return true
			}
		}
		return false
	}
	if head.specifier != "" {
		return semverSatisfies(inst, head.specifier)
	}
	return true
}

func (env Env) resolveLocalPnpmPackage(fsRoot, nmParentDir, pkgName, exactVer string) (string, bool, error) {
	if fsRoot == "" || pkgName == "" || exactVer == "" || strings.Contains(pkgName, "..") || strings.ContainsAny(pkgName, "\\:\r\n\x00") {
		return "", false, nil
	}
	if err := validateCacheSegment(exactVer); err != nil {
		return "", false, nil
	}
	canonFSRoot, err := fileRoot(fsRoot)
	if err != nil {
		return "", false, nil
	}
	escapedPkg := strings.ReplaceAll(pkgName, "/", "+")
	var pnpmRels []string
	if nmParentDir != "" {
		pnpmRels = append(pnpmRels, pathpkg.Join(nmParentDir, "node_modules", ".pnpm"))
	}
	pnpmRels = append(pnpmRels, "node_modules/.pnpm")

	checkEntry := func(pnpmDir, entryName string) (string, bool, error) {
		cand := filepath.Join(pnpmDir, entryName, "node_modules", filepath.FromSlash(pkgName))
		canonPkg, rerr := resolvePathStrict(cand)
		if rerr != nil {
			return "", false, nil
		}
		if _, aerr := env.allowedTarget(pnpmDir, canonPkg); aerr != nil {
			return "", false, sanitizeCacheError(aerr, canonFSRoot, pnpmDir)
		}
		if _, aerr := env.allowedTarget(canonFSRoot, canonPkg); aerr != nil {
			return "", false, sanitizeCacheError(aerr, canonFSRoot, pnpmDir)
		}
		st, serr := os.Stat(canonPkg)
		if serr != nil || !st.IsDir() {
			return "", false, nil
		}
		if v := env.readPackageJSONVersion(canonPkg); v != "" && strings.TrimPrefix(v, "v") != strings.TrimPrefix(exactVer, "v") {
			return "", false, nil
		}
		return canonPkg, true, nil
	}

	for _, pnpmRel := range pnpmRels {
		pnpmDir, err := env.secureJoin(canonFSRoot, pnpmRel)
		if err != nil {
			continue
		}
		st, statErr := os.Stat(pnpmDir)
		if statErr != nil || !st.IsDir() {
			continue
		}
		// 1. Direct match: <escapedPkg>@<ver> (standard pnpm) and literal <pkg>@<ver>
		for _, direct := range []string{escapedPkg + "@" + exactVer, pkgName + "@" + exactVer} {
			if direct == "" {
				continue
			}
			pkgRoot, ok, perr := checkEntry(pnpmDir, direct)
			if perr != nil {
				return "", false, perr
			}
			if ok {
				return pkgRoot, true, nil
			}
		}
		// 2. Peer-suffixed match: <escapedPkg>@<ver>_... or <escapedPkg>@<ver>(...
		entries, rerr := os.ReadDir(pnpmDir)
		if rerr != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		sort.Strings(names)
		prefUnder := escapedPkg + "@" + exactVer + "_"
		prefParen := escapedPkg + "@" + exactVer + "("
		for _, name := range names {
			if strings.HasPrefix(name, prefUnder) || strings.HasPrefix(name, prefParen) {
				pkgRoot, ok, perr := checkEntry(pnpmDir, name)
				if perr != nil {
					return "", false, perr
				}
				if ok {
					return pkgRoot, true, nil
				}
			}
		}
	}
	return "", false, nil
}

// localNodeModulesRoot returns the filesystem root used for local node_modules
// lookups (MainDir in snapshot mode, RepoDir in local mode).
func (env Env) localNodeModulesRoot() string {
	if env.isStrictWorktreeFS() {
		return ""
	}
	if env.usesSnapshotFS() {
		return env.MainDir
	}
	return env.RepoDir
}

// checkJSNodeModulesRead verifies installed node_modules version against PR head
// and upgrades to repo-local .pnpm exact version when available.
func (env Env) checkJSNodeModulesRead(ctx context.Context, rel string, blob FileBlob, existsLocally bool) (cachedHeadFile, bool, error) {
	if env.isStrictWorktreeFS() {
		return cachedHeadFile{}, false, nil
	}
	t, ok := parseNodeModulesTarget(rel)
	if !ok || t.isDirectPnpm {
		return cachedHeadFile{}, false, nil
	}
	fsRoot := env.localNodeModulesRoot()
	if fsRoot == "" {
		return cachedHeadFile{}, false, nil
	}
	headVer, err := env.resolveHeadJSVersion(ctx, t)
	if err != nil {
		return cachedHeadFile{}, false, err
	}

	if existsLocally {
		installed := env.readInstalledJSVersion(fsRoot, t.pkgDirRel)
		if matchesJSHeadVersion(installed, headVer) {
			return cachedHeadFile{}, false, nil
		}
		// Stale local install: check if repo-local .pnpm has exact head version.
		if headVer.exact != "" {
			pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact)
			if perr != nil {
				return cachedHeadFile{}, true, perr
			}
			if found {
				pnpmBlob, rerr := env.readPackageFile(pnpmPkgRoot, t.subPath, rel, fsRoot)
				if rerr != nil {
					return cachedHeadFile{}, true, rerr
				}
				return cachedHeadFile{
					blob:        pnpmBlob,
					origin:      systemCacheTag(t.pkgName, headVer.exact),
					systemCache: true,
					cacheRoot:   pnpmPkgRoot,
					cacheSubRel: t.subPath,
				}, true, nil
			}
		}
		return cachedHeadFile{
			blob:       blob,
			origin:     env.dependencyOrigin(blob),
			extraNotes: []string{versionMismatchNote(installed, headVer.display)},
		}, true, nil
	}

	// Not found directly in node_modules/<pkg>: try repo-local .pnpm exact version.
	if headVer.exact != "" {
		pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact)
		if perr != nil {
			return cachedHeadFile{}, true, perr
		}
		if found {
			pnpmBlob, rerr := env.readPackageFile(pnpmPkgRoot, t.subPath, rel, fsRoot)
			if rerr != nil {
				return cachedHeadFile{}, true, rerr
			}
			return cachedHeadFile{
				blob:        pnpmBlob,
				origin:      systemCacheTag(t.pkgName, headVer.exact),
				systemCache: true,
				cacheRoot:   pnpmPkgRoot,
				cacheSubRel: t.subPath,
			}, true, nil
		}
	}
	if installed := env.readInstalledJSVersion(fsRoot, t.pkgDirRel); installed != "" && !matchesJSHeadVersion(installed, headVer) {
		return cachedHeadFile{}, true, headNotFoundError{
			msg: fmt.Sprintf("read %s: file not found in local installation %s", rel, versionMismatchNote(installed, headVer.display)),
		}
	}
	return cachedHeadFile{}, false, nil
}

// tryNodeModulesPnpmWalk attempts a read-only walk inside repo-local
// node_modules/.pnpm/<pkg>@<ver>/node_modules/<pkg> when the exact PR head
// version exists there.
func (env Env) tryNodeModulesPnpmWalk(ctx context.Context, cleanGlob string) (depWalkResult, bool, error) {
	if env.isStrictWorktreeFS() {
		return depWalkResult{}, false, nil
	}
	validated, err := env.validateDepGlob(cleanGlob)
	if err != nil {
		return depWalkResult{}, true, err
	}
	cleanGlob = validated
	lit, _ := splitGlobLiteralPrefix(cleanGlob)
	t, ok := parseNodeModulesTarget(lit)
	if !ok || t.isDirectPnpm {
		return depWalkResult{}, false, nil
	}
	fsRoot := env.localNodeModulesRoot()
	if fsRoot == "" {
		return depWalkResult{}, false, nil
	}
	headVer, err := env.resolveHeadJSVersion(ctx, t)
	if err != nil {
		return depWalkResult{}, false, err
	}
	if headVer.exact == "" {
		return depWalkResult{}, false, nil
	}
	pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact)
	if perr != nil {
		return depWalkResult{}, true, perr
	}
	if !found {
		return depWalkResult{}, false, nil
	}
	count := 0
	files, hit, err := env.walkPackageRoot(ctx, pnpmPkgRoot, t.pkgDirRel, t.subPath, cleanGlob, "", fsRoot, &count)
	if err != nil {
		return depWalkResult{}, true, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return depWalkResult{
		files: files,
		hit:   hit,
		notes: []string{systemCacheTag(t.pkgName, headVer.exact)},
	}, true, nil
}

// enrichNodeModulesWalk verifies installed JS package versions for local
// node_modules walk results against PR head manifests/lockfiles. When a single
// targeted package is stale and exact head version exists in repo-local .pnpm,
// it upgrades the local files to the exact .pnpm copy; otherwise it attaches a
// clear version mismatch annotation.
func (env Env) enrichNodeModulesWalk(ctx context.Context, cleanGlob string, res depWalkResult) (depWalkResult, error) {
	if env.isStrictWorktreeFS() || res.base || len(res.files) == 0 {
		return res, nil
	}
	fsRoot := env.localNodeModulesRoot()
	if fsRoot == "" {
		return res, nil
	}

	// Check if glob targets a single specific node_modules package.
	lit, _ := splitGlobLiteralPrefix(cleanGlob)
	if t, ok := parseNodeModulesTarget(lit); ok && !t.isDirectPnpm {
		hasLocal := false
		for _, f := range res.files {
			if f.oid == "" && !f.fromSnapshot && f.root == "" {
				hasLocal = true
				break
			}
		}
		if !hasLocal {
			return res, nil
		}
		headVer, err := env.resolveHeadJSVersion(ctx, t)
		if err != nil {
			return res, err
		}
		installed := env.readInstalledJSVersion(fsRoot, t.pkgDirRel)
		if matchesJSHeadVersion(installed, headVer) {
			return res, nil
		}
		if headVer.exact != "" {
			pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact)
			if perr != nil {
				return res, perr
			}
			if found {
				count := 0
				pnpmFiles, hit, werr := env.walkPackageRoot(ctx, pnpmPkgRoot, t.pkgDirRel, t.subPath, cleanGlob, "", fsRoot, &count)
				if werr != nil {
					return res, werr
				}
				var kept []dependencyFile
				pinned := map[string]bool{}
				for _, f := range res.files {
					if f.oid != "" || f.fromSnapshot {
						pinned[f.path] = true
						kept = append(kept, f)
					}
				}
				for _, f := range pnpmFiles {
					if !pinned[f.path] {
						kept = append(kept, f)
					}
				}
				sort.Slice(kept, func(i, j int) bool { return kept[i].path < kept[j].path })
				res.files = kept
				res.hit = res.hit || hit
				res.notes = append(res.notes, systemCacheTag(t.pkgName, headVer.exact))
				return res, nil
			}
		}
		res.notes = append(res.notes, versionMismatchNote(installed, headVer.display))
		return res, nil
	}

	// Broad node_modules glob: verify each distinct local package encountered.
	checked := map[string]bool{}
	type mismatch struct {
		pkgName   string
		installed string
		head      string
	}
	var mismatches []mismatch
	for _, f := range res.files {
		if f.oid != "" || f.fromSnapshot || f.root != "" {
			continue
		}
		t, ok := parseNodeModulesTarget(f.path)
		if !ok || t.isDirectPnpm || checked[t.pkgDirRel] {
			continue
		}
		checked[t.pkgDirRel] = true
		headVer, err := env.resolveHeadJSVersion(ctx, t)
		if err != nil {
			return res, err
		}
		installed := env.readInstalledJSVersion(fsRoot, t.pkgDirRel)
		if !matchesJSHeadVersion(installed, headVer) {
			mismatches = append(mismatches, mismatch{pkgName: t.pkgName, installed: installed, head: headVer.display})
		}
	}
	if len(mismatches) == 1 {
		res.notes = append(res.notes, versionMismatchNote(mismatches[0].installed, mismatches[0].head))
	} else if len(mismatches) > 1 {
		for _, m := range mismatches {
			res.notes = append(res.notes, m.pkgName+": "+versionMismatchNote(m.installed, m.head))
		}
	}
	return res, nil
}

// ---- SemVer range evaluation for package.json ----

type semver struct {
	major, minor, patch int
	pre                 string
}

func parseSemver(s string) (semver, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	minV, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || minV < 0 || pat < 0 {
		return semver{}, false
	}
	return semver{major: maj, minor: minV, patch: pat, pre: pre}, true
}

func parsePartialSemver(s string) (maj, minV, pat int, partsCount int, pre string, ok bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return 0, 0, 0, 0, "", false
	}
	nums := [3]int{}
	count := 0
	for i, p := range parts {
		if p == "x" || p == "X" || p == "*" {
			break
		}
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return 0, 0, 0, 0, "", false
		}
		nums[i] = v
		count++
	}
	if count == 0 {
		return 0, 0, 0, 0, "", false
	}
	return nums[0], nums[1], nums[2], count, pre, true
}

func compareSemver(a, b semver) int {
	if a.major != b.major {
		return cmpInt(a.major, b.major)
	}
	if a.minor != b.minor {
		return cmpInt(a.minor, b.minor)
	}
	if a.patch != b.patch {
		return cmpInt(a.patch, b.patch)
	}
	if a.pre == b.pre {
		return 0
	}
	if a.pre == "" {
		return 1
	}
	if b.pre == "" {
		return -1
	}
	ap := strings.Split(a.pre, ".")
	bp := strings.Split(b.pre, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if ap[i] == bp[i] {
			continue
		}
		an, aerr := strconv.Atoi(ap[i])
		bn, berr := strconv.Atoi(bp[i])
		switch {
		case aerr == nil && berr == nil:
			return cmpInt(an, bn)
		case aerr == nil:
			return -1
		case berr == nil:
			return 1
		default:
			if ap[i] < bp[i] {
				return -1
			}
			return 1
		}
	}
	return cmpInt(len(ap), len(bp))
}

func cmpInt(a, b int) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func parseExactSemverSpec(spec string) (string, bool) {
	s := strings.TrimSpace(spec)
	s = strings.TrimPrefix(s, "=")
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	if _, ok := parseSemver(s); !ok {
		return "", false
	}
	return s, true
}

func isComparableSemverRange(spec string) bool {
	s := strings.TrimSpace(spec)
	if s == "" || s == "*" || s == "x" || s == "X" {
		return false
	}
	for _, r := range s {
		if unicode.IsDigit(r) {
			break
		}
		if r != '^' && r != '~' && r != '>' && r != '<' && r != '=' && r != 'v' && r != ' ' {
			return false
		}
	}
	// Reject non-semver protocols/tags.
	for _, bad := range []string{":", "/", "latest", "next", "canary", "beta", "alpha"} {
		if bad == ":" || bad == "/" {
			if strings.Contains(s, bad) {
				return false
			}
		} else if strings.EqualFold(s, bad) {
			return false
		}
	}
	return true
}

func semverSatisfies(installed, rangeSpec string) bool {
	ver, ok := parseSemver(installed)
	if !ok {
		return true
	}
	branches := strings.Split(rangeSpec, "||")
	for _, branch := range branches {
		b := strings.TrimSpace(branch)
		if b == "" {
			continue
		}
		matched, valid := evalSemverBranch(ver, b)
		if !valid {
			return true // fail-open on unsupported npm range syntax
		}
		if matched {
			return true
		}
	}
	return false
}

func evalSemverBranch(ver semver, branch string) (matched, valid bool) {
	// Hyphen range: "A - B"
	if left, right, hasHyphen := strings.Cut(branch, " - "); hasHyphen {
		lmaj, lmin, lpat, _, lpre, lok := parsePartialSemver(left)
		rmaj, rmin, rpat, rcnt, rpre, rok := parsePartialSemver(right)
		if !lok || !rok {
			return false, false
		}
		lo := semver{lmaj, lmin, lpat, lpre}
		if compareSemver(ver, lo) < 0 {
			return false, true
		}
		if rcnt == 3 {
			hi := semver{rmaj, rmin, rpat, rpre}
			return compareSemver(ver, hi) <= 0, true
		}
		var upper semver
		if rcnt == 1 {
			upper = semver{rmaj + 1, 0, 0, ""}
		} else {
			upper = semver{rmaj, rmin + 1, 0, ""}
		}
		return compareSemver(ver, upper) < 0, true
	}

	// Normalize operator spacing like ">= 1.2.3" -> ">=1.2.3".
	tokens := splitSemverComparators(branch)
	if len(tokens) == 0 {
		return false, false
	}
	for _, tok := range tokens {
		ok, valid := evalSemverComparator(ver, tok)
		if !valid {
			return false, false
		}
		if !ok {
			return false, true
		}
	}
	return true, true
}

func splitSemverComparators(s string) []string {
	raw := strings.Fields(s)
	var out []string
	for i := 0; i < len(raw); i++ {
		t := raw[i]
		if (t == ">" || t == ">=" || t == "<" || t == "<=" || t == "=" || t == "^" || t == "~") && i+1 < len(raw) {
			out = append(out, t+raw[i+1])
			i++
			continue
		}
		out = append(out, t)
	}
	return out
}

func evalSemverComparator(ver semver, tok string) (matched, valid bool) {
	if tok == "*" || tok == "x" || tok == "X" {
		return true, true
	}
	switch {
	case strings.HasPrefix(tok, "^"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false
		}
		lo := semver{maj, minV, pat, pre}
		if compareSemver(ver, lo) < 0 {
			return false, true
		}
		var hi semver
		switch {
		case maj > 0:
			hi = semver{maj + 1, 0, 0, ""}
		case minV > 0 || cnt == 1:
			if cnt == 1 {
				hi = semver{1, 0, 0, ""}
			} else {
				hi = semver{0, minV + 1, 0, ""}
			}
		case cnt == 2:
			hi = semver{0, 1, 0, ""}
		default:
			hi = semver{0, 0, pat + 1, ""}
		}
		return compareSemver(ver, hi) < 0, true

	case strings.HasPrefix(tok, "~"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false
		}
		lo := semver{maj, minV, pat, pre}
		if compareSemver(ver, lo) < 0 {
			return false, true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, true

	case strings.HasPrefix(tok, ">="):
		maj, minV, pat, _, pre, ok := parsePartialSemver(tok[2:])
		if !ok {
			return false, false
		}
		return compareSemver(ver, semver{maj, minV, pat, pre}) >= 0, true

	case strings.HasPrefix(tok, "<="):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[2:])
		if !ok {
			return false, false
		}
		if cnt == 3 {
			return compareSemver(ver, semver{maj, minV, pat, pre}) <= 0, true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, true

	case strings.HasPrefix(tok, ">"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false
		}
		if cnt == 3 {
			return compareSemver(ver, semver{maj, minV, pat, pre}) > 0, true
		}
		var lo semver
		if cnt == 1 {
			lo = semver{maj + 1, 0, 0, ""}
		} else {
			lo = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, lo) >= 0, true

	case strings.HasPrefix(tok, "<"):
		maj, minV, pat, _, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false
		}
		return compareSemver(ver, semver{maj, minV, pat, pre}) < 0, true

	default:
		raw := strings.TrimPrefix(tok, "=")
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(raw)
		if !ok {
			return false, false
		}
		lo := semver{maj, minV, pat, pre}
		if cnt == 3 {
			return compareSemver(ver, lo) == 0, true
		}
		if compareSemver(ver, lo) < 0 {
			return false, true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, true
	}
}
