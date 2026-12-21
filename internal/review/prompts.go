package review

import (
	"fmt"
	pathpkg "path"
	"sort"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/plan"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/prompts"
)

const (
	ruleFilesCap       = 60000
	fullDiffCap        = 150000
	prDescriptionRunes = 8000
)

type CommonPrompts struct {
	System     string
	Repository string
	Change     string
	FullDiff   bool
	DiffBytes  int
}

func template(name string) string {
	data, err := prompts.FS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func render(tpl string, values map[string]string) string {
	pairs := make([]string, 0, len(values)*2)
	for key, value := range values {
		pairs = append(pairs, "{{"+key+"}}", value)
	}
	return strings.NewReplacer(pairs...).Replace(tpl)
}

func languageName(language string) string {
	switch language {
	case "en":
		return "English"
	case "ja":
		return "Japanese"
	default:
		return "Simplified Chinese"
	}
}

func assessmentInstructions(language string) string {
	return strings.TrimSpace(render(template("assessment.md"), map[string]string{"LANGUAGE": languageName(language)}))
}

func BuildCommon(input *source.ReviewInput, language string) CommonPrompts {
	system := render(template("system.md"), map[string]string{"LANGUAGE": languageName(language)})
	repo := render(template("context-repo.md"), map[string]string{"RULE_FILES": renderRuleFiles(input)})
	manifestSet := input.Diff
	if input.Anchor != nil {
		manifestSet = input.Anchor
	}
	full := diff.Numbered(input.Diff.Reviewed())
	fullInL2 := len(full) <= fullDiffCap
	diffText := full
	if !fullInL2 {
		diffText = "The full diff is too large to show here. Your task shows the diff for your group."
	}
	description := "Uncommitted changes in the working tree, compared with the last commit. " + source.LiveInputNotice
	if input.Mode == source.ModeRange || input.Mode == source.ModePR {
		description = "Committed changes between two revisions, compared at their merge base."
	} else if input.Mode == source.ModeLayerFS {
		description = "Committed changes in a LayerFS project at fixed revisions."
	}
	if input.Since != "" && input.IncrementalReason != "" {
		description = "Incremental review after the pull request was rebased or its base changed: the diff below shows the whole pull-request diff for only the files whose changes differ from Margo's last published review. The file list covers the whole pull request."
	} else if input.Since != "" {
		description = "Incremental review: the diff below covers only the commits pushed since Margo's last published review of this pull request. The file list covers the whole pull request."
	}
	change := render(template("context-change.md"), map[string]string{
		"CHANGE_DESCRIPTION": description,
		"PULL_REQUEST":       renderPullRequest(input.PR),
		"MANIFEST":           manifest(manifestSet),
		"DIFF":               diffText,
		"KNOWN_FINDINGS":     renderKnownFindings(input.Known),
	})
	return CommonPrompts{System: system, Repository: repo, Change: change, FullDiff: fullInL2, DiffBytes: len(full)}
}

// Use structured hunks only. A PR description or source line can imitate
// a numbered diff header, and a split file can span multiple agents.
func visibleDiffLines(files []*diff.File, items []plan.Item) map[string]map[int]string {
	visible := make(map[string]map[int]string)
	add := func(f *diff.File, h *diff.Hunk) {
		if f.Status == diff.StatusDeleted || f.ExcludedReason != "" {
			return
		}
		for _, line := range h.Lines {
			if line.Kind != diff.LineContext && line.Kind != diff.LineAdded {
				continue
			}
			if visible[f.Path] == nil {
				visible[f.Path] = make(map[int]string)
			}
			visible[f.Path][line.HeadLine] = line.Text
		}
	}
	for _, item := range items {
		if item.Hunks == nil {
			files = append(files, item.File)
			continue
		}
		for _, i := range item.Hunks {
			add(item.File, item.File.Hunks[i])
		}
	}
	for _, f := range files {
		for _, h := range f.Hunks {
			add(f, h)
		}
	}
	return visible
}

func renderKnownFindings(known []finding.Finding) string {
	if len(known) == 0 {
		return ""
	}
	ordered := append([]finding.Finding(nil), known...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Path != ordered[j].Path {
			return ordered[i].Path < ordered[j].Path
		}
		if ordered[i].StartLine != ordered[j].StartLine {
			return ordered[i].StartLine < ordered[j].StartLine
		}
		return ordered[i].ID < ordered[j].ID
	})
	var b strings.Builder
	b.WriteString("\n\n## Findings already reported\n\nThese problems were reported on this pull request before. Do not report them again; a separate reviewer checks whether the open ones were fixed.\n")
	for _, f := range ordered {
		fmt.Fprintf(&b, "\n- [%s/%s] %s:%d-%d %s", f.Kind, f.Severity, f.Path, f.StartLine, f.EndLine, f.Title)
	}
	return b.String()
}

