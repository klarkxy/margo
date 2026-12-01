package review

import (
	"encoding/json"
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
	if language == "en" {
		return "English"
	}
	return "Simplified Chinese"
}

func BuildCommon(input *source.ReviewInput, language string) CommonPrompts {
	system := render(template("system.md"), map[string]string{"LANGUAGE": languageName(language)})
	repo := render(template("context-repo.md"), map[string]string{"RULE_FILES": renderRuleFiles(input)})
	full := diff.Numbered(input.Diff.Reviewed())
	fullInL2 := len(full) <= fullDiffCap
	diffText := full
	if !fullInL2 {
		diffText = "The full diff is too large to show here. Your task shows the diff for your group."
	}
	description := "Uncommitted changes in the working tree, compared with the last commit."
	if input.Mode == source.ModeRange || input.Mode == source.ModePR {
		description = "Committed changes between two revisions, compared at their merge base."
	}
	change := render(template("context-change.md"), map[string]string{
		"CHANGE_DESCRIPTION": description,
		"PULL_REQUEST":       renderPullRequest(input.PR),
		"MANIFEST":           manifest(input.Diff),
		"DIFF":               diffText,
	})
	return CommonPrompts{System: system, Repository: repo, Change: change, FullDiff: fullInL2}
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
	return fmt.Sprintf("## Pull request\n\nTitle: %s\nAuthor: %s\n\nDescription:\n\n%s", pr.Title, pr.Author, body)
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
	var fileLines []string
	for _, p := range group.Paths() {
		fileLines = append(fileLines, "- "+p)
	}
	groupDiff := ""
	if !fullInL2 {
		groupDiff = "\nDiff for your group:\n\n" + group.Diff() + "\n"
	}
	return render(template("task-review.md"), map[string]string{
		"GROUP_INDEX": fmt.Sprint(group.Index),
		"GROUP_COUNT": fmt.Sprint(count),
		"GROUP_FILES": strings.Join(fileLines, "\n"),
		"GROUP_DIFF":  groupDiff,
	})
}

func VerifyTask(candidates []finding.Candidate, language string) (string, error) {
	data, err := json.MarshalIndent(candidates, "", "  ")
	if err != nil {
		return "", err
	}
	return render(template("task-verify.md"), map[string]string{"CANDIDATES": string(data), "LANGUAGE": languageName(language)}), nil
}

func ForkVerifyTask(candidates []finding.Candidate, language string) (string, error) {
	type shortCandidate struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
	}
	short := make([]shortCandidate, 0, len(candidates))
	for _, c := range candidates {
		short = append(short, shortCandidate{ID: c.ID, Title: c.Title, Path: c.Path, StartLine: c.StartLine})
	}
	data, err := json.MarshalIndent(short, "", "  ")
	if err != nil {
		return "", err
	}
	return render(template("task-fork-verify.md"), map[string]string{"CANDIDATES": string(data), "LANGUAGE": languageName(language)}), nil
}
