package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type reportLabels struct {
	reproduction          string
	example               string
	fix                   string
	evidence              string
	directionAssessment   string
	nonInline             string
	findingDetails        string
	notReviewed           string
	incompleteDirections  string
	coverage              string
	unreviewedFiles       string
	runFailure            string
	coverageFilesFormat   string
	coverageReusedFormat  string
	coverageSkippedFormat string
	coverageDirsFormat    string
	warnings              string
	recheckBlockers       string
	recheckOpen           string
	recheckUnclear        string
	originalComment       string
	resolved              string
	rebutted              string
	findingSingular       string
	findingPlural         string
	inlineCount           string
	resolvedCount         string
	incrementalSince      string
	detailOpen            string
	detailClose           string
	detailSep             string
	disclaimer            string
}

func labelsFor(language string) reportLabels {
	switch language {
	case "zh":
		return reportLabels{
			example:               "示例",
			reproduction:          "复现方式",
			fix:                   "修复方向",
			evidence:              "证据",
			directionAssessment:   "方向评估",
			nonInline:             "审查意见",
			findingDetails:        "意见详情（%d）",
			notReviewed:           "未审查的文件",
			incompleteDirections:  "未完整审查的方向",
			coverage:              "审查覆盖率",
			unreviewedFiles:       "未完整审查的文件",
			runFailure:            "运行失败原因",
			coverageFilesFormat:   "%d/%d 个文件",
			coverageReusedFormat:  "%d 个复用",
			coverageSkippedFormat: "%d 个跳过",
			coverageDirsFormat:    "%d/%d 个方向",
			warnings:              "警告",
			recheckBlockers:       "仍未解决 / 待确认",
			recheckOpen:           "未解决",
			recheckUnclear:        "待确认",
			originalComment:       "原评论",
			resolved:              "已解决",
			rebutted:              "已核实的反驳",
			findingSingular:       "%d 条意见",
			findingPlural:         "%d 条意见",
			inlineCount:           "%d 条行内",
			resolvedCount:         "%d 条已解决",
			incrementalSince:      "增量复核自 `%s`",
			detailOpen:            "（",
			detailClose:           "）",
			detailSep:             "；",
			disclaimer:            "这是 AI 生成的审查，可能存在错误，仅供参考。",
		}
	case "ja":
		return reportLabels{
			example:               "例",
			reproduction:          "再現手順",
			fix:                   "修正方針",
			evidence:              "根拠",
			directionAssessment:   "方向評価",
			nonInline:             "レビュー指摘",
			findingDetails:        "指摘の詳細（%d）",
			notReviewed:           "未レビューのファイル",
			incompleteDirections:  "未完了のレビュー方向",
			coverage:              "レビューカバレッジ",
			unreviewedFiles:       "未完了のファイル",
			runFailure:            "実行失敗の原因",
			coverageFilesFormat:   "%d/%d ファイル",
			coverageReusedFormat:  "%d 件再利用",
			coverageSkippedFormat: "%d 件スキップ",
			coverageDirsFormat:    "%d/%d 方向",
			warnings:              "警告",
			recheckBlockers:       "未解決 / 要確認",
			recheckOpen:           "未解決",
			recheckUnclear:        "要確認",
			originalComment:       "元のコメント",
			resolved:              "解決済み",
			rebutted:              "検証済みの反論",
			findingSingular:       "%d 件の指摘",
			findingPlural:         "%d 件の指摘",
			inlineCount:           "インライン %d 件",
			resolvedCount:         "%d 件解決済み",
			incrementalSince:      "`%s` からの差分",
			detailOpen:            "（",
			detailClose:           "）",
			detailSep:             "；",
			disclaimer:            "これは AI によるレビューです。誤りを含む可能性があるため、参考としてご利用ください。",
		}
	default:
		return reportLabels{
			example:               "Example",
			reproduction:          "Reproduction",
			fix:                   "Fix",
			evidence:              "Evidence",
			directionAssessment:   "Direction assessment",
			nonInline:             "Review findings",
			findingDetails:        "Finding details (%d)",
			notReviewed:           "Files not reviewed",
			incompleteDirections:  "Incomplete directions",
			coverage:              "Coverage",
			unreviewedFiles:       "Unreviewed files",
			runFailure:            "Run failure",
			coverageFilesFormat:   "%d/%d files",
			coverageReusedFormat:  "%d reused",
			coverageSkippedFormat: "%d skipped",
			coverageDirsFormat:    "%d/%d directions",
			warnings:              "Warnings",
			recheckBlockers:       "Open / unclear rechecks",
			recheckOpen:           "Open",
			recheckUnclear:        "Unclear",
			originalComment:       "Original comment",
			resolved:              "Resolved",
			rebutted:              "Verified rebuttals",
			findingSingular:       "%d finding",
			findingPlural:         "%d findings",
			inlineCount:           "%d inline",
			resolvedCount:         "%d resolved",
			incrementalSince:      "incremental since `%s`",
			detailOpen:            " (",
			detailClose:           ")",
			detailSep:             "; ",
			disclaimer:            "This review was generated by AI and may contain mistakes. Use it for reference only.",
		}
	}
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

const margoRepoURL = "https://github.com/klarkxy/margo"

const (
	VerdictApproved         = "approved"
	VerdictChangesRequested = "changes-requested"
	VerdictNeedsDecision    = "needs-decision"
)

func verdictRank(v string) int {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case VerdictChangesRequested:
		return 3
	case VerdictNeedsDecision:
		return 2
	case VerdictApproved:
		return 1
	default:
		return 0
	}
}

func stricterVerdict(a, b string) string {
	if verdictRank(b) > verdictRank(a) {
		return strings.ToLower(strings.TrimSpace(b))
	}
	return a
}

const sensitivePathExclusion diff.ExclusionReason = "sensitive path"

func hasSensitiveExclusion(excluded []store.DraftExcluded) bool {
	for _, item := range excluded {
		if item.Reason == sensitivePathExclusion {
			return true
		}
	}
	return false
}

func recheckBlocksApproval(r finding.Recheck) bool {
	if r.Status != finding.RecheckOpen && r.Status != finding.RecheckUnclear {
		return false
	}
	if r.Severity.Rank() >= finding.SeverityError.Rank() {
		return true
	}
	return r.Severity.Rank() >= finding.SeverityWarning.Rank() && r.Kind != finding.KindInvestigate
}

// PostableFindingBlocksApproval reports whether a postable finding has a
// severity high enough (warning or above) to prevent an approved verdict.
func PostableFindingBlocksApproval(f finding.Finding) bool {
	return (f.Kind == finding.KindBug || f.Kind == finding.KindSecurity) &&
		f.Severity.Rank() >= finding.SeverityWarning.Rank()
}

func Verdict(d store.Draft, drop map[string]bool) string {
	incomplete := d.Coverage.IsIncomplete() || d.IsIncomplete()
	if d.Posted != nil && d.Posted.Verdict != "" {
		// Previewing an unconfirmed intent uses a synthetic record. A
		// submitted review's historical verdict belongs to its receipt.
		if incomplete && d.Posted.ReviewID == 0 && d.Status != store.DraftPosted {
			return stricterVerdict(VerdictNeedsDecision, d.Posted.Verdict)
		}
		return d.Posted.Verdict
	}
	verdict := VerdictApproved
	needsDecision := incomplete
	for _, f := range d.Findings {
		if drop[f.ID] {
			continue
		}
		if f.Kind == finding.KindBug || f.Kind == finding.KindSecurity {
			if f.Severity.Rank() >= finding.SeverityError.Rank() {
				return VerdictChangesRequested
			}
			if PostableFindingBlocksApproval(f) {
				needsDecision = true
			}
			continue
		}
		if f.Severity.Rank() >= finding.SeverityError.Rank() {
			needsDecision = true
		}
	}
	for _, recheck := range d.Rechecks {
		if !recheckBlocksApproval(recheck) {
			continue
		}
		if recheck.Status == finding.RecheckOpen &&
			recheck.Severity.Rank() >= finding.SeverityError.Rank() &&
			recheck.Kind != finding.KindInvestigate {
			return VerdictChangesRequested
		}
		needsDecision = true
	}
	if !needsDecision {
		for _, item := range d.Excluded {
			if item.Reason.BlocksApproval() {
				needsDecision = true
				break
			}
		}
	}
	if !needsDecision && d.Assessment == nil && len(d.Findings) == 0 && len(d.Rechecks) == 0 && hasSensitiveExclusion(d.Excluded) {
		needsDecision = true
	}
	if needsDecision {
		verdict = VerdictNeedsDecision
	}
	if d.Assessment != nil {
		verdict = stricterVerdict(verdict, d.Assessment.Verdict)
	}
	return verdict
}

func SanitizeAssessmentSummary(raw string) string {
	return sanitizeAssessmentText(raw, true, true)
}

func SanitizeAssessmentDirection(raw string) string {
	return sanitizeAssessmentText(raw, true, true)
}

func SanitizeAssessmentSummaryText(raw string) string {
	return sanitizeAssessmentText(raw, false, false)
}

func SanitizeAssessmentDirectionText(raw string) string {
	return sanitizeAssessmentText(raw, true, false)
}