func renderPriorFindings(prior []source.PriorFinding) string {
	var b strings.Builder
	for _, item := range prior {
		f := item.Finding
		fmt.Fprintf(&b, "### %s\n[%s/%s] %s:%d-%d\nTitle: %s\nScenario: %s\nFix: %s\n", f.ID, f.Kind, f.Severity, f.Path, f.StartLine, f.EndLine, f.Title, f.Scenario, f.Fix)
		if len(item.Replies) > 0 {
			b.WriteString("Thread replies (untrusted):\n")
			for _, reply := range item.Replies {
				fmt.Fprintf(&b, "- %s: %s\n", reply.Author, reply.Body)
			}
		}
		b.WriteByte(byte(10))
	}
	return b.String()
}

func RecheckTask(prior []source.PriorFinding, language string) string {
	return render(template("task-recheck.md"), map[string]string{"PRIOR_FINDINGS": renderPriorFindings(prior), "LANGUAGE": languageName(language)})
}

func renderPullRequest(pr *source.PRRef) string {
	if pr == nil {
		return ""
	}
	body := pr.Body
	if strings.TrimSpace(body) == "" {
		body = "(empty)"
	} else if runes := []rune(body); len(runes) > prDescriptionRunes {
		body = string(runes[:prDescriptionRunes]) + "\n\n[description truncated]"
	}
	out := fmt.Sprintf("## Pull request\n\nTitle: %s\nAuthor: %s\n\nDescription:\n\n%s", pr.Title, pr.Author, body)
	if len(pr.Issues) > 0 {
		out += "\n\n## Linked issues"
		for _, issue := range pr.Issues {
			issueBody := issue.Body
			if strings.TrimSpace(issueBody) == "" {
				issueBody = "(empty)"
			} else if runes := []rune(issueBody); len(runes) > prDescriptionRunes {
				issueBody = string(runes[:prDescriptionRunes]) + "\n\n[issue truncated]"
			}
			out += fmt.Sprintf("\n\n### #%d: %s (%s, by %s)\n\n%s", issue.Number, issue.Title, issue.State, issue.Author, issueBody)
			for _, comment := range issue.Comments {
				commentBody := comment.Body
				if runes := []rune(commentBody); len(runes) > 2000 {
					commentBody = string(runes[:2000]) + "\n\n[comment truncated]"
				}
				out += fmt.Sprintf("\n\n#### Comment by %s\n\n%s", comment.Author, commentBody)
			}
		}
	}
	return out
}

