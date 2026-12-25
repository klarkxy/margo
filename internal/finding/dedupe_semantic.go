package finding

import (
	"math"
	"regexp"
	"strings"
	"unicode"
)

const (
	semanticLineProximityWindow  = 25
	semanticCloseProximityWindow = 15
	semanticTitleProximityWindow = 20
)

var (
	backtickCodeRe   = regexp.MustCompile("`([^`\r\n]{2,80})`")
	qualifiedIdentRe = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)+\b`)
	snakeIdentRe     = regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9]*_[a-zA-Z0-9_]+\b`)
	camelIdentRe     = regexp.MustCompile(`\b(?:[a-z]+[A-Z][A-Za-z0-9]*|[A-Z][a-z0-9]+[A-Z][A-Za-z0-9]*)\b`)
	asciiWordRe      = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]{2,}`)
)

var genericSymbolStopwords = map[string]bool{
	"nil": true, "null": true, "none": true, "true": true, "false": true,
	"err": true, "error": true, "errors": true, "ctx": true, "context": true,
	"func": true, "function": true, "method": true, "return": true, "returns": true,
	"var": true, "const": true, "type": true, "struct": true, "interface": true,
	"string": true, "strings": true, "int": true, "int64": true, "uint": true,
	"bool": true, "byte": true, "bytes": true, "rune": true, "any": true,
	"map": true, "slice": true, "list": true, "array": true, "chan": true,
	"len": true, "cap": true, "make": true, "new": true, "append": true, "delete": true,
	"self": true, "this": true, "void": true, "char": true, "float": true,
	"val": true, "value": true, "values": true, "data": true, "item": true, "items": true,
	"key": true, "keys": true, "name": true, "path": true, "file": true, "line": true,
	"code": true, "bug": true, "fix": true, "test": true, "tests": true,
	"size": true, "count": true, "index": true, "result": true, "results": true,
	"input": true, "output": true, "config": true, "options": true, "opts": true,
	"arg": true, "args": true, "param": true, "params": true,
	"req": true, "res": true, "resp": true, "body": true, "status": true,
	"start": true, "end": true, "next": true, "prev": true, "first": true, "last": true,
}

var proseStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true, "that": true,
	"this": true, "from": true, "into": true, "does": true, "not": true, "can": true,
	"will": true, "should": true, "may": true, "might": true, "are": true, "was": true,
	"were": true, "has": true, "have": true, "had": true, "been": true, "being": true,
	"only": true, "also": true, "still": true, "even": true, "before": true, "after": true,
	"during": true, "under": true, "over": true, "while": true, "where": true, "which": true,
	"than": true, "then": true, "their": true, "there": true, "these": true, "those": true,
	"about": true, "could": true, "would": true, "never": true, "always": true,
	"without": true, "instead": true, "because": true, "between": true, "through": true,
	"using": true, "used": true, "uses": true, "use": true,
	"bug": true, "issue": true, "problem": true, "defect": true, "failure": true,
	"finding": true, "findings": true, "error": true, "errors": true, "err": true,
	"nil": true, "null": true, "none": true, "true": true, "false": true,
	"missing": true, "invalid": true, "empty": true, "fail": true, "fails": true, "failed": true,
	"wrong": true, "incorrect": true, "broken": true, "unexpected": true,
	"behavior": true, "behaviour": true, "silently": true, "ignored": true,
	"handle": true, "handles": true, "handled": true, "handling": true, "handler": true,
	"request": true, "response": true, "client": true, "server": true, "state": true,
	"field": true, "fields": true, "struct": true, "slice": true, "string": true,
	"bool": true, "default": true, "config": true, "option": true, "options": true,
	"param": true, "params": true, "parameter": true, "parameters": true, "argument": true, "arguments": true,
	"input": true, "output": true, "data": true, "key": true, "keys": true,
	"item": true, "items": true, "path": true, "name": true, "type": true,
	"status": true, "body": true, "header": true, "context": true, "ctx": true,
	"map": true, "list": true, "array": true, "size": true, "count": true, "index": true,
	"start": true, "end": true, "next": true, "prev": true, "first": true, "last": true,
	"code": true, "line": true, "lines": true, "file": true, "files": true,
	"function": true, "method": true, "value": true, "values": true,
	"return": true, "returns": true, "returned": true, "returning": true,
	"call": true, "calls": true, "called": true, "calling": true,
	"cause": true, "causes": true, "caused": true, "causing": true,
	"lead": true, "leads": true, "leading": true, "result": true, "results": true,
	"check": true, "checks": true, "checked": true, "checking": true,
	"change": true, "changed": true, "changes": true, "new": true, "old": true,
}

var rootCauseBuckets = []struct {
	name    string
	phrases []string
}{
	{
		name: "nil_deref",
		phrases: []string{
			"nil pointer", "null pointer", "nil dereference", "null dereference",
			"dereference", "dereferenced", "panic on nil", "without nil", "missing nil",
			"nil check", "null check", "empty pointer", "空指针", "未判空", "空引用", "ヌルポインタ",
		},
	},
	{
		name: "bounds_index",
		phrases: []string{
			"out of bounds", "out-of-bounds", "off-by-one", "off by one",
			"index out of range", "slice bounds", "bounds check", "underflow",
			"越界", "索引越界", "数组越界", "边界偏移", "範囲外",
		},
	},
	{
		name: "concurrency_race",
		phrases: []string{
			"data race", "race condition", "concurrent map", "concurrent write",
			"concurrent read", "concurrent access", "unsynchronized", "without lock",
			"without mutex", "without holding", "thread safety", "thread-safe", "non-atomic",
			"数据竞争", "竞态条件", "竞态", "并发读写", "并发写入", "未加锁", "线程安全", "データ競合",
		},
	},
	{
		name: "deadlock_lock",
		phrases: []string{
			"deadlock", "livelock", "lock ordering", "lock order",
			"not unlocked", "never unlocked", "double lock", "mutex leak",
			"死锁", "活锁", "锁顺序", "锁未释放", "重复加锁", "デッドロック",
		},
	},
	{
		name: "resource_leak",
		phrases: []string{
			"memory leak", "resource leak", "fd leak", "file descriptor leak",
			"goroutine leak", "connection leak", "handle leak", "timer leak",
			"leaks file", "leaks connection", "leaks goroutine", "not closed", "never closed",
			"内存泄漏", "资源泄漏", "句柄泄漏", "协程泄漏", "连接泄漏", "未关闭", "メモリリーク", "リソースリーク",
		},
	},
	{
		name: "error_swallow",
		phrases: []string{
			"ignored error", "ignores error", "swallowed error", "swallows error",
			"unchecked error", "drops error", "silently drops", "silent failure",
			"error is ignored", "error is dropped", "忽略错误", "吞掉错误", "未检查错误", "静默失败",
		},
	},
	{
		name: "auth_security",
		phrases: []string{
			"missing auth", "bypass auth", "auth bypass", "authorization",
			"unauthenticated", "privilege escalation", "path traversal", "sql injection",
			"command injection", "xss", "csrf", "ssrf", "secret leak", "token leak",
			"鉴权", "权限绕过", "越权", "路径遍历", "注入", "密钥泄漏",
		},
	},
	{
		name: "cancellation_timeout",
		phrases: []string{
			"context cancel", "cancellation", "canceled context", "cancelled context",
			"after cancel", "deadline exceeded", "ignores timeout", "no timeout",
			"取消检查", "取消后", "上下文取消", "超时",
		},
	},
	{
		name: "truncation_encoding",
		phrases: []string{
			"utf-8", "utf8", "multi-byte", "multibyte", "rune boundary",
			"truncat", "double escap", "unescaped", "encoding",
			"截断", "多字节", "字符边界", "转义", "编码",
		},
	},
	{
		name: "stale_cache_order",
		phrases: []string{
			"stale cache", "cache invalidat", "out-of-order", "out of order",
			"stale state", "stale read", "缓存过期", "缓存失效", "乱序", "脏数据",
		},
	},
	{
		name: "compat_schema",
		phrases: []string{
			"backward compat", "backwards compat", "compatibility break",
			"wire format", "schema mismatch", "serialization", "deserialization",
			"向后兼容", "兼容性破坏", "序列化", "反序列化", "协议兼容",
		},
	},
	{
		name: "unused_shadow",
		phrases: []string{
			"unused parameter", "unused param", "ignored parameter", "shadowed",
			"未使用参数", "忽略参数", "变量遮蔽", "参数遮蔽",
		},
	},
	{
		name: "overflow_arithmetic",
		phrases: []string{
			"integer overflow", "int overflow", "arithmetic overflow", "divide by zero",
			"division by zero", "整数溢出", "除零", "除以零",
		},
	},
	{
		name: "double_free_uaf",
		phrases: []string{
			"use-after-free", "use after free", "double-free", "double free",
			"dangling pointer", "释放后使用", "重复释放", "双重释放", "悬空指针",
		},
	},
	{
		name: "retry_loop",
		phrases: []string{
			"infinite loop", "infinite retry", "retry storm", "endless loop",
			"unbounded retry", "retries forever", "retry forever", "never exits",
			"never terminates", "死循环", "无限循环", "无限重试",
		},
	},
}

func lineDistance(aStart, aEnd, bStart, bEnd int) int {
	if aStart < 1 || bStart < 1 {
		return math.MaxInt
	}
	if aEnd < aStart {
		aEnd = aStart
	}
	if bEnd < bStart {
		bEnd = bStart
	}
	if overlaps(aStart, aEnd, bStart, bEnd) {
		return 0
	}
	if aEnd < bStart {
		return bStart - aEnd
	}
	return aStart - bEnd
}

func normalizeSymbolCandidate(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`'\"()[]{}*&,;:")
	if idx := strings.IndexByte(s, '('); idx > 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n/") {
		return ""
	}
	lower := strings.ToLower(s)
	if len(lower) < 3 || genericSymbolStopwords[lower] {
		return ""
	}
	// Require at least one letter so pure numbers/punctuation are ignored.
	hasLetter := false
	for _, r := range lower {
		if unicode.IsLetter(r) {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return ""
	}
	return lower
}