func sanitizeAssessmentText(raw string, allowBullets, escapeHTML bool) string {
	raw = strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if allowBullets && len(cleaned) > 0 && cleaned[len(cleaned)-1] != "" {
				cleaned = append(cleaned, "")
			}
			continue
		}
		bullet := ""
		stripLineStructure := func(in string) (string, bool) {
			in = strings.TrimSpace(in)
			if bullet == "" && strings.HasPrefix(in, ">") {
				unquoted := in
				for strings.HasPrefix(unquoted, ">") {
					unquoted = strings.TrimSpace(unquoted[1:])
				}
				lowerUnquoted := strings.ToLower(unquoted)
				_, unquotedHeading := stripATXHeading(unquoted)
				if unquoted == "" || unquotedHeading ||
					isHorizontalRuleLine(unquoted, escapeHTML) ||
					isFenceDelimiterLine(unquoted) ||
					isRefLinkDefinitionLine(unquoted) ||
					strings.HasPrefix(lowerUnquoted, "review:") ||
					strings.HasPrefix(lowerUnquoted, "reviewer:") {
					in = unquoted
				}
			}
			if in == "" || isHorizontalRuleLine(in, escapeHTML) || isFenceDelimiterLine(in) || isRefLinkDefinitionLine(in) {
				return "", false
			}
			if stripped, isHeading := stripATXHeading(in); isHeading {
				if isRedundantAssessmentHeading(stripped) {
					return "", false
				}
				in = stripped
			}
			if strings.HasPrefix(in, "- ") || strings.HasPrefix(in, "* ") {
				in = strings.TrimSpace(in[2:])
				if allowBullets {
					bullet = "- "
				}
			}
			if in == "" || isHorizontalRuleLine(in, escapeHTML) || isFenceDelimiterLine(in) || isRefLinkDefinitionLine(in) {
				return "", false
			}
			return in, true
		}
		var keep bool
		line, keep = stripLineStructure(line)
		if !keep {
			continue
		}
		line = strings.TrimSpace(sanitizeInlineAssessmentSegment(line, escapeHTML))
		line, keep = stripLineStructure(line)
		if !keep {
			continue
		}
		lower := strings.ToLower(line)
		if bullet == "" && (strings.HasPrefix(lower, "review:") || strings.HasPrefix(lower, "reviewer:")) {
			line = "Note: " + line
		}
		cleaned = append(cleaned, bullet+line)
	}
	for len(cleaned) > 0 && cleaned[len(cleaned)-1] == "" {
		cleaned = cleaned[:len(cleaned)-1]
	}
	if len(cleaned) == 0 {
		return ""
	}
	if !allowBullets {
		return strings.Join(cleaned, " ")
	}
	return strings.Join(cleaned, "\n")
}

func isHorizontalRuleLine(line string, markdownMode bool) bool {
	var marker rune
	count := 0
	for _, r := range line {
		if r == ' ' || r == '\t' {
			continue
		}
		if r != '-' && r != '=' && r != '*' && r != '_' {
			return false
		}
		if marker == 0 {
			marker = r
		} else if r != marker {
			return false
		}
		count++
	}
	if markdownMode && (marker == '-' || marker == '=') {
		return count >= 1
	}
	return count >= 3
}

func isFenceDelimiterLine(line string) bool {
	return strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~")
}

func isRefLinkDefinitionLine(line string) bool {
	if !strings.HasPrefix(line, "[") {
		return false
	}
	idx := strings.Index(line, "]:")
	if idx <= 1 {
		return false
	}
	label := line[1:idx]
	if strings.ContainsAny(label, "[]") {
		return false
	}
	dest := strings.TrimSpace(line[idx+2:])
	if dest == "" {
		return false
	}
	if strings.HasPrefix(dest, "<") || strings.HasPrefix(dest, "/") || strings.HasPrefix(dest, "#") {
		return true
	}
	for _, prefix := range assessmentURLPrefixes {
		if indexFoldASCII(dest, prefix, 0) == 0 && isURLPrefixMatch(dest, prefix, 0) {
			return true
		}
	}
	if indexFoldASCII(dest, "www.", 0) == 0 && isURLPrefixMatch(dest, "www.", 0) {
		return true
	}
	return false
}

func stripATXHeading(line string) (string, bool) {
	i := 0
	for i < len(line) && i < 6 && line[i] == '#' {
		i++
	}
	if i == 0 || i >= len(line) || (line[i] != ' ' && line[i] != '\t') {
		return line, false
	}
	return strings.TrimSpace(line[i:]), true
}

func isRedundantAssessmentHeading(text string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.TrimRight(text, ":：")))
	switch norm {
	case "方向评估", "direction assessment", "方向評価", "审查摘要", "验证摘要", "verification summary", "summary":
		return true
	default:
		return false
	}
}

func findExactBacktickFence(s string, ticks int) int {
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		run := 0
		for i+run < len(s) && s[i+run] == '`' {
			run++
		}
		if run == ticks {
			return i
		}
		i += run
	}
	return -1
}

func maxBacktickRun(s string) int {
	maxRun, run := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			run++
			if run > maxRun {
				maxRun = run
			}
		} else {
			run = 0
		}
	}
	return maxRun
}

func writeSanitizedSegment(out *strings.Builder, seg string, lastWasBacktick *bool) {
	if seg == "" {
		return
	}
	if *lastWasBacktick && seg[0] == '`' {
		out.WriteByte(' ')
	}
	out.WriteString(seg)
	*lastWasBacktick = seg[len(seg)-1] == '`'
}

func sanitizeInlineAssessmentSegment(line string, escapeHTML bool) string {
	var out strings.Builder
	lastWasBacktick := false
	i := 0
	for i < len(line) {
		if line[i] == '`' {
			ticks := 0
			for i+ticks < len(line) && line[i+ticks] == '`' {
				ticks++
			}
			end := findExactBacktickFence(line[i+ticks:], ticks)
			if end >= 0 {
				code := line[i+ticks : i+ticks+end]
				code = stripURLSchemes(code)
				code = stripHTMLComments(code)
				if strings.TrimSpace(code) == "" {
					i += ticks + end + ticks
					continue
				}
				fenceLen := max(ticks, maxBacktickRun(code)+1)
				fence := strings.Repeat("`", fenceLen)
				if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
					code = " " + code + " "
				}
				writeSanitizedSegment(&out, fence+code+fence, &lastWasBacktick)
				i += ticks + end + ticks
				continue
			}
			// Drop unclosed backtick runs so they cannot pair across lines or open fenced code blocks.
			i += ticks
			continue
		}
		nextTick := strings.IndexByte(line[i:], '`')
		var plain string
		if nextTick < 0 {
			plain = line[i:]
			i = len(line)
		} else {
			plain = line[i : i+nextTick]
			i += nextTick
		}
		writeSanitizedSegment(&out, sanitizePlainAssessmentProse(plain, escapeHTML), &lastWasBacktick)
	}
	return out.String()
}

func stripHTMLComments(s string) string {
	for {
		start := strings.Index(s, "<!--")
		if start < 0 {
			return s
		}
		end := strings.Index(s[start+4:], "-->")
		if end < 0 {
			return s[:start] + s[start+4:]
		}
		s = joinStrippedURLParts(s[:start], s[start+4+end+3:])
	}
}

var (
	zhHandoffClauseRE = regexp.MustCompile(`[，,;；]?\s*(?:但|不过|另外|具体[^，,;；。！？\n]{0,16})?(?:仍?需(?:要)?(?:由)?|留待|交由|待)(?:后续|下游)(?:审查(?:员|阶段)?|方向审查|复核|检查)[^。！？\n]*`)
	enHandoffClauseRE = regexp.MustCompile(`(?i)(?:[,;]\s*|\s+)?(?:(?:this|these|it|edge cases|details|behavior|behaviour)\s+)?(?:(?:still\s+)?(?:needs?\s+to\s+be|should\s+be|must\s+be|will\s+be|remains?\s+to\s+be)\s+(?:verified|checked|confirmed|audited|reviewed)\s+by\s+(?:downstream|subsequent|later|follow-up)\s+(?:reviewers?|review\s+stages?)|(?:leave|left|deferred|handed\s+off)\s+(?:to|for)\s+(?:downstream|subsequent|later|follow-up)\s+(?:reviewers?|review\s+stages?))[^.!?\n]*`)
)

func endsWithSentencePunct(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	return strings.ContainsRune("。！？.!?", r)
}

func stripPipelineHandoffProse(s string) string {
	strip := func(in string, re *regexp.Regexp) string {
		for {
			loc := re.FindStringIndex(in)
			if loc == nil {
				return in
			}
			left := strings.TrimRight(in[:loc[0]], " \t")
			right := strings.TrimLeft(in[loc[1]:], " \t")
			if left == "" {
				in = strings.TrimLeft(right, "。！？.!?，,;； \t")
				continue
			}
			if endsWithSentencePunct(left) {
				right = strings.TrimLeft(right, "。！？.!?，,;； \t")
				if right == "" {
					in = left
					continue
				}
				lastLeft, _ := utf8.DecodeLastRuneInString(left)
				firstRight, _ := utf8.DecodeRuneInString(right)
				if strings.ContainsRune("。！？", lastLeft) && isCJKRune(firstRight) {
					in = left + right
				} else {
					in = left + " " + right
				}
				continue
			}
			if right == "" {
				in = strings.TrimRight(left, "，,;； \t")
				continue
			}
			in = joinStrippedURLParts(left, right)
		}
	}
	s = strip(s, zhHandoffClauseRE)
	s = strip(s, enHandoffClauseRE)
	return s
}