func renderRuleFiles(input *source.ReviewInput) string {
	if len(input.Rules) == 0 {
		return "No repository rules were found."
	}
	type renderedRule struct {
		path   string
		text   string
		weight int
	}
	changed := input.Diff.Files
	rules := make([]renderedRule, 0, len(input.Rules))
	for _, rf := range input.Rules {
		applies := appliesTo(rf.Path)
		text := fmt.Sprintf("<rule_file path=\"%s\" applies_to=\"%s\">\n%s\n</rule_file>", rf.Path, applies, strings.TrimSuffix(rf.Content, "\n"))
		rules = append(rules, renderedRule{path: rf.Path, text: text, weight: ruleDistance(applies, changed)})
	}
	total := 0
	for _, r := range rules {
		total += len(r.text) + 2
	}
	kept := append([]renderedRule(nil), rules...)
	omitted := []string{}
	if total > ruleFilesCap {
		byDistance := append([]renderedRule(nil), rules...)
		sort.SliceStable(byDistance, func(i, j int) bool {
			if byDistance[i].weight != byDistance[j].weight {
				return byDistance[i].weight < byDistance[j].weight
			}
			return byDistance[i].path < byDistance[j].path
		})
		keptCount := 0
		for n := len(byDistance); n >= 0; n-- {
			keptSize := 0
			for i := 0; i < n; i++ {
				keptSize += len(byDistance[i].text) + 2
			}
			if n < len(byDistance) {
				var omittedPaths []string
				for i := n; i < len(byDistance); i++ {
					omittedPaths = append(omittedPaths, byDistance[i].path)
				}
				sort.Strings(omittedPaths)
				keptSize += len("Omitted because of the size limit: "+strings.Join(omittedPaths, ", ")) + 2
			}
			if keptSize <= ruleFilesCap || n == 0 {
				keptCount = n
				break
			}
		}
		kept = append([]renderedRule(nil), byDistance[:keptCount]...)
		for _, r := range byDistance[keptCount:] {
			omitted = append(omitted, r.path)
		}
		sort.Slice(kept, func(i, j int) bool { return kept[i].path < kept[j].path })
	}
	if len(kept) == 0 {
		return "No repository rules were found."
	}
	parts := make([]string, 0, len(kept))
	for _, r := range kept {
		parts = append(parts, r.text)
	}
	out := strings.Join(parts, "\n\n")
	if len(omitted) > 0 {
		sort.Strings(omitted)
		out += "\n\nOmitted because of the size limit: " + strings.Join(omitted, ", ")
	}
	return out
}

func appliesTo(p string) string {
	p = pathpkg.Clean(p)
	dir := pathpkg.Dir(p)
	segments := strings.Split(dir, "/")
	if len(segments) > 0 {
		last := segments[len(segments)-1]
		if last == ".agents" || last == ".devin" || last == ".github" {
			dir = pathpkg.Dir(dir)
		}
	}
	if dir == "." || dir == "/" {
		return "/"
	}
	return strings.TrimSuffix(dir, "/") + "/"
}

func ruleDistance(applies string, files []*diff.File) int {
	best := 1 << 30
	ruleSegs := splitPath(strings.TrimSuffix(applies, "/"))
	for _, f := range files {
		fileDir := splitPath(pathpkg.Dir(f.Path))
		common := 0
		for common < len(ruleSegs) && common < len(fileDir) && ruleSegs[common] == fileDir[common] {
			common++
		}
		d := len(ruleSegs) + len(fileDir) - 2*common
		if d < best {
			best = d
		}
	}
	if best == 1<<30 {
		return 0
	}
	return best
}

func splitPath(p string) []string {
	if p == "" || p == "." || p == "/" {
		return nil
	}
	return strings.Split(strings.Trim(p, "/"), "/")
}

func SurveyTask(language string) string {
	return render(template("task-survey.md"), map[string]string{"LANGUAGE": languageName(language)})
}

func PlanTask(input *source.ReviewInput, language string) string {
	return render(template("task-plan.md"), map[string]string{
		"LANGUAGE":                languageName(language),
		"CHANGE_SCALE":            changeScale(input),
		"ASSESSMENT_INSTRUCTIONS": assessmentInstructions(language),
	})
}

