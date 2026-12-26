package review

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
)

var (
	surveyHeading       = regexp.MustCompile(`(?im)^[ \t#>*_-]*(?:[123][.)][ \t*_]*)?(facts|open[ \t]+questions?)[ \t*_]*(?:[:：][ \t*_]*|\r?$)`)
	danglingSurveyEnd   = regexp.MustCompile(`(?i)(?:[,(:]|\b(?:and|or|the|a|an|to|with|from|into|because|when|if|returns?))$`)
	errIncompleteSurvey = errors.New("survey final reply unusable after one completion attempt")
)

// Concise prose is a valid survey. Once the model starts the Facts section,
// expect the requested final section, even when the stream reported usage.
func incompleteSurvey(text string, zeroUsage bool) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	if strings.Contains(text, "\n") {
		matches := surveyHeading.FindAllStringSubmatchIndex(text, -1)
		if len(matches) > 0 {
			last := matches[len(matches)-1]
			if strings.EqualFold(text[last[2]:last[3]], "facts") || strings.TrimSpace(text[last[1]:]) == "" {
				return true
			}
		}
	}
	return zeroUsage && (strings.Count(text, "`")%2 != 0 || danglingSurveyEnd.MatchString(text))
}

const surveyCompletionTask = "The survey appears cut off. Reply once with the complete, concise plain-text survey in English, including Purpose, Facts, and Open questions. If there are no open questions, say so. Use only the evidence already gathered."

// The agent's normal Finish correction asks for JSON. Survey is free text,
// so give it one tool-free turn and keep the failed exchange out of handoff.
func runSurveyWithCompletion(ctx context.Context, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part) (agent.Result, error) {
	var lastUsage llm.Usage
	var offset int
	observer := cfg.Observer
	cfg.Observer = agent.ObserverFunc(func(ev agent.TurnEvent) {
		lastUsage = ev.Usage
		if observer != nil {
			ev.Turn += offset
			observer.OnTurn(ev)
		}
	})
	res, err := runAgent(ctx, client, cfg, initial)
	if err != nil || !incompleteSurvey(res.Text, lastUsage == (llm.Usage{})) {
		return res, err
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}

	offset = res.Stats.Turns
	if live := cfg.OnLiveEvent; live != nil {
		cfg.OnLiveEvent = func(ev agent.LiveEvent) {
			ev.Turn += offset
			live(ev)
		}
	}
	cfg.History = res.Messages
	cfg.Resume, cfg.OnCheckpoint = nil, nil
	cfg.MaxTurns, cfg.ToolChoice = 1, llm.ToolChoiceNone
	fixed, err := runAgent(ctx, client, cfg, []llm.Part{{Kind: llm.PartText, Text: surveyCompletionTask}})
	res.Usage.Add(fixed.Usage)
	res.Stats.Turns += fixed.Stats.Turns
	res.Stats.FormatRetries++
	res.Stats.StreamDrops += fixed.Stats.StreamDrops
	for tool, count := range fixed.Stats.ToolCalls {
		res.Stats.ToolCalls[tool] += count
	}
	if err != nil {
		// An empty or explicitly length-limited correction exhausts the
		// single turn. Preserve transport and cancellation errors as-is.
		if fixed.Stats.StopReason != agent.StopReasonTurns || ctx.Err() != nil {
			return res, err
		}
		err = fmt.Errorf("%w: %w", errIncompleteSurvey, err)
	} else if fixed.Text == res.Text || incompleteSurvey(fixed.Text, lastUsage == (llm.Usage{})) {
		err = errIncompleteSurvey
	}
	if err != nil {
		return res, &IncompleteRetryableError{FailedAgents: []string{"survey"}, Cause: err}
	}
	res.Text = fixed.Text
	res.Messages[len(res.Messages)-1] = fixed.Messages[len(fixed.Messages)-1]
	return res, nil
}
