package plan

import (
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
)

const (
	maxEvidenceFileBytes = 256 << 10
	maxEvidenceBytes     = 4 << 20
	maxEvidenceFiles     = 256
	maxEvidenceNames     = 512
	maxEvidenceFanout    = 8

	weakAffinity           = 45
	mergeAffinityThreshold = 60
	strongAffinity         = 80
)

type changeSide uint8

const (
	addedSide changeSide = 1 << iota
	removedSide
)

type filePair struct{ left, right int }

func makePair(left, right int) filePair {
	return filePair{min(left, right), max(left, right)}
}

type affinityEdge struct {
	filePair
	score   int
	reason  string
	reverse bool
}

type nameOccurrence struct {
	index int
	side  changeSide
}

type fileProfile struct {
	dir         string
	base        string
	ext         string
	stem        string
	pairStem    string
	test        bool
	header      bool
	cSource     bool
	declaration bool
	docs        bool
	commentOnly bool
	allowNames  bool
	configHint  string
	size        int
	rawBytes    int
}

var (
	testSuffix      = regexp.MustCompile(`(?:[._-](?:test|spec)|Test)$`)
	quotedFile      = regexp.MustCompile(`["']([a-zA-Z0-9_./-]{1,240}\.[a-zA-Z0-9]{1,10})["']`)
	quotedRelModule = regexp.MustCompile(`["'](\.\.?/[a-zA-Z0-9_./-]{1,240})["']`)
	quotedInclude   = regexp.MustCompile(`^#\s*include\s*"`)
	staticImport    = regexp.MustCompile(`^(?:import\s*|(?:import|export)\b[^;"'/]*\bfrom\s*)$`)
	moduleCall      = regexp.MustCompile(`^(?:(?:const|let|var)\s+[\w${}, ]+\s*=\s*)?(?:await\s+)?(?:import|require)\s*\(\s*$`)
	pyRelImport     = regexp.MustCompile(`^from\s+(\.+[a-zA-Z0-9_.]*)\s+import\b`)
	changedName     = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]{3,63}\b`)
	defLinePattern  = regexp.MustCompile(`^(?:export\s+(?:default\s+)?)?(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?(?:func(?:\s*\([^)]*\))?|type|interface|struct|class|def|message|enum|trait|service|schema|record|protocol)\s+([A-Za-z_][A-Za-z0-9_]{3,63})\b`)
)

func rawDiffBytes(f *diff.File) int {
	if f == nil {
		return 0
	}
	total := len(f.Path) + len(f.OldPath) + 32
	for _, h := range f.Hunks {
		total += 24
		for _, l := range h.Lines {
			total += len(l.Text) + 8
		}
	}
	return total
}

func profileFile(f *diff.File, computeRenderedSize bool) fileProfile {
	clean := path.Clean(strings.ReplaceAll(f.Path, "\\", "/"))
	base := path.Base(clean)
	ext := strings.ToLower(path.Ext(base))
	stem := strings.TrimSuffix(base, path.Ext(base))
	dir := path.Dir(clean)

	decl := false
	if strings.HasSuffix(strings.ToLower(base), ".d.ts") {
		decl = true
		stem = strings.TrimSuffix(base, base[len(base)-5:])
	}

	trimmed := testSuffix.ReplaceAllString(stem, "")
	if strings.HasPrefix(trimmed, "test_") {
		trimmed = strings.TrimPrefix(trimmed, "test_")
	} else if strings.HasPrefix(trimmed, "test-") {
		trimmed = strings.TrimPrefix(trimmed, "test-")
	}

	info := fileProfile{
		dir:         dir,
		base:        base,
		ext:         ext,
		stem:        stem,
		pairStem:    trimmed,
		test:        trimmed != stem && trimmed != "",
		declaration: decl,
		rawBytes:    rawDiffBytes(f),
	}
	if computeRenderedSize {
		info.size = len(diff.NumberedFile(f, nil))
	}
	switch ext {
	case ".h", ".hpp", ".hh", ".hxx":
		info.header = true
	case ".c", ".cc", ".cpp", ".cxx", ".mm":
		info.cSource = true
	case ".md", ".rst", ".adoc":
		info.docs = true
	}

	summary, allowNames := changeSummary(f)
	info.allowNames = allowNames
	if summary == commentOnlySummary {
		info.commentOnly = true
	} else if summary != "" {
		info.configHint = summary
	}
	return info
}

func isTSExt(ext string) bool {
	switch ext {
	case ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

func isJSTSExt(ext string) bool {
	switch ext {
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

func moduleReference(ext, prefix, suffix string) bool {
	if !isJSTSExt(ext) {
		return false
	}
	return staticImport.MatchString(prefix) || (moduleCall.MatchString(prefix) && strings.HasPrefix(strings.TrimSpace(suffix), ")"))
}

func isSchemaExt(ext string) bool {
	switch ext {
	case ".proto", ".graphql", ".gql", ".sql", ".thrift", ".fbs":
		return true
	}
	return false
}

func usefulSymbol(name string) bool {
	switch strings.ToLower(name) {
	case "func", "function", "class", "interface", "struct", "return", "switch", "case", "else", "catch", "while",
		"type", "const", "import", "export", "public", "private", "static", "self", "this", "super", "null", "none",
		"true", "false", "string", "object", "list", "array", "optional", "error", "context", "diff", "template",
		"request", "response", "result", "value", "name", "data", "args", "init", "main", "test", "apply", "groups",
		"candidates", "content", "builder", "writestring", "containsfunc", "contains", "mustcompile", "sort", "nil",
		"bool", "byte", "rune", "uint", "int64", "int32", "uint64", "uint32", "float64", "float32", "from", "with",
		"default", "break", "continue", "defer", "range", "select", "package", "async", "await", "yield", "throw",
		"finally", "extends", "implements", "override", "virtual", "final", "abstract", "protected", "internal",
		"readonly", "mut", "impl", "trait", "enum", "match", "where", "union":
		return false
	}
	return true
}

type lexState struct {
	inBlock    bool
	tripleChar byte
	inBacktick bool
}

func supportsBacktickString(ext string) bool {
	return ext == ".go" || isJSTSExt(ext)
}

func supportsTripleQuote(ext string) bool {
	switch ext {
	case ".py", ".pyi", ".java", ".kt", ".kts", ".scala", ".swift", ".cs":
		return true
	}
	return false
}

func supportsSlashComments(ext string) bool {
	return commentPrefix(ext) == "//" || ext == ".proto" || ext == ".thrift" || ext == ".fbs"
}

func supportsHashComments(ext string) bool {
	return commentPrefix(ext) == "#" || ext == ".graphql" || ext == ".gql"
}

func stripCommentsAndStrings(line, ext string, st *lexState) string {
	slashComments := supportsSlashComments(ext)
	hashComments := supportsHashComments(ext)
	sqlComments := ext == ".sql"
	backtickStrings := supportsBacktickString(ext)
	tripleQuotes := supportsTripleQuote(ext)

	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if st.inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				break
			}
			st.inBlock = false
			i += end + 2
			b.WriteByte(' ')
			continue
		}
		if st.tripleChar != 0 {
			delim := string([]byte{st.tripleChar, st.tripleChar, st.tripleChar})
			end := strings.Index(line[i:], delim)
			if end < 0 {
				break
			}
			st.tripleChar = 0
			i += end + 3
			b.WriteByte(' ')
			continue
		}
		if st.inBacktick {
			end := strings.IndexByte(line[i:], '`')
			if end < 0 {
				break
			}
			st.inBacktick = false
			i += end + 1
			b.WriteByte(' ')
			continue
		}

		ch := line[i]
		if slashComments && ch == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				st.inBlock = true
				i += 2
				b.WriteByte(' ')
				continue
			}
		}
		if sqlComments && ch == '-' && i+1 < len(line) && line[i+1] == '-' {
			break
		}
		if sqlComments && ch == '/' && i+1 < len(line) && line[i+1] == '*' {
			st.inBlock = true
			i += 2
			b.WriteByte(' ')
			continue
		}
		if hashComments && ch == '#' {
			break
		}
		if tripleQuotes && (ch == '"' || ch == '\'') && i+2 < len(line) && line[i+1] == ch && line[i+2] == ch {
			st.tripleChar = ch
			i += 3
			b.WriteByte(' ')
			continue
		}
		if backtickStrings && ch == '`' {
			st.inBacktick = true
			i++
			b.WriteByte(' ')
			continue
		}
		if ch == '"' || ch == '\'' {
			if ch == '\'' && ext == ".rs" {
				// Avoid consuming Rust lifetime annotations like 'a as char literals.
				closeIdx := -1
				for j := i + 1; j < len(line) && j <= i+4; j++ {
					if line[j] == '\\' {
						j++
						continue
					}
					if line[j] == '\'' {
						closeIdx = j
						break
					}
				}
				if closeIdx < 0 {
					b.WriteByte(' ')
					i++
					continue
				}
				b.WriteByte(' ')
				i = closeIdx + 1
				continue
			}
			quote := ch
			i++
			for i < len(line) {
				if line[i] == '\\' && i+1 < len(line) {
					i += 2
					continue
				}
				if line[i] == quote {
					i++
					break
				}
				i++
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return b.String()
}

func changedNames(f *diff.File, ext string) (map[string]changeSide, map[string]bool) {
	names := make(map[string]changeSide)
	defs := make(map[string]bool)
	for _, h := range f.Hunks {
		var baseState, headState lexState
		for _, line := range h.Lines {
			if len(line.Text) > 4096 {
				continue
			}
			if line.Kind == diff.LineContext {
				_ = stripCommentsAndStrings(line.Text, ext, &baseState)
				_ = stripCommentsAndStrings(line.Text, ext, &headState)
				continue
			}
			side := addedSide
			st := &headState
			if line.Kind == diff.LineRemoved {
				side = removedSide
				st = &baseState
			}
			code := strings.TrimSpace(stripCommentsAndStrings(line.Text, ext, st))
			if code == "" {
				continue
			}
			if m := defLinePattern.FindStringSubmatch(code); m != nil && usefulSymbol(m[1]) {
				defs[m[1]] = true
			}
			for _, span := range changedName.FindAllStringIndex(code, -1) {
				name := code[span[0]:span[1]]
				if !usefulSymbol(name) {
					continue
				}
				tail := strings.TrimLeft(code[span[1]:], " \t")
				if !strings.ContainsAny(name, "_ABCDEFGHIJKLMNOPQRSTUVWXYZ") && !strings.HasPrefix(tail, "(") {
					continue
				}
				if len(names) < maxEvidenceNames || names[name] != 0 {
					names[name] |= side
				}
			}
		}
	}
	return names, defs
}

type evidenceAnalysis struct {
	files    []*diff.File
	profiles []fileProfile
	postings map[string][]nameOccurrence
	defs     []map[string]bool
	edges    []affinityEdge
}

func analyzeFiles(files []*diff.File) *evidenceAnalysis {
	a := &evidenceAnalysis{
		files:    files,
		profiles: make([]fileProfile, len(files)),
	}
	for i, f := range files {
		a.profiles[i] = profileFile(f, true)
	}
	// Shared-symbol postings are strictly bounded by maxEvidenceFiles, while
	// path-level affinity (test/source, header/source, .d.ts, relative imports)
	// always runs regardless of file count.
	a.postings, a.defs = buildPostings(files, a.profiles)
	a.edges = buildAffinityEdges(files, a.profiles, a.postings, a.defs)
	return a
}

func buildPostings(files []*diff.File, profiles []fileProfile) (map[string][]nameOccurrence, []map[string]bool) {
	if len(files) > maxEvidenceFiles {
		return nil, nil
	}
	postings := make(map[string][]nameOccurrence)
	defs := make([]map[string]bool, len(files))
	remaining := maxEvidenceBytes
	for idx, f := range files {
		if f.Binary || f.Status == diff.StatusDeleted || !profiles[idx].allowNames {
			continue
		}
		if profiles[idx].rawBytes > maxEvidenceFileBytes {
			continue
		}
		remaining -= profiles[idx].rawBytes
		if remaining < 0 {
			return nil, nil
		}
		names, fileDefs := changedNames(f, profiles[idx].ext)
		defs[idx] = fileDefs
		for name, side := range names {
			if len(postings[name]) <= maxEvidenceFanout {
				postings[name] = append(postings[name], nameOccurrence{index: idx, side: side})
			}
		}
	}
	return postings, defs
}

func isTestDirName(name string) bool {
	switch name {
	case "__tests__", "tests", "test", "spec", "specs":
		return true
	}
	return false
}

func mirroredDirs(dirA, dirB string) bool {
	a := path.Clean(dirA)
	b := path.Clean(dirB)
	if a == b {
		return true
	}
	// Immediate test subdirectory (e.g. pkg/a <-> pkg/a/__tests__).
	if path.Dir(a) == b && isTestDirName(path.Base(a)) {
		return true
	}
	if path.Dir(b) == a && isTestDirName(path.Base(b)) {
		return true
	}
	norm := func(d string) (string, bool) {
		if d == "." {
			return "", false
		}
		parts := strings.Split(d, "/")
		marked := false
		for len(parts) > 0 && isTestDirName(parts[len(parts)-1]) {
			parts = parts[:len(parts)-1]
			marked = true
		}
		if len(parts) >= 2 && parts[0] == "src" && (parts[1] == "main" || parts[1] == "test") {
			parts = parts[2:]
			marked = true
		} else if len(parts) > 0 {
			switch parts[0] {
			case "src", "lib", "pkg", "internal", "cmd", "app", "include", "inc", "tests", "test", "spec", "specs", "__tests__":
				parts = parts[1:]
				marked = true
			}
		}
		return strings.Join(parts, "/"), marked
	}
	na, ma := norm(a)
	nb, mb := norm(b)
	if !ma && !mb {
		return false
	}
	return na == nb
}

func buildAffinityEdges(files []*diff.File, profiles []fileProfile, postings map[string][]nameOccurrence, defs []map[string]bool) []affinityEdge {
	type stemExtKey struct {
		stem string
		ext  string
	}
	type dirStemExtKey struct {
		dir  string
		stem string
		ext  string
	}
	type dirStemKey struct {
		dir  string
		stem string
	}
	byStemExt := make(map[stemExtKey][]int)
	byStem := make(map[string][]int)
	byDirStemExt := make(map[dirStemExtKey][]int)
	byDirStem := make(map[dirStemKey][]int)
	paths := make(map[string]int)
	basenames := make(map[string]int)
	indexUnique := func(index map[string]int, key string, id int) {
		if prev, ok := index[key]; ok && prev != id {
			index[key] = -1
		} else {
			index[key] = id
		}
	}
	for id, f := range files {
		info := profiles[id]
		if info.pairStem != "" {
			byStem[info.pairStem] = append(byStem[info.pairStem], id)
			byStemExt[stemExtKey{stem: info.pairStem, ext: info.ext}] = append(byStemExt[stemExtKey{stem: info.pairStem, ext: info.ext}], id)
			byDirStemExt[dirStemExtKey{dir: info.dir, stem: info.pairStem, ext: info.ext}] = append(byDirStemExt[dirStemExtKey{dir: info.dir, stem: info.pairStem, ext: info.ext}], id)
		}
		if info.stem != "" {
			byDirStem[dirStemKey{dir: info.dir, stem: info.stem}] = append(byDirStem[dirStemKey{dir: info.dir, stem: info.stem}], id)
		}
		clean := path.Clean(strings.ReplaceAll(f.Path, "\\", "/"))
		indexUnique(paths, clean, id)
		indexUnique(basenames, path.Base(clean), id)
	}

	links := make(map[filePair]affinityEdge)
	record := func(from, to, score int, reason string) {
		if from == to || from < 0 || to < 0 {
			return
		}
		key := makePair(from, to)
		edge := links[key]
		if reason != "" && (edge.reason == "" || score > edge.score || (score == edge.score && reason < edge.reason)) {
			edge.reason, edge.reverse = reason, from != key.left
		}
		edge.filePair, edge.score = key, max(score, edge.score)
		links[key] = edge
	}

	// Shared changed-symbol postings (sorted by symbol name for determinism).
	shared := make(map[filePair]int)
	exclusiveLink := make(map[filePair]bool)
	symbolNames := make([]string, 0, len(postings))
	for name := range postings {
		symbolNames = append(symbolNames, name)
	}
	slices.Sort(symbolNames)
	for _, name := range symbolNames {
		occurrences := postings[name]
		if len(occurrences) < 2 || len(occurrences) > maxEvidenceFanout {
			continue
		}
		for offset, left := range occurrences {
			for _, right := range occurrences[offset+1:] {
				if left.side == addedSide|removedSide && right.side == addedSide|removedSide {
					continue
				}
				key := makePair(left.index, right.index)
				shared[key]++
				if len(occurrences) == 2 {
					migrated := (left.side == removedSide && right.side == addedSide) ||
						(left.side == addedSide && right.side == removedSide)
					defined := (defs != nil && (defs[left.index][name] || defs[right.index][name])) ||
						isSchemaExt(profiles[left.index].ext) || isSchemaExt(profiles[right.index].ext)
					if migrated || defined {
						exclusiveLink[key] = true
					}
				}
			}
		}
	}
	sharedKeys := make([]filePair, 0, len(shared))
	for key := range shared {
		sharedKeys = append(sharedKeys, key)
	}
	slices.SortFunc(sharedKeys, func(a, b filePair) int {
		return cmp.Or(a.left-b.left, a.right-b.right)
	})
	for _, key := range sharedKeys {
		count := shared[key]
		if count >= 2 {
			record(key.left, key.right, 65+min(count, 10), "")
		} else if count == 1 && exclusiveLink[key] {
			record(key.left, key.right, mergeAffinityThreshold, "")
		}
	}

	resolveRelativeModule := func(id int, spec string) int {
		info := profiles[id]
		local := path.Clean(path.Join(info.dir, spec))
		if other, ok := paths[local]; ok && other >= 0 {
			return other
		}
		// TypeScript ESM imports commonly reference .js/.jsx/.mjs/.cjs for .ts/.tsx/.mts/.cts sources.
		if isTSExt(info.ext) {
			for _, pairExt := range [][2]string{
				{".js", ".ts"},
				{".js", ".tsx"},
				{".js", ".d.ts"},
				{".jsx", ".tsx"},
				{".jsx", ".ts"},
				{".mjs", ".mts"},
				{".cjs", ".cts"},
			} {
				if strings.HasSuffix(local, pairExt[0]) {
					cand := strings.TrimSuffix(local, pairExt[0]) + pairExt[1]
					if other, ok := paths[cand]; ok && other >= 0 {
						return other
					}
				}
			}
		}
		// Extensionless JS/TS relative imports.
		if path.Ext(local) == "" {
			for _, suffix := range []string{
				".ts", ".tsx", ".mts", ".cts", ".js", ".jsx", ".mjs", ".cjs", ".d.ts",
				"/index.ts", "/index.tsx", "/index.js", "/index.jsx",
			} {
				if other, ok := paths[local+suffix]; ok && other >= 0 {
					return other
				}
			}
		}
		return -1
	}

	resolveInclude := func(id int, name string) (int, int) {
		info := profiles[id]
		local := path.Clean(path.Join(info.dir, name))
		if other, ok := paths[local]; ok && other >= 0 {
			return other, 90
		}
		if !strings.Contains(name, "/") {
			if other, ok := basenames[name]; ok && other >= 0 && (profiles[other].header || profiles[other].cSource) {
				return other, 85
			}
		} else {
			if other, ok := paths[path.Clean(name)]; ok && other >= 0 {
				return other, 85
			}
			// Unique suffix match (e.g. #include "pkg/foo.h" -> include/pkg/foo.h).
			suffix := "/" + path.Clean(name)
			match := -1
			for p, idx := range paths {
				if idx >= 0 && strings.HasSuffix(p, suffix) {
					if match >= 0 {
						match = -1
						break
					}
					match = idx
				}
			}
			if match >= 0 {
				return match, 85
			}
		}
		return -1, 0
	}

	resolvePyRelative := func(id int, mod string) int {
		dots := 0
		for dots < len(mod) && mod[dots] == '.' {
			dots++
		}
		if dots == 0 {
			return -1
		}
		baseDir := profiles[id].dir
		for i := 1; i < dots; i++ {
			baseDir = path.Dir(baseDir)
		}
		rest := strings.ReplaceAll(mod[dots:], ".", "/")
		target := baseDir
		if rest != "" {
			target = path.Join(baseDir, rest)
		}
		for _, cand := range []string{target + ".py", path.Join(target, "__init__.py")} {
			if other, ok := paths[path.Clean(cand)]; ok && other >= 0 {
				return other
			}
		}
		return -1
	}

	remaining := maxEvidenceBytes
	for id, f := range files {
		info := profiles[id]

		// Always pair same-directory test/source and header/source/.d.ts pairs
		// regardless of global stem fanout.
		if info.pairStem != "" {
			for _, other := range byDirStemExt[dirStemExtKey{dir: info.dir, stem: info.pairStem, ext: info.ext}] {
				if other <= id {
					continue
				}
				if info.test != profiles[other].test {
					record(id, other, 95, "forms a test/source pair with")
				}
			}
		}
		if info.stem != "" {
			for _, other := range byDirStem[dirStemKey{dir: info.dir, stem: info.stem}] {
				if other <= id {
					continue
				}
				peer := profiles[other]
				if (info.header && peer.cSource) || (info.cSource && peer.header) {
					record(id, other, 95, "forms a header/source pair with")
				} else if info.declaration != peer.declaration && isJSTSExt(info.ext) && isJSTSExt(peer.ext) {
					record(id, other, 85, "forms a declaration/source pair with")
				}
			}
		}

		// Cross-directory test/source pairs: always check mirrored-directory
		// counterparts, and apply maxEvidenceFanout only to general fallbacks.
		if info.pairStem != "" {
			matches := byStemExt[stemExtKey{stem: info.pairStem, ext: info.ext}]
			var mirroredCounterparts []int
			for _, other := range matches {
				if other == id {
					continue
				}
				peer := profiles[other]
				if info.dir != peer.dir && info.test != peer.test && mirroredDirs(info.dir, peer.dir) {
					mirroredCounterparts = append(mirroredCounterparts, other)
				}
			}
			if len(mirroredCounterparts) == 1 {
				other := mirroredCounterparts[0]
				if other > id {
					record(id, other, 85, "forms a test/source pair with")
				}
			}
			if len(matches) <= maxEvidenceFanout {
				for _, other := range matches {
					if other <= id {
						continue
					}
					peer := profiles[other]
					if info.dir == peer.dir || info.test == peer.test {
						continue
					}
					key := makePair(id, other)
					switch {
					case mirroredDirs(info.dir, peer.dir) || shared[key] > 0:
						record(id, other, 85, "forms a test/source pair with")
					case len(matches) == 2:
						record(id, other, strongAffinity, "forms a test/source pair with")
					default:
						record(id, other, weakAffinity, "may form a test/source pair with")
					}
				}
			}

			// Cross-directory C/C++ header/source pairs and .d.ts declaration pairs.
			stemMatches := byStem[info.pairStem]
			if info.header || info.cSource {
				var mirroredHS []int
				for _, other := range stemMatches {
					if other == id {
						continue
					}
					peer := profiles[other]
					if info.dir != peer.dir && info.stem == peer.stem && ((info.header && peer.cSource) || (info.cSource && peer.header)) && mirroredDirs(info.dir, peer.dir) {
						mirroredHS = append(mirroredHS, other)
					}
				}
				if len(mirroredHS) == 1 && mirroredHS[0] > id {
					record(id, mirroredHS[0], 85, "forms a header/source pair with")
				}
			}
			if len(stemMatches) <= maxEvidenceFanout {
				headerSourceCount := 0
				for _, m := range stemMatches {
					if profiles[m].stem == info.stem && (profiles[m].header || profiles[m].cSource) {
						headerSourceCount++
					}
				}
				for _, other := range stemMatches {
					if other <= id {
						continue
					}
					peer := profiles[other]
					if info.dir == peer.dir {
						continue
					}
					key := makePair(id, other)
					headerSource := info.stem == peer.stem && ((info.header && peer.cSource) || (info.cSource && peer.header))
					declPair := info.stem == peer.stem && info.declaration != peer.declaration && (isJSTSExt(info.ext) && isJSTSExt(peer.ext))
					if headerSource {
						switch {
						case mirroredDirs(info.dir, peer.dir) || shared[key] > 0 || headerSourceCount == 2:
							record(id, other, 85, "forms a header/source pair with")
						default:
							record(id, other, weakAffinity, "may form a header/source pair with")
						}
					} else if declPair && len(stemMatches) == 2 {
						record(id, other, 85, "forms a declaration/source pair with")
					}
				}
			}
		}

		if f.Binary || f.Status == diff.StatusDeleted || info.rawBytes > maxEvidenceFileBytes || info.rawBytes > remaining {
			continue
		}
		remaining -= info.rawBytes
		cpp := info.header || info.cSource
		jsts := isJSTSExt(info.ext)
		py := info.ext == ".py" || info.ext == ".pyi"

		for _, h := range f.Hunks {
			for _, line := range h.Lines {
				if line.Kind == diff.LineRemoved || len(line.Text) > 4096 {
					continue
				}
				code := strings.TrimSpace(line.Text)
				if code == "" {
					continue
				}
				include := cpp && quotedInclude.MatchString(code)
				if strings.HasPrefix(code, "//") || (!include && strings.HasPrefix(code, "# ")) || strings.HasPrefix(code, "*") {
					continue
				}
				if include {
					if m := quotedFile.FindStringSubmatchIndex(code); m != nil && m[0] == strings.IndexByte(code, '"') && code[m[0]] == code[m[1]-1] {
						if other, score := resolveInclude(id, code[m[2]:m[3]]); other >= 0 && other != id {
							record(id, other, score, "includes")
						}
					}
					continue
				}
				if py {
					if m := pyRelImport.FindStringSubmatch(code); m != nil {
						if other := resolvePyRelative(id, m[1]); other >= 0 && other != id {
							record(id, other, 90, "imports")
						}
					}
				}
				if jsts {
					for _, match := range quotedRelModule.FindAllStringSubmatchIndex(code, 8) {
						if code[match[0]] != code[match[1]-1] {
							continue
						}
						if !moduleReference(info.ext, code[:match[0]], code[match[1]:]) {
							continue
						}
						if other := resolveRelativeModule(id, code[match[2]:match[3]]); other >= 0 && other != id {
							record(id, other, 90, "imports")
						}
					}
				}
				if line.Kind != diff.LineAdded {
					continue
				}
				for _, match := range quotedFile.FindAllStringSubmatchIndex(code, 8) {
					if code[match[0]] != code[match[1]-1] {
						continue
					}
					target := code[match[2]:match[3]]
					if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
						local := path.Clean(path.Join(info.dir, target))
						if other, ok := paths[local]; ok && other >= 0 && other != id {
							record(id, other, weakAffinity, "mentions a file matching")
						}
						continue
					}
					lookup := paths
					if !strings.Contains(target, "/") {
						lookup = basenames
					}
					if other, ok := lookup[target]; ok && other >= 0 && other != id {
						record(id, other, weakAffinity, "mentions a file matching")
					}
				}
			}
		}
	}

	edges := make([]affinityEdge, 0, len(links))
	for _, edge := range links {
		edges = append(edges, edge)
	}
	distance := func(edge affinityEdge) int {
		if profiles[edge.left].dir == profiles[edge.right].dir {
			return 0
		}
		return 1
	}
	slices.SortFunc(edges, func(left, right affinityEdge) int {
		return cmp.Or(
			right.score-left.score,
			distance(left)-distance(right),
			shared[right.filePair]-shared[left.filePair],
			left.left-right.left,
			left.right-right.right,
		)
	})
	return edges
}
