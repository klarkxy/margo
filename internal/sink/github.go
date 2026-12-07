package sink

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type githubLabels struct {
	example              string
	fix                  string
	evidence             string
	nonInline            string
	notReviewed          string
	incompleteDirections string
	recheckBlockers      string
	recheckOpen          string
	recheckUnclear       string
	originalComment      string
	rebutted             string
	summaryFormat        string
}

func labelsFor(language string) githubLabels {
	switch language {
	case "zh":
		return githubLabels{
			example:              "示例",
			fix:                  "修复方向",
			evidence:             "证据",
			nonInline:            "未能挂到改动行上的意见",
			notReviewed:          "未审查的文件",
			incompleteDirections: "未完整审查的方向",
			recheckBlockers:      "仍未解决 / 待确认",
			recheckOpen:          "未解决",
			recheckUnclear:       "待确认",
			originalComment:      "原评论",
			rebutted:             "已核实的反驳",
			summaryFormat:        "Margo 审查 %s：%d 条意见，其中 %d 条为行内评论；%d 条已解决。",
		}
	case "ja":
		return githubLabels{
			example:              "例",
			fix:                  "修正方針",
			evidence:             "根拠",
			nonInline:            "変更行に紐づけできなかった指摘",
			notReviewed:          "未レビューのファイル",
			incompleteDirections: "未完了のレビュー方向",
			recheckBlockers:      "未解決 / 要確認",
			recheckOpen:          "未解決",
			recheckUnclear:       "要確認",
			originalComment:      "元のコメント",
			rebutted:             "検証済みの反論",
			summaryFormat:        "Margo による %s のレビュー：%d 件の指摘（うちインライン %d 件）、%d 件解決済み。",
		}
	default:
		return githubLabels{
			example:              "Example",
			fix:                  "Fix",
			evidence:             "Evidence",
			nonInline:            "Findings not attachable to changed lines",
			notReviewed:          "Files not reviewed",
			incompleteDirections: "Incomplete directions",
			recheckBlockers:      "Open / unclear rechecks",
			recheckOpen:          "Open",
			recheckUnclear:       "Unclear",
			originalComment:      "Original comment",
			rebutted:             "Verified rebuttals",
			summaryFormat:        "Margo review of %s: %d findings, %d inline comments; %d resolved.",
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

func recheckBlocksApproval(r finding.Recheck) bool {
	return r.Severity.Rank() >= finding.SeverityHigh.Rank() &&
		(r.Status == finding.RecheckOpen || r.Status == finding.RecheckUnclear)
}

func Verdict(d store.Draft, drop map[string]bool) string {
	if d.Posted != nil && d.Posted.Verdict != "" {
		return d.Posted.Verdict
	}
	for _, f := range d.Findings {
		if skippedByDropOrKind(f, drop) {
			continue
		}
		if f.Severity.Rank() >= finding.SeverityHigh.Rank() {
			return VerdictChangesRequested
		}
	}
	unclearRecheck := false
	for _, recheck := range d.Rechecks {
		if !recheckBlocksApproval(recheck) {
			continue
		}
		if recheck.Status == finding.RecheckOpen {
			return VerdictChangesRequested
		}
		unclearRecheck = true
	}
	if unclearRecheck || len(d.IncompleteDirections) > 0 {
		return VerdictNeedsDecision
	}
	for _, item := range d.Excluded {
		if item.Reason.BlocksApproval() {
			return VerdictNeedsDecision
		}
	}
	return VerdictApproved
}

func sortedDraftFindings(in []finding.Finding) []finding.Finding {
	out := append([]finding.Finding(nil), in...)
	SortFindings(out)
	return out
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
	switch severity {
	case finding.SeverityCritical:
		return "🔴"
	case finding.SeverityHigh:
		return "🟠"
	case finding.SeverityMedium:
		return "🟡"
	case finding.SeverityLow:
		return "🟢"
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

func renderGitHubFinding(f finding.Finding, labels githubLabels, blobBase string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "<!-- margo %s -->\n", findingMetadata(f))
	if light := severityLight(f.Severity); light != "" {
		fmt.Fprintf(&b, "%s [%s] **%s**", light, f.Severity, f.Title)
	} else {
		fmt.Fprintf(&b, "**%s**", f.Title)
	}
	if f.Kind == finding.KindSecurity {
		b.WriteString(" · security")
	}
	b.WriteString("\n\n")
	if !postableInline(f) && f.Path != "" {
		fmt.Fprintf(&b, "%s\n\n", githubLocationLink(blobBase, f.Path, f.StartLine, f.EndLine))
	}
	b.WriteString(strings.TrimSpace(f.Scenario))
	b.WriteByte('\n')
	if f.Example != "" {
		fmt.Fprintf(&b, "\n%s: %s\n", labels.example, f.Example)
	}
	if f.Fix != "" {
		fmt.Fprintf(&b, "\n%s: %s\n", labels.fix, f.Fix)
	}
	fmt.Fprintf(&b, "\n<details><summary>%s</summary>\n\n", labels.evidence)
	for _, ev := range f.Evidence {
		b.WriteString("- ")
		if location := githubLocationLink(blobBase, ev.Path, ev.StartLine, ev.EndLine); location != "" {
			b.WriteString(location)
			b.WriteByte(' ')
		}
		b.WriteString(ev.Note)
		b.WriteByte('\n')
	}
	b.WriteString("</details>")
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
	return recheckTextEscapes.Replace(strings.Join(strings.Fields(text), " "))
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

func writeRecheckDetails(b *strings.Builder, recheck finding.Recheck, commentID int64, prURL string, labels githubLabels) {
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

func renderRecheckBlockers(d store.Draft, commentIDs map[string]int64, labels githubLabels) string {
	prURL := recheckPRURL(d)
	var b strings.Builder
	for _, recheck := range d.Rechecks {
		if !recheckBlocksApproval(recheck) {
			continue
		}
		if b.Len() == 0 {
			fmt.Fprintf(&b, "## %s\n", labels.recheckBlockers)
		}
		status := labels.recheckOpen
		if recheck.Status == finding.RecheckUnclear {
			status = labels.recheckUnclear
		}
		fmt.Fprintf(&b, "\n- %s **%s:** %s", severityLight(recheck.Severity), status, escapeRecheckText(recheck.Title))
		writeRecheckDetails(&b, recheck, commentIDs[recheck.ID], prURL, labels)
	}
	return b.String()
}

func GitHubReview(d store.Draft, drop map[string]bool, commentIDs map[string]int64) (body string, comments []gh.ReviewComment, posted, skipped []finding.Finding) {
	drop = reviewDrops(d, drop)
	labels := labelsFor(d.Language)
	blobBase := githubBlobBase(d)
	ordered := sortedDraftFindings(d.Findings)
	for _, f := range ordered {
		if skippedByDropOrKind(f, drop) {
			skipped = append(skipped, f)
			continue
		}
		posted = append(posted, f)
	}
	var nonInline []finding.Finding
	inlineCount := 0
	for _, f := range posted {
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
		comments = append(comments, comment)
	}
	if comments == nil {
		comments = []gh.ReviewComment{}
	}
	resolvedCount := 0
	for _, recheck := range d.Rechecks {
		if recheck.Status == finding.RecheckResolved {
			resolvedCount++
		}
	}
	summary := fmt.Sprintf(labels.summaryFormat, shortSHA(d.HeadSHA), len(posted), inlineCount, resolvedCount)
	reviewer := "Reviewer: [Margo](" + margoRepoURL + ")"
	var model []string
	if d.Model != "" {
		model = append(model, d.Model[strings.LastIndex(d.Model, "/")+1:])
	}
	if d.Effort != "" {
		model = append(model, "effort "+d.Effort)
	}
	if len(model) > 0 {
		reviewer += " (" + strings.Join(model, ", ") + ")"
	}
	reviewer += " @ `" + shortSHA(d.HeadSHA) + "`"
	header := fmt.Sprintf("<!-- margo %s -->\nReview: %s\n%s\n\n%s", headMetadata(d.HeadSHA), Verdict(d, drop), reviewer, summary)
	sections := []string{header}
	if blockers := renderRecheckBlockers(d, commentIDs, labels); blockers != "" {
		sections = append(sections, blockers)
	}
	if len(nonInline) > 0 {
		parts := make([]string, 0, len(nonInline))
		for _, f := range nonInline {
			parts = append(parts, renderGitHubFinding(f, labels, blobBase))
		}
		sections = append(sections, "## "+labels.nonInline+"\n\n"+strings.Join(parts, "\n\n"))
	}
	var resolvedBody []string
	var rebuttedBody strings.Builder
	prURL := recheckPRURL(d)
	for _, recheck := range d.Rechecks {
		if recheck.Status == finding.RecheckResolved && commentIDs[recheck.ID] == 0 {
			resolvedBody = append(resolvedBody, fmt.Sprintf("- **%s** (`%s`): %s", recheck.Title, recheck.Path, recheck.Note))
		}
		if recheck.Status == finding.RecheckRebutted {
			if rebuttedBody.Len() == 0 {
				fmt.Fprintf(&rebuttedBody, "## %s\n", labels.rebutted)
			}
			fmt.Fprintf(&rebuttedBody, "\n- **%s**", escapeRecheckText(recheck.Title))
			writeRecheckDetails(&rebuttedBody, recheck, commentIDs[recheck.ID], prURL, labels)
		}
	}
	if len(resolvedBody) > 0 {
		title := "Resolved"
		switch d.Language {
		case "zh":
			title = "已解决"
		case "ja":
			title = "解決済み"
		}
		sections = append(sections, "## "+title+"\n\n"+strings.Join(resolvedBody, "\n"))
	}
	if rebuttedBody.Len() > 0 {
		sections = append(sections, rebuttedBody.String())
	}
	if len(d.IncompleteDirections) > 0 {
		var incomplete strings.Builder
		fmt.Fprintf(&incomplete, "## %s\n", labels.incompleteDirections)
		for _, item := range d.IncompleteDirections {
			fmt.Fprintf(&incomplete, "\n- %s", item)
		}
		sections = append(sections, incomplete.String())
	}
	if len(d.Excluded) > 0 {
		excluded := append([]store.DraftExcluded(nil), d.Excluded...)
		sort.SliceStable(excluded, func(i, j int) bool {
			if excluded[i].Path != excluded[j].Path {
				return excluded[i].Path < excluded[j].Path
			}
			return excluded[i].Reason < excluded[j].Reason
		})
		var files strings.Builder
		fmt.Fprintf(&files, "## %s\n", labels.notReviewed)
		for _, item := range excluded {
			fmt.Fprintf(&files, "\n- `%s`: %s", item.Path, item.Reason)
		}
		sections = append(sections, files.String())
	}
	body = strings.Join(sections, "\n\n") + "\n"
	return body, comments, posted, skipped
}

func skipReason(f finding.Finding, drop map[string]bool) string {
	if drop[f.ID] {
		return "dropped"
	}
	if f.Kind == finding.KindInvestigate {
		return "investigate"
	}
	return "not postable"
}

func DraftPreview(d store.Draft, drop map[string]bool, commentIDs map[string]int64) string {
	drop = reviewDrops(d, drop)
	body, comments, posted, skipped := GitHubReview(d, drop, commentIDs)
	var b strings.Builder
	fmt.Fprintf(&b, "Target: %s/%s#%d (head %s)\n", d.Owner, d.Repo, d.Number, shortSHA(d.HeadSHA))
	if d.HTMLURL != "" {
		fmt.Fprintf(&b, "URL: %s\n", d.HTMLURL)
	}
	b.WriteString("\nReview body:\n\n")
	b.WriteString(body)
	b.WriteString("\nInline comments:\n")
	if len(comments) == 0 {
		b.WriteString("\n(none)\n")
	} else {
		commentIndex := 0
		for _, f := range posted {
			if !postableInline(f) {
				continue
			}
			comment := comments[commentIndex]
			commentIndex++
			fmt.Fprintf(&b, "\n%s\n", githubLocation(f.Path, f.StartLine, f.EndLine))
			b.WriteString(comment.Body)
			b.WriteByte('\n')
		}
	}
	if len(d.Rechecks) > 0 {
		b.WriteString("\nThread replies:\n")
		anyReplies := false
		for _, recheck := range d.Rechecks {
			if recheck.Status == finding.RecheckResolved && commentIDs[recheck.ID] != 0 {
				fmt.Fprintf(&b, "- %s: %s\n", recheck.ID, recheck.Title)
				anyReplies = true
			}
		}
		if !anyReplies {
			b.WriteString("(none)\n")
		}
	}
	b.WriteString("\nNot posted:\n")
	if len(skipped) == 0 {
		b.WriteString("(none)\n")
	} else {
		for _, f := range skipped {
			fmt.Fprintf(&b, "- %s: %s", f.ID, skipReason(f, drop))
			if f.Kind == finding.KindInvestigate {
				fmt.Fprintf(&b, " [%s] %s:%d %s", f.Severity, f.Path, f.StartLine, f.Title)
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