func sanitizePlainAssessmentProse(s string, escapeHTML bool) string {
	s = stripHTMLComments(s)
	s = stripMarkdownLinksAndImages(s)
	s = stripBareURLs(s)
	s = stripPipelineHandoffProse(s)
	if escapeHTML {
		s = strings.ReplaceAll(s, "<", "&lt;")
		s = strings.ReplaceAll(s, ">", "&gt;")
	}
	return s
}

func stripMarkdownLinksAndImages(s string) string {
	var out strings.Builder
	i := 0
	for i < len(s) {
		bang := false
		start := i
		if s[i] == '!' && i+1 < len(s) && s[i+1] == '[' {
			bang = true
			i++
		}
		if s[i] == '[' {
			bracketDepth := 1
			k := i + 1
			for k < len(s) && bracketDepth > 0 {
				switch s[k] {
				case '[':
					bracketDepth++
				case ']':
					bracketDepth--
				}
				k++
			}
			if bracketDepth == 0 {
				closeBracketIdx := k - 1
				label := s[i+1 : closeBracketIdx]
				afterBracket := k
				if afterBracket < len(s) && s[afterBracket] == '(' {
					depth := 1
					j := afterBracket + 1
					for j < len(s) && depth > 0 {
						switch s[j] {
						case '(':
							depth++
						case ')':
							depth--
						}
						j++
					}
					if depth == 0 {
						trimmedLabel := strings.TrimSpace(stripMarkdownLinksAndImages(label))
						if !bang || trimmedLabel != "" {
							out.WriteString(trimmedLabel)
						}
						i = j
						continue
					}
				}
			}
		}
		out.WriteByte(s[start])
		i = start + 1
	}
	return out.String()
}

var assessmentURLPrefixes = []string{
	"https://",
	"http://",
	"ftps://",
	"ftp://",
	"file://",
	"mailto:",
	"javascript:",
	"vbscript:",
	"data:",
}

func isCJKRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func isURLStartBoundaryRune(r rune) bool {
	if r == utf8.RuneError {
		return false
	}
	if r < utf8.RuneSelf {
		return strings.ContainsRune(" \t\n\r([<\"',;:", r)
	}
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || isCJKRune(r)
}

func isURLEndBoundaryRune(r rune) bool {
	if r == utf8.RuneError {
		return false
	}
	if r < utf8.RuneSelf {
		return strings.ContainsRune(" \t\n\r,;:)\"'>]", r)
	}
	return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || isCJKRune(r)
}

func toLowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