func addExtractedSymbols(dst map[string]bool, text string) {
	if text == "" {
		return
	}
	addSym := func(raw string, allowShort bool) {
		norm := normalizeSymbolCandidate(raw)
		if norm == "" {
			return
		}
		if !allowShort && len(norm) < 4 {
			return
		}
		dst[norm] = true
		if strings.Contains(norm, ".") {
			parts := strings.Split(norm, ".")
			leaf := parts[len(parts)-1]
			if len(leaf) >= 4 && !genericSymbolStopwords[leaf] {
				dst[leaf] = true
			}
		}
	}

	for _, m := range backtickCodeRe.FindAllStringSubmatch(text, -1) {
		if len(m) == 2 {
			// Skip file-like paths in backticks when extracting symbol names.
			token := strings.TrimSpace(m[1])
			if strings.Contains(token, "/") || strings.Contains(token, "\\") {
				continue
			}
			addSym(token, true)
		}
	}
	for _, m := range qualifiedIdentRe.FindAllString(text, -1) {
		// Skip common file extensions (e.g. foo.go, bar.json) as symbols.
		if isLikelyFileName(m) {
			continue
		}
		addSym(m, true)
	}
	for _, m := range snakeIdentRe.FindAllString(text, -1) {
		addSym(m, true)
	}
	for _, m := range camelIdentRe.FindAllString(text, -1) {
		addSym(m, true)
	}
}

