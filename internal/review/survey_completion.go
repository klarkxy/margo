package review

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

var (
	surveyHeading       = regexp.MustCompile(`(?i)^[ \t#*_-]*(?:[123][.)][ \t*_]*)?(facts|open[ \t]+questions?)[ \t*_]*(?:[:：—–(（]|-(?:[ \t]|$)|(?:[ \t]+#+)?$)`)
	danglingSurveyEnd   = regexp.MustCompile(`(?i)(?:[,(:]|(?:^|\s)a|\b(?:and|or|the|an|to|with|from|into|because|when|if|returns?))$`)
	errIncompleteSurvey = errors.New("survey could not be completed within its limits")
)

// Concise prose is a valid survey. In a structured reply, Open questions
// ends the outline. Its bullets can themselves start with labels like Facts.
func incompleteSurvey(text string, zeroUsage bool) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	facts, questions, answered := false, false, false
	var questionLevel, ticks int
	var fence string
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		// Headings in fenced evidence or block quotes are not part of the
		// survey outline. A quoted answer to a real heading still counts.
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line[len(fence):], fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			fence = line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
			continue
		}
		if zeroUsage {
			ticks = surveyCodeSpan(line, ticks)
		}
		// A peer or parent heading ends the answer. Bullets, quoted
		// labels and issue references such as #123 are not headings.
		level := len(line) - len(strings.TrimLeft(line, "#"))
		if level > 6 || level < len(line) && line[level] != ' ' && line[level] != '\t' {
			level = 0
		}
		if level > 0 && level <= questionLevel {
			questionLevel = 0
		}
		if heading := surveyHeading.FindStringSubmatchIndex(line); heading != nil {
			if strings.EqualFold(line[heading[2]:heading[3]], "facts") {
				facts = true
				// In a plain numbered outline, a new Facts section also
				// ends the answer. Keep labels within list items as prose.
				if level == 0 && !strings.HasPrefix(line, "- ") && !strings.HasPrefix(line, "* ") {
					questionLevel = 0
				}
			} else {
				questions = true
				answered = strings.ContainsFunc(line[heading[1]:], unicode.IsLetter)
				questionLevel = level
				if questionLevel == 0 {
					questionLevel = 6 // Any Markdown heading ends a plain label.
				}
				continue
			}
		}
		// A subsection label alone is not an answer.
		if questionLevel > 0 && !answered && level == 0 {
			answered = strings.ContainsFunc(line, unicode.IsLetter)
		}
	}
	if questions && !answered || !questions && facts && strings.Contains(text, "\n") {
		return true
	}
	return zeroUsage && (fence != "" || ticks != 0 || danglingSurveyEnd.MatchString(text))
}

// An inline code span closes with a run of the same length. Escapes
// apply only outside code. Fenced lines never reach this scan.
func surveyCodeSpan(line string, open int) int {
	for i := 0; i < len(line); {
		switch {
		case line[i] == '\\' && open == 0:
			i += 2
		case line[i] == '`':
			start := i
			for i < len(line) && line[i] == '`' {
				i++
			}
			if open == 0 {
				open = i - start
			} else if open == i-start {
				open = 0
			}
		default:
			i++
		}
	}
	return open
}

const surveyCompletionTask = "The survey appears cut off. Reply once with the complete, concise plain-text survey in English, including Purpose, Facts, and Open questions. If there are no open questions, say so. Use only the evidence already gathered."

func runSurveyWithCompletion(ctx context.Context, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part) (agent.Result, error) {
	cfg.TextCompletion = &agent.TextCompletion{
		Prompt: surveyCompletionTask,
		Incomplete: func(text string, usage llm.Usage) bool {
			return incompleteSurvey(text, usage == (llm.Usage{}))
		},
	}
	res, err := runAgent(ctx, client, cfg, initial)
	if errors.Is(err, agent.ErrIncompleteText) {
		return res, &IncompleteRetryableError{FailedAgents: []string{"survey"}, Cause: errIncompleteSurvey}
	}
	return res, err
}