// indexFoldASCII finds lowercase ASCII prefix in s[from:] using s's exact byte
// offsets, avoiding Unicode case-folding byte-length drift.
func indexFoldASCII(s, prefix string, from int) int {
	n := len(prefix)
	if n == 0 || from < 0 || from+n > len(s) {
		return -1
	}
	for i := from; i+n <= len(s); i++ {
		match := true
		for j := 0; j < n; j++ {
			if toLowerASCII(s[i+j]) != prefix[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func isURLPrefixMatch(s, prefix string, idx int) bool {
	if idx > 0 {
		prev, _ := utf8.DecodeLastRuneInString(s[:idx])
		if !isURLStartBoundaryRune(prev) {
			return false
		}
	}
	// Schemes without "://" (e.g. data:, javascript:, mailto:, www.) must be
	// followed by a non-boundary URI payload so prose like "JavaScript: ..." stays intact.
	if !strings.HasSuffix(prefix, "://") {
		after := idx + len(prefix)
		if after >= len(s) {
			return false
		}
		next, _ := utf8.DecodeRuneInString(s[after:])
		if isURLEndBoundaryRune(next) {
			return false
		}
	}
	return true
}

func joinStrippedURLParts(left, right string) string {
	left = strings.TrimRight(left, " \t")
	right = strings.TrimLeft(right, " \t")
	if left == "" {
		return right
	}
	if right == "" {
		return left
	}
	lastLeft, _ := utf8.DecodeLastRuneInString(left)
	firstRight, _ := utf8.DecodeRuneInString(right)
	if strings.ContainsRune("([（【「『《“", lastLeft) || strings.ContainsRune(",.;:!?)]，。；：！？）】」』》、”", firstRight) {
		return left + right
	}
	return left + " " + right
}

func scanURLEnd(s string, start int) int {
	end := start
	for end < len(s) {
		r, width := utf8.DecodeRuneInString(s[end:])
		if isURLEndBoundaryRune(r) {
			break
		}
		end += width
	}
	return end
}

func stripBareURLs(s string) string {
	hadLeadingSpace := len(s) > 0 && (s[0] == ' ' || s[0] == '\t')
	hadTrailingSpace := len(s) > 0 && (s[len(s)-1] == ' ' || s[len(s)-1] == '\t')
	stripped := false

	for {
		changed := false
		for _, prefix := range assessmentURLPrefixes {
			searchFrom := 0
			for {
				idx := indexFoldASCII(s, prefix, searchFrom)
				if idx < 0 {
					break
				}
				if !isURLPrefixMatch(s, prefix, idx) {
					searchFrom = idx + len(prefix)
					continue
				}
				end := scanURLEnd(s, idx+len(prefix))
				s = joinStrippedURLParts(s[:idx], s[end:])
				stripped = true
				changed = true
				searchFrom = 0
			}
		}
		// Also strip bare www.<host> links at token boundaries.
		searchFrom := 0
		for {
			idx := indexFoldASCII(s, "www.", searchFrom)
			if idx < 0 {
				break
			}
			if !isURLPrefixMatch(s, "www.", idx) {
				searchFrom = idx + 4
				continue
			}
			end := scanURLEnd(s, idx+4)
			s = joinStrippedURLParts(s[:idx], s[end:])
			stripped = true
			changed = true
			searchFrom = 0
		}
		if !changed {
			break
		}
	}
	if !stripped {
		return s
	}
	if s == "" {
		if hadLeadingSpace || hadTrailingSpace {
			return " "
		}
		return ""
	}
	if hadLeadingSpace && s[0] != ' ' {
		s = " " + s
	}
	if hadTrailingSpace && s[len(s)-1] != ' ' {
		s += " "
	}
	return s
}

func stripURLSchemes(s string) string {
	for {
		changed := false
		for _, prefix := range assessmentURLPrefixes {
			searchFrom := 0
			for {
				idx := indexFoldASCII(s, prefix, searchFrom)
				if idx < 0 {
					break
				}
				if !isURLPrefixMatch(s, prefix, idx) {
					searchFrom = idx + len(prefix)
					continue
				}
				s = s[:idx] + s[idx+len(prefix):]
				changed = true
				searchFrom = 0
			}
		}
		if !changed {
			break
		}
	}
	return s
}

func sortedDraftFindingIndices(in []finding.Finding) []int {
	order := make([]int, len(in))
	for i := range in {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := in[order[i]], in[order[j]]
		if a.Severity.Rank() != b.Severity.Rank() {
			return a.Severity.Rank() > b.Severity.Rank()
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.StartLine < b.StartLine
	})
	return order
}

func findingMetadata(f finding.Finding) string {
	data, err := json.Marshal(struct {
		ID   string       `json:"id"`
		Kind finding.Kind `json:"kind"`
	}{ID: f.ID, Kind: f.Kind})
	if err != nil {
		return "{}"
	}
	return string(data)
}

func headMetadata(sha string) string {
	data, err := json.Marshal(struct {
		Head string `json:"head"`
	}{Head: sha})
	if err != nil {
		return "{}"
	}
	return string(data)
}

func severityLight(severity finding.Severity) string {
	switch severity.Canonical() {
	case finding.SeverityCritical:
		return "🔴"
	case finding.SeverityError:
		return "🟠"
	case finding.SeverityWarning:
		return "🟡"
	case finding.SeverityInfo:
		return "🔵"
	default:
		return ""
	}
}

func githubBlobBase(d store.Draft) string {
	if d.Owner == "" || d.Repo == "" || d.HeadSHA == "" {
		return ""
	}
	return "https://github.com/" + url.PathEscape(d.Owner) + "/" + url.PathEscape(d.Repo) + "/blob/" + url.PathEscape(d.HeadSHA) + "/"
}

func githubLocation(filePath string, start, end int) string {
	location := filePath
	if start > 0 {
		if filePath != "" {
			location += ":"
		} else {
			location = "L"
		}
		location += fmt.Sprint(start)
		if end > start {
			location += fmt.Sprintf("-%d", end)
		}
	}
	return location
}

func githubLocationLink(blobBase, filePath string, start, end int) string {
	if end < start {
		start, end = end, start
	}
	if start <= 0 && end > 0 {
		start = end
	}
	label := githubLocation(filePath, start, end)
	if label == "" {
		return label
	}
	fence := "`"
	for strings.Contains(label, fence) {
		fence += "`"
	}
	if len(fence) > 1 || (strings.HasPrefix(label, " ") && strings.HasSuffix(label, " ")) {
		label = " " + label + " "
	}
	label = fence + label + fence
	if blobBase == "" || filePath == "" {
		return label
	}
	cleanPath := path.Clean(strings.TrimLeft(strings.ReplaceAll(filePath, `\`, "/"), "/"))
	if cleanPath == "." || cleanPath == ".." || strings.HasPrefix(cleanPath, "../") || len(cleanPath) > 1 && cleanPath[1] == ':' {
		return label
	}
	segments := strings.Split(cleanPath, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	target := blobBase + strings.Join(segments, "/")
	if start > 0 {
		target += fmt.Sprintf("#L%d", start)
		if end > start {
			target += fmt.Sprintf("-L%d", end)
		}
	}
	return fmt.Sprintf("[%s](%s)", label, target)
}

func renderGitHubFinding(f finding.Finding, labels reportLabels, blobBase string) string {
	return renderFinding(f, labels, blobBase, !postableInline(f))
}

// renderFinding renders one finding. withLocation adds the file and line link
// that an inline comment gets for free from its position on the diff.
func renderFinding(f finding.Finding, labels reportLabels, blobBase string, withLocation bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- margo %s -->\n", findingMetadata(f))
	if light := severityLight(f.Severity); light != "" {
		fmt.Fprintf(&b, "%s [%s] **%s**", light, f.Severity.Canonical(), f.Title)
	} else {
		fmt.Fprintf(&b, "**%s**", f.Title)
	}
	if f.Kind == finding.KindSecurity {
		b.WriteString(" · security")
	}
	b.WriteString("\n\n")
	if withLocation && f.Path != "" {
		fmt.Fprintf(&b, "%s\n\n", githubLocationLink(blobBase, f.Path, f.StartLine, f.EndLine))
	}
	b.WriteString(strings.TrimSpace(f.Scenario))
	b.WriteByte('\n')
	// Historical drafts can contain a proposed fix. Only publish the
	// observation, reproduction and supporting evidence.
	if example := strings.TrimSpace(f.Example); example != "" && example != strings.TrimSpace(f.Scenario) {
		fmt.Fprintf(&b, "\n%s\n", reviewDetails(labels.reproduction, example))
	}
	if len(f.Evidence) == 0 {
		return strings.TrimSpace(b.String())
	}
	var details strings.Builder
	for _, ev := range finding.DedupeEvidence(f.Evidence) {
		details.WriteString("- ")
		if location := githubLocationLink(blobBase, ev.Path, ev.StartLine, ev.EndLine); location != "" {
			details.WriteString(location)
			details.WriteByte(' ')
		}
		details.WriteString(ev.Note)
		details.WriteByte('\n')
	}
	b.WriteByte('\n')
	if withLocation {
		fmt.Fprintf(&b, "**%s**\n\n%s", labels.evidence, strings.TrimSpace(details.String()))
	} else {
		b.WriteString(reviewDetails(labels.evidence, strings.TrimSpace(details.String())))
	}
	return b.String()
}

func skippedByDropOrKind(f finding.Finding, drop map[string]bool) bool {
	if drop[f.ID] {
		return true
	}
	return f.Kind != finding.KindBug && f.Kind != finding.KindSecurity
}

func postableInline(f finding.Finding) bool {
	return f.Inline && f.Path != "" && f.StartLine >= 1 && f.EndLine >= f.StartLine
}

// inlineThreshold is the lowest severity that still earns an inline review
// comment for this draft. Findings below it are folded into the review summary.
func inlineThreshold(d store.Draft) finding.Severity {
	threshold := finding.Severity(d.RenderedInlineMinSeverity())
	if threshold != store.InlineMinSeverityNone && !threshold.Canonical().Valid() {
		return finding.SeverityWarning
	}
	return threshold
}

// Summary-only mode folds every finding. Otherwise only known severities lower
// than the threshold are folded. Unclassified findings stay inline so a
// missing severity never hides a finding.
func belowInlineThreshold(f finding.Finding, threshold finding.Severity) bool {
	return threshold == store.InlineMinSeverityNone || f.Severity.Below(threshold)
}

// inlineComment reports whether this review sends the finding as an inline comment.
func inlineComment(f finding.Finding, threshold finding.Severity) bool {
	return postableInline(f) && !belowInlineThreshold(f, threshold)
}

// InlineFinding reports whether the published threshold and location allow an inline root.
func InlineFinding(d store.Draft, f finding.Finding) bool {
	if reviewQuarantined(d)[f.ID] {
		return false
	}
	return inlineComment(f, inlineThreshold(d))
}

// Summary-only reviews include prior roots in the body. Other thresholds
// suppress duplicate announcements of previously posted inline comments.
func foldedBefore(f finding.Finding, commentIDs map[string]int64, threshold finding.Severity) bool {
	return threshold != store.InlineMinSeverityNone && commentIDs[f.ID] != 0 && belowInlineThreshold(f, threshold)
}

// PreviouslyPosted returns the IDs that would be folded into this review
// but already have a root comment. Summary-only reviews return no exclusions.
func PreviouslyPosted(d store.Draft, commentIDs map[string]int64) []string {
	threshold := inlineThreshold(d)
	var ids []string
	for _, f := range d.Findings {
		if !skippedByDropOrKind(f, nil) && foldedBefore(f, commentIDs, threshold) {
			ids = append(ids, f.ID)
		}
	}
	return ids
}

func reviewDrops(d store.Draft, drop map[string]bool) map[string]bool {
	if d.Posted == nil || len(drop) > 0 || len(d.Posted.Dropped) == 0 {
		return drop
	}
	drop = make(map[string]bool, len(d.Posted.Dropped))
	for _, id := range d.Posted.Dropped {
		drop[id] = true
	}
	return drop
}

func reviewQuarantined(d store.Draft) map[string]bool {
	if d.Posted == nil || len(d.Posted.Quarantined) == 0 {
		return nil
	}
	out := make(map[string]bool, len(d.Posted.Quarantined))
	for _, id := range d.Posted.Quarantined {
		if id != "" {
			out[id] = true
		}
	}
	return out
}

func codeSpan(text string) string {
	fenceLen, run := 1, 0
	for _, ch := range text {
		if ch != '`' {
			run = 0
			continue
		}
		run++
		fenceLen = max(fenceLen, run+1)
	}
	fence := strings.Repeat("`", fenceLen)
	if fenceLen > 1 {
		text = " " + text + " "
	}
	return fence + text + fence
}

var recheckTextEscapes = strings.NewReplacer("\\", "\\\\", "`", "\\`", "<", "&lt;", "&", "&amp;", "*", "\\*", "_", "\\_", "[", "\\[", "]", "\\]", "~", "\\~")

func escapeRecheckText(text string) string {
	// Keep balanced inline code, but never let a recheck inject HTML or
	// metadata. Escape unmatched delimiters as ordinary text.
	text = strings.Join(strings.Fields(text), " ")
	var out strings.Builder
	for {
		before, rest, ok := strings.Cut(text, "`")
		out.WriteString(recheckTextEscapes.Replace(before))
		if !ok {
			break
		}
		ticks := 1 + len(rest) - len(strings.TrimLeft(rest, "`"))
		rest = rest[ticks-1:]
		end := findExactBacktickFence(rest, ticks)
		if end < 0 {
			out.WriteString(strings.Repeat("\\`", ticks))
			text = rest
			continue
		}
		code := rest[:end]
		if strings.Contains(code, "<") {
			out.WriteString(recheckTextEscapes.Replace(code))
		} else {
			out.WriteString(codeSpan(code))
		}
		text = rest[end+ticks:]
	}
	return out.String()
}

func recheckPRURL(d store.Draft) string {
	if d.HTMLURL != "" {
		return d.HTMLURL
	}
	if d.Owner != "" && d.Repo != "" && d.Number > 0 {
		return fmt.Sprintf("https://github.com/%s/%s/pull/%d", d.Owner, d.Repo, d.Number)
	}
	return ""
}

func writeRecheckDetails(b *strings.Builder, recheck finding.Recheck, commentID int64, prURL string, labels reportLabels) {
	if location := strings.Join(strings.Fields(recheck.Path), " "); location != "" {
		if recheck.StartLine > 0 {
			location = fmt.Sprintf("%s:%d", location, recheck.StartLine)
		}
		fmt.Fprintf(b, " (%s)", codeSpan(location))
	}
	if commentID > 0 && prURL != "" {
		fmt.Fprintf(b, " · [%s](%s#discussion_r%d)", labels.originalComment, prURL, commentID)
	}
	if note := escapeRecheckText(recheck.Note); note != "" {
		fmt.Fprintf(b, " — %s", note)
	}
}

func renderRecheckBlockers(d store.Draft, commentIDs map[string]int64, labels reportLabels) (string, int) {
	if d.Posted != nil && strings.EqualFold(strings.TrimSpace(d.Posted.Verdict), VerdictApproved) {
		return "", 0
	}
	prURL := recheckPRURL(d)
	var b strings.Builder
	count := 0
	for _, recheck := range d.Rechecks {
		if !recheckBlocksApproval(recheck) {
			continue
		}
		if b.Len() == 0 {
			fmt.Fprintf(&b, "#### %s\n", labels.recheckBlockers)
		}
		count++
		status := labels.recheckOpen
		if recheck.Status == finding.RecheckUnclear {
			status = labels.recheckUnclear
		}
		fmt.Fprintf(&b, "\n- %s **%s:** %s", severityLight(recheck.Severity), status, escapeRecheckText(recheck.Title))
		writeRecheckDetails(&b, recheck, commentIDs[recheck.ID], prURL, labels)
	}
	return b.String(), count
}

func severityBreakdown(findings []finding.Finding) string {
	order := []finding.Severity{
		finding.SeverityCritical,
		finding.SeverityError,
		finding.SeverityWarning,
		finding.SeverityInfo,
	}
	counts := make(map[finding.Severity]int, len(order))
	for _, f := range findings {
		counts[f.Severity.Canonical()]++
	}
	parts := make([]string, 0, len(order))
	for _, sev := range order {
		if n := counts[sev]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d %s", severityLight(sev), n, sev))
		}
	}
	return strings.Join(parts, " · ")
}

func reviewSummaryLine(d store.Draft, posted []finding.Finding, inlineCount, resolvedCount, pending int, labels reportLabels) string {
	countFormat := labels.findingPlural
	if len(posted) == 1 {
		countFormat = labels.findingSingular
	}
	headline := fmt.Sprintf("**"+countFormat+"**", len(posted))
	details := make([]string, 0, 4)
	if pending > 0 {
		count := fmt.Sprintf(ReportLanguage(d.Language).Text("%d pending", "%d 条待处理", "要対応 %d 件"), pending)
		if len(posted) == 0 {
			headline = "**" + count + "**"
		} else {
			details = append(details, count)
		}
	}
	if since := strings.TrimSpace(d.Since); since != "" {
		details = append(details, fmt.Sprintf(labels.incrementalSince, shortSHA(since)))
	}
	if breakdown := severityBreakdown(posted); breakdown != "" {
		details = append(details, breakdown)
	}
	if inlineCount > 0 {
		details = append(details, fmt.Sprintf(labels.inlineCount, inlineCount))
	}
	if resolvedCount > 0 {
		details = append(details, fmt.Sprintf(labels.resolvedCount, resolvedCount))
	}
	if len(posted) == 0 && pending == 0 {
		return strings.Join(details, labels.detailSep)
	}
	if len(details) == 0 {
		return headline
	}
	return headline + labels.detailOpen + strings.Join(details, labels.detailSep) + labels.detailClose
}

type inlineCommentItem struct {
	finding    finding.Finding
	draftIndex int
	comment    gh.ReviewComment
}

func GitHubReview(d store.Draft, drop map[string]bool, commentIDs map[string]int64) (body string, comments []gh.ReviewComment, posted, skipped []finding.Finding) {
	body, items, posted, skipped := buildGitHubReview(d, drop, commentIDs)
	comments = make([]gh.ReviewComment, len(items))
	for i, item := range items {
		comments[i] = item.comment
	}
	return body, comments, posted, skipped
}

func recheckHistory(d store.Draft, commentIDs map[string]int64, labels reportLabels, resolvedCount int) []string {
	var sections []string
	var resolved, rebutted []string
	prURL := recheckPRURL(d)
	for _, r := range d.Rechecks {
		if r.ExecutionFailed {
			continue
		}

		if r.Status == finding.RecheckResolved {
			if commentIDs[r.ID] != 0 {
				continue
			}
		} else if r.Status != finding.RecheckRebutted {
			continue
		}
		var entry strings.Builder
		fmt.Fprintf(&entry, "- **%s**", escapeRecheckText(r.Title))
		writeRecheckDetails(&entry, r, commentIDs[r.ID], prURL, labels)
		if r.Status == finding.RecheckResolved {
			resolved = append(resolved, entry.String())
		} else {
			rebutted = append(rebutted, entry.String())
		}
	}
	if len(resolved) > 0 {
		title := fmt.Sprintf("%s (%d)", labels.resolved, len(resolved))
		if inline := resolvedCount - len(resolved); inline > 0 {
			title += fmt.Sprintf(ReportLanguage(d.Language).Text(" · %d more in threads", " · 另有 %d 条见行内讨论", " · ほか %d 件はスレッド内"), inline)
		}
		sections = append(sections, reviewDetails(title, strings.Join(resolved, "\n")))
	}
	if len(rebutted) > 0 {
		sections = append(sections, reviewDetails(fmt.Sprintf("%s (%d)", labels.rebutted, len(rebutted)), strings.Join(rebutted, "\n")))
	}
	return sections
}

// The assessment prompt puts scope first, followed by verification and limits.
// Keep older single-paragraph assessments intact.
func reviewOverview(l ReportLanguage, summary string) string {
	lead, rest, _ := strings.Cut(summary, "\n")
	if strings.HasPrefix(lead, "- ") {
		plain := strings.TrimPrefix(lead, "- ")
		lower := strings.ToLower(plain)
		if !strings.HasPrefix(lower, "review:") && !strings.HasPrefix(lower, "reviewer:") {
			lead = plain
		}
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		return lead + "\n\n**" + l.Text("Review summary", "审查摘要", "レビュー概要") + "**\n\n" + rest
	}
	return lead
}

// Folded findings are already sorted by descending severity. Keep blockers
// visible even when the repository disables inline comments.
func visibleBlockers(findings []finding.Finding) int {
	for i, f := range findings {
		if f.Severity.Rank() < finding.SeverityError.Rank() {
			return i
		}
	}
	return len(findings)
}

func reviewDetails(title, content string) string {
	return "<details><summary>" + title + "</summary>\n\n" + content + "\n\n</details>"
}

// A scope limit can prevent a complete review even on drafts without coverage metadata.
func reviewHasGaps(d store.Draft) bool {
	if d.Coverage.IsIncomplete() || d.IsIncomplete() {
		return true
	}
	for _, item := range d.Excluded {
		if item.Reason.BlocksApproval() {
			return true
		}
	}
	return d.Assessment == nil && len(d.Findings) == 0 && len(d.Rechecks) == 0 && hasSensitiveExclusion(d.Excluded)
}

// Only the heading has five states. Receipts, automation and labels keep the
// original verdict. A confirmed blocker takes precedence over missing coverage.
func mergeRecommendation(l ReportLanguage, verdict string, hasFindings, incomplete bool) string {
	switch verdict {
	case VerdictChangesRequested:
		return "🔴 " + l.Text("Changes needed before merging", "建议修改后再合入", "修正後のマージを推奨")
	case VerdictApproved:
		if hasFindings {
			return "🟢 " + l.Text("Ready to merge with non-blocking comments", "建议合入，附有意见", "マージを推奨（指摘あり）")
		}
		return "🟢 " + l.Text("Ready to merge", "建议合入", "マージを推奨")
	case VerdictNeedsDecision:
		if !incomplete {
			return "🟡 " + l.Text("Needs confirmation before merging", "合入前需确认", "マージ前に要確認")
		}
	}
	return "⚪ " + l.Text("Unable to assess yet", "暂无法判断", "現時点では判断できません")
}

func buildGitHubReview(d store.Draft, drop map[string]bool, commentIDs map[string]int64) (body string, items []inlineCommentItem, posted, skipped []finding.Finding) {
	drop = reviewDrops(d, drop)
	quarantined := reviewQuarantined(d)
	labels := labelsFor(d.Language)
	language := ReportLanguage(d.Language)
	blobBase := githubBlobBase(d)
	threshold := inlineThreshold(d)
	order := sortedDraftFindingIndices(d.Findings)
	postedIndices := make([]int, 0, len(order))
	for _, idx := range order {
		f := d.Findings[idx]
		if quarantined[f.ID] {
			f.Inline = false
		}
		if skippedByDropOrKind(f, drop) || foldedBefore(f, commentIDs, threshold) {
			skipped = append(skipped, f)
			continue
		}
		posted = append(posted, f)
		postedIndices = append(postedIndices, idx)
	}
	var nonInline, folded []finding.Finding
	inlineCount := 0
	for i, f := range posted {
		if belowInlineThreshold(f, threshold) {
			folded = append(folded, f)
			continue
		}
		if !postableInline(f) {
			nonInline = append(nonInline, f)
			continue
		}
		inlineCount++
		comment := gh.ReviewComment{
			Path: f.Path,
			Body: renderGitHubFinding(f, labels, blobBase),
			Line: f.EndLine,
			Side: "RIGHT",
		}
		if f.StartLine < f.EndLine {
			comment.StartLine = f.StartLine
			comment.StartSide = "RIGHT"
		}
		items = append(items, inlineCommentItem{
			finding:    f,
			draftIndex: postedIndices[i],
			comment:    comment,
		})
	}
	resolvedCount := 0
	for _, recheck := range d.Rechecks {
		if !recheck.ExecutionFailed && recheck.Status == finding.RecheckResolved {
			resolvedCount++
		}
	}
	blockers, pending := renderRecheckBlockers(d, commentIDs, labels)
	summary := reviewSummaryLine(d, posted, inlineCount, resolvedCount, pending, labels)
	reviewer := "Reviewer: [Margo](" + margoRepoURL + ")"
	// Provider and group names belong to routing, not public attribution.
	selection := strings.TrimRight(strings.TrimSpace(d.Model), "/")
	model := strings.TrimSpace(selection[strings.LastIndexByte(selection, '/')+1:])
	effort := strings.TrimSpace(d.Effort)
	if model == "" && effort != "" {
		effort = "effort " + effort
	}
	if attribution := strings.TrimSpace(model + " " + effort); attribution != "" {
		reviewer += " (" + attribution + ")"
	}
	reviewer += " @ `" + shortSHA(d.HeadSHA) + "`"
	var assessmentSummary, assessmentDirection string
	if d.Assessment != nil {
		assessmentSummary = SanitizeAssessmentSummary(d.Assessment.Summary)
		assessmentDirection = SanitizeAssessmentDirection(d.Assessment.Direction)
	}
	verdict := Verdict(d, drop)
	// Keep the localized heading independent from the automation verdict.
	incomplete := reviewHasGaps(d)
	display := mergeRecommendation(language, verdict, len(posted) > 0, incomplete)
	// Label workflows strip HTML comments before reading the first two lines.
	header := fmt.Sprintf("Review: %s\n%s\n<!-- margo %s -->\n\n## %s", verdict, reviewer, headMetadata(d.HeadSHA), display)
	header += "\n\n> [!NOTE]\n> " + labels.disclaimer
	sections := []string{header}
	if verdict != VerdictApproved && incomplete {
		sections = append(sections, language.Text("Review incomplete. Some changes or previous findings remain unverified.", "审查未完成，部分改动或历史意见尚未核实。", "レビュー未完了。一部の変更または過去の指摘は未確認です。"))
	}
	if verdict != VerdictApproved && d.Assessment != nil && (d.Assessment.Verdict == finding.AssessmentNeedsDecision || d.Assessment.Verdict == finding.AssessmentChangesRequested) {
		// Older drafts may begin with rationale or comparison bullets.
		// Promote a question or an explicit confirmation request, never
		// an arbitrary first sentence from a prior approved assessment.
		if lead, rest := decisionLead(assessmentDirection); lead != "" {
			sections = append(sections, lead)
			assessmentDirection = rest
		}
	}
	actions := sections[1:]
	overview := reviewOverview(language, assessmentSummary)
	if overview != "" {
		sections = append(sections, overview)
	}
	if summary != "" {
		sections = append(sections, summary)
	}
	if blockers != "" {
		sections = append(sections, blockers)
	}
	if len(nonInline) > 0 {
		parts := make([]string, 0, len(nonInline))
		for _, f := range nonInline {
			parts = append(parts, renderGitHubFinding(f, labels, blobBase))
		}
		sections = append(sections, "#### "+labels.nonInline+"\n\n"+strings.Join(parts, "\n\n---\n\n"))
	}
	if len(folded) > 0 {
		title := labels.findingDetails
		if threshold == store.InlineMinSeverityNone {
			title = language.Text("%d review findings", "%d 条审查意见", "%d 件のレビュー指摘")
		}
		parts := make([]string, 0, len(folded))
		for _, f := range folded {
			parts = append(parts, renderFinding(f, labels, blobBase, true))
		}
		n := visibleBlockers(folded)
		if n > 0 {
			sections = append(sections, strings.Join(parts[:n], "\n\n---\n\n"))
		}
		if n < len(parts) {
			sections = append(sections, reviewDetails(fmt.Sprintf(title, len(parts)-n), strings.Join(parts[n:], "\n\n---\n\n")))
		}
	}
	history := recheckHistory(d, commentIDs, labels, resolvedCount)
	background := ""
	if assessmentDirection != "" {
		background = reviewDetails(labels.directionAssessment, assessmentDirection)
		history = append(history, background)
	}
	body = strings.Join(append(sections, history...), "\n\n") + "\n"
	if threshold == store.InlineMinSeverityNone && utf8.RuneCountInString(body) > summaryOnlyBudget {
		body = compactSummary(header, summary, folded, labels, language, blobBase, actions, overview, background, d, commentIDs, resolvedCount)
	}
	return body, items, posted, skipped
}

// MaxGitHubReviewComments caps the number of inline review comments sent in a
// single GitHub Pull Request Review API request.
const MaxGitHubReviewComments = 50

// GitHubReviewCreator is the minimal GitHub client surface needed to submit PR reviews.
type GitHubReviewCreator interface {
	CreateReview(ctx context.Context, owner, repo string, number int, review gh.ReviewRequest) (gh.ReviewResult, error)
}

// PublishOptions configures batched GitHub review submission with 422 quarantine.
type PublishOptions struct {
	Owner              string
	Repo               string
	Number             int
	Draft              store.Draft
	Drop               map[string]bool
	CommentIDs         map[string]int64
	BodySuffix         string
	PartBodySuffix     string
	SkipInlineIDs      map[string]bool
	AlreadyQuarantined map[string]bool
	BatchSize          int
	// CleanupPending, if set, removes any unsubmitted PENDING review belonging
	// to this publish intent after a 422 before retrying a subset or probe.
	// Already submitted reviews are read-only and must never be deleted.
	CleanupPending func(ctx context.Context, submitted []gh.ReviewResult) error
}

// PublishResult reports the reviews and comments submitted by PublishGitHubReview.
type PublishResult struct {
	Primary        gh.ReviewResult
	Reviews        []gh.ReviewResult
	Posted         []finding.Finding
	Skipped        []finding.Finding
	PostedComments []gh.ReviewComment
	Quarantined    []finding.Finding
}

var commentAnchorField422Re = regexp.MustCompile(`(?i)^comments\[([0-9]+)\]\.(line|start_line|side|start_side|path|position|subject_type|body)$`)
var commentAnchorInline422Re = regexp.MustCompile(`(?i)\bcomments\[([0-9]+)\]\.(line|start_line|side|start_side|path|position|subject_type|body)\b`)

func parseComment422Index(err error) (int, bool) {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		return 0, false
	}
	extractStrict := func(text string) (int, bool) {
		m := commentAnchorField422Re.FindStringSubmatch(strings.TrimSpace(text))
		if len(m) < 2 {
			return 0, false
		}
		idx, convErr := strconv.Atoi(m[1])
		if convErr != nil || idx < 0 {
			return 0, false
		}
		return idx, true
	}
	extractInline := func(text string) (int, bool) {
		m := commentAnchorInline422Re.FindStringSubmatch(text)
		if len(m) < 2 {
			return 0, false
		}
		idx, convErr := strconv.Atoi(m[1])
		if convErr != nil || idx < 0 {
			return 0, false
		}
		return idx, true
	}
	for _, detail := range apiErr.Errors {
		if idx, ok := extractStrict(detail.Field); ok {
			return idx, true
		}
		if idx, ok := extractInline(detail.Detail); ok {
			return idx, true
		}
		if idx, ok := extractInline(detail.Message); ok {
			return idx, true
		}
	}
	for _, raw := range apiErr.RawErrors {
		if idx, ok := extractInline(raw); ok {
			return idx, true
		}
	}
	if len(apiErr.Errors) == 0 && len(apiErr.RawErrors) == 0 {
		return extractInline(apiErr.Message)
	}
	return 0, false
}

func isBodyTooLong422(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		return false
	}
	for _, d := range apiErr.Errors {
		if strings.Contains(strings.ToLower(d.Message), "body is too long") ||
			strings.Contains(strings.ToLower(d.Detail), "body is too long") {
			return true
		}
	}
	for _, raw := range apiErr.RawErrors {
		if strings.Contains(strings.ToLower(raw), "body is too long") {
			return true
		}
	}
	return strings.Contains(strings.ToLower(apiErr.Message), "body is too long")
}

func isCommentAnchor422(err error) bool {
	var apiErr *gh.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity {
		return false
	}
	if len(apiErr.Errors) > 0 || len(apiErr.RawErrors) > 0 {
		hasAnchor := false
		for _, detail := range apiErr.Errors {
			anchor, fatal := classifyAPIErrorDetail(detail)
			if fatal {
				return false
			}
			if anchor {
				hasAnchor = true
			}
		}
		for _, raw := range apiErr.RawErrors {
			anchor, fatal := classifyRaw422Error(raw)
			if fatal {
				return false
			}
			if anchor {
				hasAnchor = true
			}
		}
		return hasAnchor
	}
	anchor, fatal := classifyRaw422Error(apiErr.Message)
	return anchor && !fatal
}

func classifyAPIErrorDetail(detail gh.APIErrorDetail) (anchor, fatal bool) {
	resource := strings.ToLower(strings.TrimSpace(detail.Resource))
	field := strings.ToLower(strings.TrimSpace(detail.Field))
	msg := strings.ToLower(strings.TrimSpace(detail.Message))
	det := strings.ToLower(strings.TrimSpace(detail.Detail))
	combinedText := strings.TrimSpace(msg + " " + det)

	isCommentResource := resource == "pullrequestreviewcomment" ||
		resource == "pull_request_review_comment" ||
		resource == "pullrequestreviewthread" ||
		resource == "pull_request_review_thread"
	isCommentField := commentAnchorField422Re.MatchString(field) ||
		strings.HasPrefix(field, "pull_request_review_comment.") ||
		strings.HasPrefix(field, "pull_request_review_thread.")

	if field == "commit_id" || field == "commit_sha" || field == "event" || field == "pull_request" {
		return false, true
	}
	if field == "body" && !isCommentResource && !isCommentField {
		return false, true
	}
	for _, marker := range []string{
		"commit_id",
		"commit sha",
		"commit could not be resolved",
		"pull request is closed",
		"pull request is locked",
		"only have one pending review",
		"review body is too long",
	} {
		if strings.Contains(combinedText, marker) {
			return false, true
		}
	}
	if isCommentField {
		return true, false
	}
	switch field {
	case "line", "start_line", "side", "start_side", "position", "subject_type":
		return true, false
	case "path", "body":
		if isCommentResource {
			return true, false
		}
	}
	if isCommentResource {
		if field == "" && combinedText == "" && detail.Code != "" {
			return true, false
		}
		if a, f := classifyRaw422Error(combinedText); a && !f {
			return true, false
		}
	}
	if a, f := classifyRaw422Error(combinedText); f {
		return false, true
	} else if a {
		return true, false
	}
	return false, false
}

func classifyRaw422Error(raw string) (anchor, fatal bool) {
	msg := strings.ToLower(strings.TrimSpace(raw))
	if msg == "" {
		return false, false
	}
	for _, f := range []string{
		"commit_id",
		"commit sha",
		"commit could not be resolved",
		"pull request is closed",
		"pull request is locked",
		"only have one pending review",
		"review body is too long",
	} {
		if strings.Contains(msg, f) {
			return false, true
		}
	}
	// Unscoped "Body is too long" without a review-level field scope is allowed
	// to probe/quarantine so an oversized single comment can be isolated.
	if strings.Contains(msg, "body is too long") {
		return true, false
	}
	for _, indicator := range []string{
		"pull_request_review_comment",
		"pull_request_review_thread",
		"pullrequestreviewcomment",
		"pullrequestreviewthread",
		"line could not be resolved",
		"path could not be resolved",
		"start_line could not be resolved",
		"position could not be resolved",
		"part of the diff",
		"part of the same hunk",
		"part of the pull request diff",
		"same hunk",
		"diff hunk",
		"hunk header",
		"within the hunk",
		"part of the hunk",
		"start_line",
		"start_side",
		"invalid line",
		"line must be",
	} {
		if strings.Contains(msg, indicator) {
			return true, false
		}
	}
	if commentAnchorInline422Re.MatchString(msg) {
		return true, false
	}
	return false, false
}

const (
	maxGitHubReviewBodyRunes = 65535
	maxQuarantinedFieldRunes = 4000
	maxQuarantinedTitleRunes = 500
)

func truncateRunesWithNotice(s string, maxRunes int, notice string) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	noticeRunes := utf8.RuneCountInString(notice)
	keep := maxRunes - noticeRunes
	if keep <= 0 {
		return string([]rune(notice)[:maxRunes])
	}
	runes := []rune(s)
	head := string(runes[:keep])
	if idx := strings.LastIndexByte(head, '\n'); idx > len(head)/2 {
		head = head[:idx]
	}
	return strings.TrimRight(head, " \t\r\n") + notice
}

// ReviewBody returns the visible part of the primary review, reserving
// space for the exact suffix used by PublishGitHubReview.
func ReviewBody(body, suffix string) string {
	body = strings.TrimSpace(body)
	suffix = strings.TrimSpace(suffix)
	limit := maxGitHubReviewBodyRunes
	if suffix != "" {
		limit -= utf8.RuneCountInString("\n\n" + suffix)
	}
	return truncateRunesWithNotice(body, limit, "\n\n... (truncated to fit GitHub review body limit)")
}

func appendBodySuffix(body, suffix string) string {
	body = ReviewBody(body, suffix)
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return body
	}
	if body == "" {
		return suffix
	}
	return body + "\n\n" + suffix
}