func isLikelyFileName(token string) bool {
	lower := strings.ToLower(token)
	for _, ext := range []string{".go", ".py", ".js", ".ts", ".tsx", ".jsx", ".rs", ".java", ".rb", ".c", ".h", ".cc", ".cpp", ".json", ".yaml", ".yml", ".toml", ".md", ".txt", ".sql", ".sh", ".bin", ".mod", ".sum"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func extractFindingSymbols(f Finding) map[string]bool {
	syms := map[string]bool{}
	addExtractedSymbols(syms, f.Title)
	addExtractedSymbols(syms, f.Scenario)
	addExtractedSymbols(syms, f.ExistingCode)
	addExtractedSymbols(syms, f.Fix)
	// Include notes only from evidence anchored on this finding's own region so
	// citing a shared distant entrypoint never conflates distinct bugs.
	for _, ref := range f.Evidence {
		if ref.Path == f.Path && overlaps(ref.StartLine, max(ref.StartLine, ref.EndLine), f.StartLine, max(f.StartLine, f.EndLine)) {
			addExtractedSymbols(syms, ref.Note)
		}
	}
	return syms
}

func extractRootCauses(f Finding) map[string]bool {
	haystack := strings.ToLower(f.Title + "\n" + f.Scenario)
	causes := map[string]bool{}
	for _, bucket := range rootCauseBuckets {
		for _, phrase := range bucket.phrases {
			if strings.Contains(haystack, phrase) {
				causes[bucket.name] = true
				break
			}
		}
	}
	return causes
}

func isCJK(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func extractContentTerms(text string) map[string]bool {
	terms := map[string]bool{}
	if text == "" {
		return terms
	}
	for _, w := range asciiWordRe.FindAllString(strings.ToLower(text), -1) {
		if len(w) < 3 || proseStopwords[w] || isLikelyFileName(w) {
			continue
		}
		terms[w] = true
	}
	var cjkRun []rune
	flushCJK := func() {
		if len(cjkRun) >= 2 {
			for i := 0; i < len(cjkRun)-1; i++ {
				terms[string(cjkRun[i:i+2])] = true
			}
		}
		cjkRun = cjkRun[:0]
	}
	for _, r := range text {
		if isCJK(r) {
			cjkRun = append(cjkRun, r)
		} else {
			flushCJK()
		}
	}
	flushCJK()
	return terms
}

func setIntersectionCount(a, b map[string]bool) int {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	n := 0
	for k := range a {
		if b[k] {
			n++
		}
	}
	return n
}

func setJaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := setIntersectionCount(a, b)
	if inter == 0 {
		return 0
	}
	union := len(a) + len(b) - inter
	return float64(inter) / float64(union)
}

func setOverlapCoeff(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := setIntersectionCount(a, b)
	if inter == 0 {
		return 0
	}
	smaller := min(len(a), len(b))
	return float64(inter) / float64(smaller)
}

func hasEvidenceOverlappingAnchor(refs []Ref, target Finding) bool {
	if target.Path == "" || target.StartLine < 1 {
		return false
	}
	tEnd := max(target.StartLine, target.EndLine)
	for _, ref := range refs {
		rp, rs, re := normalizedRefRange(ref)
		if rp == target.Path && rs >= 1 && overlaps(rs, re, target.StartLine, tEnd) {
			return true
		}
	}
	return false
}

func subtractSet(base, exclude map[string]bool) map[string]bool {
	if len(base) == 0 {
		return nil
	}
	if len(exclude) == 0 {
		return base
	}
	out := make(map[string]bool, len(base))
	for k := range base {
		if !exclude[k] {
			out[k] = true
		}
	}
	return out
}

func unionSet(a, b map[string]bool) map[string]bool {
	out := make(map[string]bool, len(a)+len(b))
	for k := range a {
		out[k] = true
	}
	for k := range b {
		out[k] = true
	}
	return out
}

// sameSemanticCause deterministically detects cross-direction duplicate findings
// targeting the same file within a small line proximity window that share
// normalized symbol/identifier or root-cause overlap.
func sameSemanticCause(a, b Finding) bool {
	if a.Path == "" || a.Path != b.Path || a.Kind != b.Kind {
		return false
	}
	// If both findings carry an explicit direction group and come from the same
	// direction, do not collapse non-overlapping findings the reviewer separated.
	if a.sourceGroup > 0 && b.sourceGroup > 0 && a.sourceGroup == b.sourceGroup {
		return false
	}
	dist := lineDistance(a.StartLine, a.EndLine, b.StartLine, b.EndLine)
	if dist > semanticLineProximityWindow {
		return false
	}

	symsA := extractFindingSymbols(a)
	symsB := extractFindingSymbols(b)
	sharedSyms := setIntersectionCount(symsA, symsB)

	causesA := extractRootCauses(a)
	causesB := extractRootCauses(b)
	sharedCauses := setIntersectionCount(causesA, causesB)

	// If both findings map to explicit, disjoint root-cause buckets, they
	// describe distinct failure mechanisms and must not be semantically merged.
	if len(causesA) > 0 && len(causesB) > 0 && sharedCauses == 0 {
		return false
	}

	// Exclude code symbols from prose content terms so sharing a function/type
	// name does not inflate term similarity by itself.
	allSyms := unionSet(symsA, symsB)
	termsA := subtractSet(extractContentTerms(a.Title+"\n"+a.Scenario), allSyms)
	termsB := subtractSet(extractContentTerms(b.Title+"\n"+b.Scenario), allSyms)
	termJaccard := setJaccard(termsA, termsB)
	termOverlap := setOverlapCoeff(termsA, termsB)

	titleTermsA := subtractSet(extractContentTerms(a.Title), allSyms)
	titleTermsB := subtractSet(extractContentTerms(b.Title), allSyms)
	titleJaccard := setJaccard(titleTermsA, titleTermsB)

	// Rule 1: Shared code symbol + matching root-cause bucket or strong non-symbol phrasing overlap.
	if sharedSyms >= 1 && (sharedCauses >= 1 || (len(termsA) >= 2 && len(termsB) >= 2 && termJaccard >= 0.35)) {
		return true
	}
	// Rule 2: Multiple shared specific symbols in close proximity with corroborating root cause or phrasing.
	if sharedSyms >= 2 && dist <= semanticCloseProximityWindow && (sharedCauses >= 1 || (len(termsA) >= 2 && len(termsB) >= 2 && termJaccard >= 0.35)) {
		return true
	}
	// Rule 3: Matching root-cause bucket + strong non-symbol phrasing overlap in close proximity.
	if dist <= semanticCloseProximityWindow && sharedCauses >= 1 && ((len(titleTermsA) >= 2 && len(titleTermsB) >= 2 && titleJaccard >= 0.40) || (len(termsA) >= 3 && len(termsB) >= 3 && termJaccard >= 0.40)) {
		return true
	}
	// Rule 4: Very high non-symbol title similarity within proximity (e.g., near-identical wording).
	if dist <= semanticTitleProximityWindow && len(titleTermsA) >= 3 && len(titleTermsB) >= 3 && titleJaccard >= 0.60 {
		return true
	}
	// Rule 5: Mutual anchor cross-reference in evidence within proximity with corroborating signal.
	if hasEvidenceOverlappingAnchor(a.Evidence, b) && hasEvidenceOverlappingAnchor(b.Evidence, a) {
		if sharedCauses >= 1 || (sharedSyms >= 1 && termOverlap >= 0.25) || termJaccard >= 0.30 {
			return true
		}
	}
	return false
}