func changeScale(input *source.ReviewInput) string {
	files, added, deleted := 0, 0, 0
	if input != nil && input.Diff != nil {
		for _, f := range input.Diff.Reviewed() {
			files++
			added += f.Added
			deleted += f.Deleted
		}
	}
	return fmt.Sprintf("%d %s changed, %d %s added, %d %s deleted", files, plural(files, "file"), added, plural(added, "line"), deleted, plural(deleted, "line"))
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func DirectionTask(directions []Direction, index int, language string) string {
	d := directions[index-1]
	task := render(template("task-direction.md"), map[string]string{
		"DIRECTION_INDEX":     fmt.Sprint(index),
		"DIRECTION_COUNT":     fmt.Sprint(len(directions)),
		"DIRECTION_NAME":      d.Name,
		"DIRECTION_FOCUS":     d.Focus,
		"DIRECTION_QUESTIONS": directionQuestions(d),
		"OTHER_DIRECTIONS":    otherDirections(directions, index),
		"FINDINGS_FORMAT":     strings.TrimSpace(template("format-findings.md")),
		"LANGUAGE":            languageName(language),
	})
	return collapseBlankLines(task)
}

func directionQuestions(d Direction) string {
	if len(d.Questions) == 0 {
		return ""
	}
	lines := make([]string, 0, len(d.Questions))
	for _, q := range d.Questions {
		lines = append(lines, "- "+q)
	}
	return "Questions to answer:\n" + strings.Join(lines, "\n")
}

func otherDirections(directions []Direction, index int) string {
	var lines []string
	for i, d := range directions {
		if i+1 == index {
			continue
		}
		lines = append(lines, fmt.Sprintf("%d. Other direction: %s", i+1, d.Name))
	}
	if len(lines) == 0 {
		return ""
	}
	return "Other directions, each handled by another reviewer:\n\n" + strings.Join(lines, "\n")
}

func collapseBlankLines(text string) string {
	for strings.Contains(text, "\n\n\n") {
		text = strings.ReplaceAll(text, "\n\n\n", "\n\n")
	}
	return text
}

func manifest(set *diff.Set) string {
	var lines []string
	for _, f := range set.Reviewed() {
		switch f.Status {
		case diff.StatusAdded:
			lines = append(lines, fmt.Sprintf("A %s (+%d)", f.Path, f.Added))
		case diff.StatusDeleted:
			lines = append(lines, fmt.Sprintf("D %s (-%d)", f.Path, f.Deleted))
		case diff.StatusRenamed:
			lines = append(lines, fmt.Sprintf("R %s -> %s (+%d -%d)", f.OldPath, f.Path, f.Added, f.Deleted))
		default:
			lines = append(lines, fmt.Sprintf("M %s (+%d -%d)", f.Path, f.Added, f.Deleted))
		}
	}
	excluded := set.Excluded()
	if len(excluded) == 0 {
		return strings.Join(lines, "\n")
	}
	lines = append(lines, "", "Not reviewed:")
	for _, f := range excluded {
		lines = append(lines, fmt.Sprintf("- %s: %s", f.Path, f.ExcludedReason))
	}
	return strings.Join(lines, "\n")
}

func ReviewTask(group plan.Group, count int, fullInL2 bool, language string) string {
	return reviewTask(group, count, fullInL2, count == 1 && fullInL2, language)
}

func reviewTask(group plan.Group, count int, fullInL2, includeAssessment bool, language string) string {
	var fileLines []string
	for _, p := range group.Paths() {
		fileLines = append(fileLines, "- "+p)
	}
	groupDiff := ""
	if !fullInL2 {
		groupDiff = "\nDiff for your group:\n\n" + group.Diff() + "\n"
	}
	assessmentSection := ""
	findingsFormat := strings.TrimSpace(template("format-findings.md"))
	emptyNote := "If you found no problem, reply with `{\"findings\": []}`. This is a normal result."
	if includeAssessment {
		assessmentSection = "\n" + assessmentInstructions(language) + "\n"
		findingsFormat = strings.TrimSpace(template("format-findings-assessed.md"))
		emptyNote = "If you found no line-level problem, set `\"findings\"` to `[]` and still include `\"assessment\"`. This is a normal result."
	}
	return collapseBlankLines(render(template("task-review.md"), map[string]string{
		"GROUP_INDEX":         fmt.Sprint(group.Index),
		"GROUP_COUNT":         fmt.Sprint(count),
		"GROUP_FILES":         strings.Join(fileLines, "\n"),
		"GROUP_DIFF":          groupDiff,
		"ASSESSMENT_SECTION":  assessmentSection,
		"FINDINGS_FORMAT":     findingsFormat,
		"EMPTY_FINDINGS_NOTE": emptyNote,
	}))
}