func truncateQuarantinedFinding(f finding.Finding) finding.Finding {
	const notice = " ... (truncated)"
	f.Title = truncateRunesWithNotice(f.Title, maxQuarantinedTitleRunes, notice)
	f.Scenario = truncateRunesWithNotice(f.Scenario, maxQuarantinedFieldRunes, notice)
	f.Example = truncateRunesWithNotice(f.Example, maxQuarantinedFieldRunes, notice)
	f.Fix = truncateRunesWithNotice(f.Fix, maxQuarantinedFieldRunes, notice)
	return f
}

func maxCommentBodyRunes(comments []gh.ReviewComment) int {
	maxRunes := 0
	for _, c := range comments {
		if n := utf8.RuneCountInString(c.Body); n > maxRunes {
			maxRunes = n
		}
	}
	return maxRunes
}

// PublishGitHubReview publishes a review draft in batches of at most BatchSize
// inline comments (default 50). Intermediate batches are posted first and the
// primary summary review is submitted last so its inline count, recheck hint,
// and non-inline degraded findings section reflect all quarantined comments
// accurately. When a batch fails with a GitHub 422 comment-anchor validation
// error, only invalid comments are isolated and degraded into the primary body
// while preserving split chunk boundaries for remaining batches.
func PublishGitHubReview(ctx context.Context, client GitHubReviewCreator, opts PublishOptions) (PublishResult, error) {
	if client == nil {
		return PublishResult{}, errors.New("GitHub client is nil")
	}
	owner := opts.Owner
	if owner == "" {
		owner = opts.Draft.Owner
	}
	repo := opts.Repo
	if repo == "" {
		repo = opts.Draft.Repo
	}
	number := opts.Number
	if number <= 0 {
		number = opts.Draft.Number
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = MaxGitHubReviewComments
	}

	initialBody, items, posted, skipped := buildGitHubReview(opts.Draft, opts.Drop, opts.CommentIDs)
	if inlineThreshold(opts.Draft) == store.InlineMinSeverityNone && ReviewBody(initialBody, opts.BodySuffix) != strings.TrimSpace(initialBody) {
		if len(posted) == 0 {
			return PublishResult{}, &gh.ReviewNotSentError{Err: fmt.Errorf("summary exceeds the GitHub review limit even after compaction; shorten the recheck history or review context")}
		}
		return PublishResult{}, &gh.ReviewNotSentError{Err: fmt.Errorf("summary exceeds the GitHub review limit even after compaction; reduce the selected findings")}
	}
	result := PublishResult{
		Skipped: skipped,
	}

	quarantinedIdx := map[int]bool{}
	var pendingQuarantined []finding.Finding

	postedOrder := sortedDraftFindingIndices(opts.Draft.Findings)
	postedDraftIndices := make([]int, 0, len(posted))
	dropSet := reviewDrops(opts.Draft, opts.Drop)
	threshold := inlineThreshold(opts.Draft)
	for _, idx := range postedOrder {
		f := opts.Draft.Findings[idx]
		if skippedByDropOrKind(f, dropSet) || foldedBefore(f, opts.CommentIDs, threshold) {
			continue
		}
		postedDraftIndices = append(postedDraftIndices, idx)
	}

	markPostedDegraded := func(draftIndex int) {
		for i, idx := range postedDraftIndices {
			if idx == draftIndex {
				posted[i].Inline = false
				break
			}
		}
	}

	pending := make([]inlineCommentItem, 0, len(items))
	for _, item := range items {
		if opts.AlreadyQuarantined[item.finding.ID] {
			f := item.finding
			f.Inline = false
			quarantinedIdx[item.draftIndex] = true
			pendingQuarantined = append(pendingQuarantined, f)
			markPostedDegraded(item.draftIndex)
			continue
		}
		if opts.SkipInlineIDs[item.finding.ID] {
			continue
		}
		pending = append(pending, item)
	}

	primaryBody := func() string {
		if len(quarantinedIdx) == 0 {
			return appendBodySuffix(initialBody, opts.BodySuffix)
		}
		degraded := opts.Draft
		degraded.Findings = append([]finding.Finding(nil), opts.Draft.Findings...)
		for idx := range quarantinedIdx {
			if idx >= 0 && idx < len(degraded.Findings) {
				degraded.Findings[idx] = truncateQuarantinedFinding(degraded.Findings[idx])
				degraded.Findings[idx].Inline = false
			}
		}
		rebuilt, _, _, _ := buildGitHubReview(degraded, opts.Drop, opts.CommentIDs)
		return appendBodySuffix(rebuilt, opts.BodySuffix)
	}

	partBody := strings.TrimSpace(opts.PartBodySuffix)
	var splitStack [][]inlineCommentItem
	primaryPosted := false

	quarantine := func(item inlineCommentItem) {
		f := item.finding
		f.Inline = false
		quarantinedIdx[item.draftIndex] = true
		pendingQuarantined = append(pendingQuarantined, f)
		markPostedDegraded(item.draftIndex)
		if primaryPosted {
			result.Posted = posted
			result.Quarantined = pendingQuarantined
		}
	}

	commitPrimary := func(res gh.ReviewResult) {
		result.Primary = res
		result.Posted = posted
		result.Quarantined = pendingQuarantined
		primaryPosted = true
	}

	cleanupPending := func(cause error) error {
		if opts.CleanupPending == nil {
			return nil
		}
		if err := opts.CleanupPending(ctx, result.Reviews); err != nil {
			// Format cause with %v and wrap only the cleanup error with %w so a
			// transient cleanup failure is not misclassified as a deterministic
			// 422 rejection from cause.
			return fmt.Errorf("%v; cleanup pending review before retry: %w", cause, err)
		}
		return nil
	}

	for len(splitStack) > 0 || len(pending) > 0 || !primaryPosted {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if len(splitStack) == 0 && len(pending) == 0 {
			res, err := client.CreateReview(ctx, owner, repo, number, gh.ReviewRequest{
				CommitID: opts.Draft.HeadSHA,
				Body:     primaryBody(),
				Comments: []gh.ReviewComment{},
			})
			if err != nil {
				if isBodyTooLong422(err) {
					if cleanErr := cleanupPending(err); cleanErr != nil {
						return result, cleanErr
					}
				}
				return result, err
			}
			result.Reviews = append(result.Reviews, res)
			commitPrimary(res)
			break
		}

		var batch []inlineCommentItem
		if len(splitStack) > 0 {
			top := len(splitStack) - 1
			batch = splitStack[top]
			splitStack = splitStack[:top]
		} else {
			n := min(batchSize, len(pending))
			batch = pending[:n]
			pending = pending[n:]
		}

		isFinal := !primaryPosted && len(splitStack) == 0 && len(pending) == 0
		body := partBody
		if isFinal {
			body = primaryBody()
		}
		reqComments := make([]gh.ReviewComment, len(batch))
		for i, item := range batch {
			reqComments[i] = item.comment
		}

		res, err := client.CreateReview(ctx, owner, repo, number, gh.ReviewRequest{
			CommitID: opts.Draft.HeadSHA,
			Body:     body,
			Comments: reqComments,
		})
		if err == nil {
			result.Reviews = append(result.Reviews, res)
			result.PostedComments = append(result.PostedComments, reqComments...)
			if isFinal {
				commitPrimary(res)
			}
			continue
		}
		if !isCommentAnchor422(err) {
			return result, err
		}
		if cleanErr := cleanupPending(err); cleanErr != nil {
			return result, cleanErr
		}
		if idx, ok := parseComment422Index(err); ok && idx < len(batch) && len(batch) > 1 {
			// Probe the reported comment alone before quarantining so a shifted
			// or misattributed index never downgrades a valid comment.
			probeComment := batch[idx].comment
			probeRes, probeErr := client.CreateReview(ctx, owner, repo, number, gh.ReviewRequest{
				CommitID: opts.Draft.HeadSHA,
				Body:     partBody,
				Comments: []gh.ReviewComment{probeComment},
			})
			if probeErr == nil {
				result.Reviews = append(result.Reviews, probeRes)
				result.PostedComments = append(result.PostedComments, probeComment)
			} else if isCommentAnchor422(probeErr) {
				if cleanErr := cleanupPending(probeErr); cleanErr != nil {
					return result, cleanErr
				}
				quarantine(batch[idx])
			} else {
				return result, probeErr
			}
			remaining := make([]inlineCommentItem, 0, len(batch)-1)
			remaining = append(remaining, batch[:idx]...)
			remaining = append(remaining, batch[idx+1:]...)
			splitStack = append(splitStack, remaining)
			continue
		}
		// When a final multi-comment batch fails with an unscoped "Body is too
		// long" and primaryBody is at least as long as every inline comment in
		// the batch, probe primaryBody alone before splitting so an oversized
		// primary review body fails immediately without creating orphan part
		// reviews.
		if isFinal && body != partBody && len(batch) > 1 && isBodyTooLong422(err) &&
			utf8.RuneCountInString(body) >= maxCommentBodyRunes(reqComments) {
			probeRes, probeErr := client.CreateReview(ctx, owner, repo, number, gh.ReviewRequest{
				CommitID: opts.Draft.HeadSHA,
				Body:     body,
				Comments: []gh.ReviewComment{},
			})
			if probeErr != nil {
				if isBodyTooLong422(probeErr) {
					if cleanErr := cleanupPending(probeErr); cleanErr != nil {
						return result, cleanErr
					}
				}
				return result, probeErr
			}
			result.Reviews = append(result.Reviews, probeRes)
			commitPrimary(probeRes)
		}
		if len(batch) == 1 {
			// When a final 1-comment review fails with an unscoped "Body is too
			// long", probe the comment with partBody to distinguish an
			// oversized comment from an oversized primary review body.
			if isFinal && body != partBody && isBodyTooLong422(err) {
				probeComment := batch[0].comment
				probeRes, probeErr := client.CreateReview(ctx, owner, repo, number, gh.ReviewRequest{
					CommitID: opts.Draft.HeadSHA,
					Body:     partBody,
					Comments: []gh.ReviewComment{probeComment},
				})
				if probeErr == nil {
					result.Reviews = append(result.Reviews, probeRes)
					result.PostedComments = append(result.PostedComments, probeComment)
					continue
				}
				if !isCommentAnchor422(probeErr) {
					return result, probeErr
				}
				if cleanErr := cleanupPending(probeErr); cleanErr != nil {
					return result, cleanErr
				}
			}
			quarantine(batch[0])
			continue
		}
		mid := len(batch) / 2
		splitStack = append(splitStack, batch[mid:], batch[:mid])
	}

	return result, nil
}

