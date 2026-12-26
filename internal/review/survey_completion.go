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
	surveyHeading       = regexp.MustCompile(`(?im)^[ \t#>*_-]*(?:[123][.)][ \t*_]*)?(facts|open[ \t]+questions?)[ \t*_]*(?:[:：—–(（]|-(?:[ \t]|\r?$)|\r?$)`)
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
	facts, questions := false, -1
	for _, heading := range surveyHeading.FindAllStringSubmatchIndex(text, -1) {
		if strings.EqualFold(text[heading[2]:heading[3]], "facts") {
			facts = true
			continue
		}
		// The last questions heading starts the final answer. A subsequent
		// bullet labelled "Facts:" belongs to that answer.
		questions = heading[1]
	}
	if questions >= 0 {
		if !strings.ContainsFunc(text[questions:], unicode.IsLetter) {
			return true
		}
	} else if facts && strings.Contains(text, "\n") {
		return true
	}
	return zeroUsage && (strings.Count(text, "`")%2 != 0 || danglingSurveyEnd.MatchString(text))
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
