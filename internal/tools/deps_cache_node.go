package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ---- JS/TS node_modules version verification & .pnpm exact-version lookup ----

type nodeModulesTarget struct {
	nmParentDir  string // dir containing the outermost node_modules ("" for root)
	pkgDirRel    string // repo-relative dir of the package (e.g. "packages/app/node_modules/@scope/pkg")
	pkgName      string // e.g. "foo" or "@scope/pkg"
	subPath      string // path inside the package (may be "" for directory globs)
	isDirectPnpm bool   // true when path already traverses node_modules/.pnpm/
	nested       bool   // true when path traverses nested node_modules (e.g. node_modules/a/node_modules/b)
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
		nested:       lastNM != firstNM && !isDirectPnpm,
	}, true
}

type jsHeadVersion struct {
	exact     string
	pnpmRaw   string // optional raw pnpm version with peer suffix (e.g. "1.2.4(react@18.2.0)")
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

type pnpmImporterDep struct {
	ver string
	raw string
}

type parsedPnpmLock struct {
	importers map[string]map[string]pnpmImporterDep // importer path (e.g. "." or "packages/app") -> pkg -> dep
	packages  map[string][]string                   // pkg -> sorted unique versions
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
		importers: map[string]map[string]pnpmImporterDep{},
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
		rawUnquoted := unquoteYAML(rawVer)
		ver := cleanPnpmVersion(rawUnquoted)
		if imp == "" || pkg == "" || ver == "" {
			return
		}
		if out.importers[imp] == nil {
			out.importers[imp] = map[string]pnpmImporterDep{}
		}
		if _, exists := out.importers[imp][pkg]; !exists {
			out.importers[imp][pkg] = pnpmImporterDep{ver: ver, raw: rawUnquoted}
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
		slices.Sort(out.packages[pkg])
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

	// 1. package-lock.json: require exact package-path match in lockfile v2/v3
	// packages map; only use flat v1 dependencies map for top-level root targets.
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
		if !t.nested && pkgKey == "node_modules/"+t.pkgName {
			if ver := pl.deps[t.pkgName]; ver != "" {
				return jsHeadVersion{exact: ver, display: ver}, nil
			}
		}
		if t.nested {
			return jsHeadVersion{}, nil
		}
	}

	// 2. pnpm-lock.yaml: match only the owning workspace importer (never fall back
	// from a workspace importer to root "."), then fall back to packages list.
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
		if !t.nested {
			impKey := relBetweenSlash(dir, t.nmParentDir)
			if imp := pl.importers[impKey]; imp != nil {
				if dep, ok := imp[t.pkgName]; ok && dep.ver != "" {
					return jsHeadVersion{exact: dep.ver, pnpmRaw: dep.raw, display: dep.ver}, nil
				}
			}
		}
		if vers := pl.packages[t.pkgName]; len(vers) == 1 {
			return jsHeadVersion{exact: vers[0], display: vers[0]}, nil
		} else if len(vers) > 1 {
			return jsHeadVersion{allowed: vers, display: strings.Join(vers, " | ")}, nil
		}
	}

	// 3. package.json: skip for nested transitive dependencies (node_modules/a/node_modules/b).
	// Stop at the nearest owning workspace package.json so a workspace target is
	// never compared against an unrelated root package.json version.
	if t.nested {
		return jsHeadVersion{}, nil
	}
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
			// Owning workspace package.json exists but does not declare this package directly;
			// do not inherit an unrelated root package.json version.
			return jsHeadVersion{}, nil
		}
		if strings.HasPrefix(spec, "npm:") {
			if at := strings.LastIndexByte(spec, '@'); at > 4 {
				spec = strings.TrimSpace(spec[at+1:])
			} else {
				return jsHeadVersion{}, nil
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

// pnpmPeerDirCandidates derives expected .pnpm virtual-store directory names
// from a pnpm importer's raw version string (e.g. "1.2.4(react@18.2.0)" ->
// "<escapedPkg>@1.2.4_react@18.2.0").
func pnpmPeerDirCandidates(escapedPkg, exactVer, rawVer string) []string {
	if rawVer == "" || rawVer == exactVer {
		return nil
	}
	var cands []string
	add := func(s string) {
		if s != "" && !strings.ContainsAny(s, "/\\\r\n\x00:") && !strings.Contains(s, "..") {
			cands = append(cands, s)
		}
	}
	// pnpm v5/v6 underscore form: "1.2.4_react@18.2.0"
	if strings.HasPrefix(rawVer, exactVer+"_") {
		add(escapedPkg + "@" + strings.ReplaceAll(rawVer, "/", "+"))
	}
	// pnpm v6/v9 parenthesized form: "1.2.4(react@18.2.0)(@types/node@20.0.0)"
	if idx := strings.IndexByte(rawVer, '('); idx > 0 {
		suffix := rawVer[idx:]
		converted := strings.ReplaceAll(suffix, ")(", "_")
		converted = strings.TrimPrefix(converted, "(")
		converted = strings.TrimSuffix(converted, ")")
		converted = strings.ReplaceAll(converted, "/", "+")
		if converted != "" {
			add(escapedPkg + "@" + exactVer + "_" + converted)
		}
		add(escapedPkg + "@" + strings.ReplaceAll(rawVer, "/", "+"))
	}
	return cands
}

func (env Env) resolveLocalPnpmPackage(fsRoot, nmParentDir, pkgName, exactVer, pnpmRaw string) (string, bool, error) {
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
		// 1. Exact peer-suffixed match derived from pnpm-lock.yaml importer when present.
		for _, peerCand := range pnpmPeerDirCandidates(escapedPkg, exactVer, pnpmRaw) {
			pkgRoot, ok, perr := checkEntry(pnpmDir, peerCand)
			if perr != nil {
				return "", false, perr
			}
			if ok {
				return pkgRoot, true, nil
			}
		}
		// 2. Direct match: <escapedPkg>@<ver> (standard pnpm) and literal <pkg>@<ver>.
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
		// 3. Fallback peer-suffixed match: <escapedPkg>@<ver>_... or <escapedPkg>@<ver>(...
		entries, rerr := os.ReadDir(pnpmDir)
		if rerr != nil {
			continue
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(names)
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
	if env.systemDepCacheDisabled() {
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
	if env.systemDepCacheDisabled() {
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
			pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact, headVer.pnpmRaw)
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
		pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact, headVer.pnpmRaw)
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
	if env.systemDepCacheDisabled() {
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
	pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact, headVer.pnpmRaw)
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
	slices.SortFunc(files, func(a, b dependencyFile) int { return cmp.Compare(a.path, b.path) })
	return depWalkResult{
		files: files,
		hit:   hit,
		notes: []string{systemCacheTag(t.pkgName, headVer.exact)},
	}, true, nil
}

// enrichNodeModulesWalk verifies installed JS package versions for local
// node_modules walk results against PR head manifests/lockfiles. When a single
// targeted package is stale and exact head version exists in repo-local .pnpm,
// it upgrades the local files to the exact .pnpm copy (including when the local
// stale copy matched zero files for the glob); otherwise it attaches a clear
// version mismatch annotation.
func (env Env) enrichNodeModulesWalk(ctx context.Context, cleanGlob string, res depWalkResult) (depWalkResult, error) {
	if env.systemDepCacheDisabled() || res.base {
		return res, nil
	}
	fsRoot := env.localNodeModulesRoot()
	if fsRoot == "" {
		return res, nil
	}

	// Check if glob targets a single specific node_modules package.
	lit, _ := splitGlobLiteralPrefix(cleanGlob)
	if t, ok := parseNodeModulesTarget(lit); ok && !t.isDirectPnpm {
		hasCommittedOnly := len(res.files) > 0
		for _, f := range res.files {
			if f.oid == "" && !f.fromSnapshot && f.root == "" {
				hasCommittedOnly = false
				break
			}
		}
		if hasCommittedOnly {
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
			pnpmPkgRoot, found, perr := env.resolveLocalPnpmPackage(fsRoot, t.nmParentDir, t.pkgName, headVer.exact, headVer.pnpmRaw)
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
				slices.SortFunc(kept, func(a, b dependencyFile) int { return cmp.Compare(a.path, b.path) })
				res.files = kept
				res.hit = res.hit || hit
				res.notes = append(res.notes, systemCacheTag(t.pkgName, headVer.exact))
				return res, nil
			}
		}
		res.notes = append(res.notes, versionMismatchNote(installed, headVer.display))
		return res, nil
	}

	if len(res.files) == 0 {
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

// isComparableSemverRange validates the entire npm semver range grammar up front
// so unparseable specifiers (tags, protocols, catalog:, etc.) are cleanly ignored.
func isComparableSemverRange(spec string) bool {
	s := strings.TrimSpace(spec)
	if s == "" || s == "*" || s == "x" || s == "X" {
		return false
	}
	branches := strings.Split(s, "||")
	hasBranch := false
	for _, branch := range branches {
		b := strings.TrimSpace(branch)
		if b == "" {
			return false
		}
		hasBranch = true
		_, valid := evalSemverBranch(semver{0, 0, 0, ""}, b)
		if !valid {
			return false
		}
	}
	return hasBranch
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
			return true
		}
		if matched {
			return true
		}
	}
	return false
}

func splitHyphenRange(branch string) (left, right string, ok bool) {
	fields := strings.Fields(branch)
	for i := 1; i < len(fields)-1; i++ {
		if fields[i] == "-" {
			return strings.Join(fields[:i], " "), strings.Join(fields[i+1:], " "), true
		}
	}
	return "", "", false
}

func evalSemverBranch(ver semver, branch string) (matched, valid bool) {
	// Hyphen range: "A - B"
	if left, right, hasHyphen := splitHyphenRange(branch); hasHyphen {
		lmaj, lmin, lpat, _, lpre, lok := parsePartialSemver(left)
		rmaj, rmin, rpat, rcnt, rpre, rok := parsePartialSemver(right)
		if !lok || !rok {
			return false, false
		}
		if ver.pre != "" {
			sameLeft := lpre != "" && ver.major == lmaj && ver.minor == lmin && ver.patch == lpat
			sameRight := rpre != "" && ver.major == rmaj && ver.minor == rmin && ver.patch == rpat
			if !sameLeft && !sameRight {
				return false, true
			}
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

	tokens := splitSemverComparators(branch)
	if len(tokens) == 0 {
		return false, false
	}
	preAllowed := ver.pre == ""
	allMatched := true
	for _, tok := range tokens {
		ok, compPreMatch, valid := evalSemverComparator(ver, tok)
		if !valid {
			return false, false
		}
		if compPreMatch {
			preAllowed = true
		}
		if !ok {
			allMatched = false
		}
	}
	return allMatched && preAllowed, true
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

func evalSemverComparator(ver semver, tok string) (matched, preAllowed, valid bool) {
	if tok == "*" || tok == "x" || tok == "X" {
		return true, false, true
	}
	sameTuplePre := func(maj, minV, pat int, pre string) bool {
		return pre != "" && ver.major == maj && ver.minor == minV && ver.patch == pat
	}
	switch {
	case strings.HasPrefix(tok, "^"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false, false
		}
		lo := semver{maj, minV, pat, pre}
		if compareSemver(ver, lo) < 0 {
			return false, sameTuplePre(maj, minV, pat, pre), true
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
		return compareSemver(ver, hi) < 0, sameTuplePre(maj, minV, pat, pre), true

	case strings.HasPrefix(tok, "~"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false, false
		}
		lo := semver{maj, minV, pat, pre}
		if compareSemver(ver, lo) < 0 {
			return false, sameTuplePre(maj, minV, pat, pre), true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, sameTuplePre(maj, minV, pat, pre), true

	case strings.HasPrefix(tok, ">="):
		maj, minV, pat, _, pre, ok := parsePartialSemver(tok[2:])
		if !ok {
			return false, false, false
		}
		return compareSemver(ver, semver{maj, minV, pat, pre}) >= 0, sameTuplePre(maj, minV, pat, pre), true

	case strings.HasPrefix(tok, "<="):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[2:])
		if !ok {
			return false, false, false
		}
		if cnt == 3 {
			return compareSemver(ver, semver{maj, minV, pat, pre}) <= 0, sameTuplePre(maj, minV, pat, pre), true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, sameTuplePre(maj, minV, pat, pre), true

	case strings.HasPrefix(tok, ">"):
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false, false
		}
		if cnt == 3 {
			return compareSemver(ver, semver{maj, minV, pat, pre}) > 0, sameTuplePre(maj, minV, pat, pre), true
		}
		var lo semver
		if cnt == 1 {
			lo = semver{maj + 1, 0, 0, ""}
		} else {
			lo = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, lo) >= 0, sameTuplePre(maj, minV, pat, pre), true

	case strings.HasPrefix(tok, "<"):
		maj, minV, pat, _, pre, ok := parsePartialSemver(tok[1:])
		if !ok {
			return false, false, false
		}
		return compareSemver(ver, semver{maj, minV, pat, pre}) < 0, sameTuplePre(maj, minV, pat, pre), true

	default:
		raw := strings.TrimPrefix(tok, "=")
		maj, minV, pat, cnt, pre, ok := parsePartialSemver(raw)
		if !ok {
			return false, false, false
		}
		lo := semver{maj, minV, pat, pre}
		if cnt == 3 {
			return compareSemver(ver, lo) == 0, sameTuplePre(maj, minV, pat, pre), true
		}
		if compareSemver(ver, lo) < 0 {
			return false, sameTuplePre(maj, minV, pat, pre), true
		}
		var hi semver
		if cnt == 1 {
			hi = semver{maj + 1, 0, 0, ""}
		} else {
			hi = semver{maj, minV + 1, 0, ""}
		}
		return compareSemver(ver, hi) < 0, sameTuplePre(maj, minV, pat, pre), true
	}
}