func previewSkipReason(f finding.Finding, drop map[string]bool, commentIDs map[string]int64, threshold finding.Severity, l ReportLanguage) string {
	if drop[f.ID] {
		return l.Text("dropped", "已排除", "除外済み")
	}
	if f.Kind == finding.KindInvestigate {
		return l.Text("investigate", "待调查", "要調査")
	}
	if foldedBefore(f, commentIDs, threshold) {
		return l.Text("already posted inline", "已发布为行内评论", "インラインコメントとして投稿済み")
	}
	return l.Text("not postable", "不可发布", "投稿対象外")
}

func DraftPreview(d store.Draft, drop map[string]bool, commentIDs map[string]int64) string {
	drop = reviewDrops(d, drop)
	body, comments, posted, skipped := GitHubReview(d, drop, commentIDs)
	threshold := inlineThreshold(d)
	l := ReportLanguage(d.Language)
	none := l.Text("(none)", "（无）", "（なし）")
	var b strings.Builder
	target := l.Text("Target: %s/%s#%d (head %s)", "目标 PR: %s/%s#%d（提交 %s）", "対象 PR: %s/%s#%d（コミット %s）")
	fmt.Fprintf(&b, target+"\n", d.Owner, d.Repo, d.Number, shortSHA(d.HeadSHA))
	if d.HTMLURL != "" {
		fmt.Fprintf(&b, "URL: %s\n", d.HTMLURL)
	}
	fmt.Fprintf(&b, "\n%s:\n\n", l.Text("Review body", "审查正文", "レビュー本文"))
	b.WriteString(body)
	fmt.Fprintf(&b, "\n%s:\n", l.Text("Inline comments", "行内评论", "インラインコメント"))
	if len(comments) == 0 {
		fmt.Fprintf(&b, "\n%s\n", none)
	} else {
		commentIndex := 0
		for _, f := range posted {
			if !inlineComment(f, threshold) {
				continue
			}
			comment := comments[commentIndex]
			commentIndex++
			fmt.Fprintf(&b, "\n%s\n", githubLocation(f.Path, f.StartLine, f.EndLine))
			b.WriteString(comment.Body)
			b.WriteByte('\n')
		}
	}
	var folded []finding.Finding
	for _, f := range posted {
		if belowInlineThreshold(f, threshold) {
			folded = append(folded, f)
		}
	}
	if len(folded) > 0 {
		fmt.Fprintf(&b, "\n%s:\n", l.Text("Folded into the review summary", "已合并到审查摘要", "レビュー概要にまとめた指摘"))
		for _, f := range folded {
			fmt.Fprintf(&b, "- %s [%s] %s %s\n", f.ID, f.Severity.Canonical(), githubLocation(f.Path, f.StartLine, f.EndLine), f.Title)
		}
	}
	if len(d.Rechecks) > 0 {
		fmt.Fprintf(&b, "\n%s:\n", l.Text("Thread replies", "评论回复", "スレッドへの返信"))
		anyReplies := false
		for _, recheck := range d.Rechecks {
			if !recheck.ExecutionFailed && recheck.Status == finding.RecheckResolved && commentIDs[recheck.ID] != 0 {
				fmt.Fprintf(&b, "- %s: %s\n", recheck.ID, recheck.Title)
				anyReplies = true
			}
		}
		if !anyReplies {
			fmt.Fprintln(&b, none)
		}
	}
	fmt.Fprintf(&b, "\n%s:\n", l.Text("Not posted", "未发布", "未投稿"))
	if len(skipped) == 0 {
		fmt.Fprintln(&b, none)
	} else {
		for _, f := range skipped {
			fmt.Fprintf(&b, "- %s: %s", f.ID, previewSkipReason(f, drop, commentIDs, threshold, l))
			if f.Kind == finding.KindInvestigate {
				fmt.Fprintf(&b, " [%s] %s:%d %s", f.Severity.Canonical(), f.Path, f.StartLine, f.Title)
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func ParseFindingMetadata(body string) (string, bool) {
	line, _, _ := strings.Cut(body, "\n")
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "<!-- margo ") || !strings.HasSuffix(line, " -->") {
		return "", false
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(line, "<!-- margo "), " -->")
	var meta struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(payload), &meta); err != nil || meta.ID == "" {
		return "", false
	}
	return meta.ID, true
}

// ParseBodyFindingIDs extracts all unique finding IDs embedded as Margo
// metadata comments inside a review body (for example non-inline or
// quarantined findings).
func ParseBodyFindingIDs(body string) []string {
	var ids []string
	seen := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		if id, ok := ParseFindingMetadata(line); ok && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

func IsResolvedReply(body string) bool {
	line, _, _ := strings.Cut(body, "\n")
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "<!-- margo ") || !strings.HasSuffix(line, " -->") {
		return false
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(line, "<!-- margo "), " -->")
	var meta struct {
		Resolved *string `json:"resolved"`
	}
	if err := json.Unmarshal([]byte(payload), &meta); err != nil {
		return false
	}
	return meta.Resolved != nil
}

func ResolvedReply(language, findingID, headSHA, note string) string {
	data, _ := json.Marshal(struct {
		Resolved string `json:"resolved"`
	}{Resolved: findingID})
	sentence := "Resolved in `" + shortSHA(headSHA) + "`."
	switch language {
	case "zh":
		sentence = "已在 `" + shortSHA(headSHA) + "` 解决。"
	case "ja":
		sentence = "`" + shortSHA(headSHA) + "` で解決済み。"
	}
	if note != "" {
		sentence += " " + note
	}
	return "<!-- margo " + string(data) + " -->\n" + sentence
}
