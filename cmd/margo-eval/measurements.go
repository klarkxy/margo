package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/store"
)

const (
	gitInput   = "git"
	patchInput = "inline_patch"
)

// Both input paths time exactly the review. Preparing source snapshots,
// synthesizing commits and writing reports are outside the measurement.
func measureReview(ctx context.Context, c Case, model string, opts review.Options, patch string) (Report, error) {
	started := time.Now()
	result, err := review.Run(ctx, opts)
	r := buildReport(c, model, opts.Effort, opts.Plan, time.Since(started), result)
	r.Experiments = opts.Experiments
	if err != nil {
		r.Error = err.Error()
	}
	in := opts.Input
	r.ReviewedFiles = len(in.Diff.Reviewed())
	if patch != "" {
		// The declared refs may not exist, and the synthetic commits include
		// timestamps. Only the patch bytes describe the actual reviewed input.
		r.InputKind = patchInput
		r.PatchSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
		r.Base, r.Head = "", ""
	} else {
		r.InputKind = gitInput
		r.Base, r.Head, r.MergeBase = in.BaseTip, in.Head, in.MergeBase
	}
	return r, err
}

// Empty effort is a legitimate provider default, and {} is an explicit
// baseline. Neither can be inferred from an absent or null field.
type settingFields struct {
	Effort      *string             `json:"effort"`
	Experiments *review.Experiments `json:"experiments"`
}

func (f settingFields) missing() bool {
	return f.Effort == nil || f.Experiments == nil
}

// Preserve the distinction between an observed zero and an omitted or null
// counter. Legacy reports still load for non-strict diagnostics.
func (r *Report) UnmarshalJSON(data []byte) error {
	type plain Report
	var v plain
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*r = Report(v)
	var fields struct {
		settingFields
		ZeroUsageTurns *int `json:"zero_usage_turns"`
		Labels         []struct {
			Kind, Summary, Source *string
		} `json:"expected"`
		Duration  *int64 `json:"duration_ms"`
		Total     *int   `json:"total_tokens"`
		Expected  *int   `json:"total_expected"`
		Matched   *int   `json:"matched_expected"`
		Actual    *int   `json:"total_actual"`
		Negatives *int   `json:"known_false_total"`
		Filter    struct {
			Evaluated *int `json:"evaluated_count"`
			Kept      *int `json:"kept_count"`
		} `json:"filter_report"`
		Usage struct {
			Input     *int `json:"uncached_input"`
			Read      *int `json:"cache_read"`
			Write     *int `json:"cache_write"`
			Output    *int `json:"output"`
			Reasoning *int `json:"reasoning"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	r.missingSettings = fields.missing()
	for _, label := range fields.Labels {
		if label.Kind == nil || label.Summary == nil || label.Source == nil {
			r.missingLabels = true
			break
		}
	}
	u := fields.Usage
	r.missingCost = fields.ZeroUsageTurns == nil || fields.Duration == nil || u.Input == nil || u.Read == nil || u.Write == nil || u.Output == nil || u.Reasoning == nil
	r.missingCounts = fields.Expected == nil || fields.Matched == nil || fields.Actual == nil || fields.Negatives == nil
	if r.FilterReport != nil && r.FilterReport.Enabled && (fields.Filter.Evaluated == nil || fields.Filter.Kept == nil) {
		r.missingCounts = true
	}
	r.hasTokenTotal = fields.Total != nil
	return nil
}

func validSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (r Report) validateInput() error {
	switch r.InputKind {
	case gitInput:
		size := len(r.Head)
		if size != 40 && size != 64 || r.PatchSHA256 != "" {
			return fmt.Errorf("invalid Git input for %q", r.Case)
		}
		for _, id := range []string{r.Base, r.Head, r.MergeBase} {
			if len(id) != size || !commitID.MatchString(id) {
				return fmt.Errorf("expected resolved Git commits for %q", r.Case)
			}
		}
	case patchInput:
		if !validSHA256(r.PatchSHA256) || r.Base != "" || r.Head != "" || r.MergeBase != "" {
			return fmt.Errorf("invalid inline patch identity for %q", r.Case)
		}
	default:
		return fmt.Errorf("missing or unknown input kind for %q", r.Case)
	}
	// Compact studies omit the reference text. Require its digest before
	// comparing otherwise identical locations from separate exports.
	if (r.missingLabels || r.ExpectedSHA256 != "") && !validSHA256(r.ExpectedSHA256) {
		return fmt.Errorf("missing or invalid expected label identity for %q", r.Case)
	}
	seen := make(map[string]bool, len(r.Expected))
	for _, e := range r.Expected {
		id := strings.TrimSpace(e.ID)
		if id == "" || strings.TrimSpace(e.Path) == "" || e.StartLine < 1 || e.EndLine < e.StartLine {
			return fmt.Errorf("missing or invalid reference ID or location for %q", r.Case)
		}
		if seen[id] {
			return fmt.Errorf("duplicate reference ID %q in %q", id, r.Case)
		}
		seen[id] = true
	}
	if r.Coverage != store.CoverageComplete || r.ReviewedFiles <= 0 {
		return fmt.Errorf("no complete reviewed input for %q", r.Case)
	}
	return nil
}

func (r Report) validateMeasurements() error {
	u := llm.Usage(r.Usage)
	if r.missingCost || r.DurationMs < 0 || u.UncachedInput < 0 || u.CacheRead < 0 || u.CacheWrite < 0 || u.Output < 0 || u.Reasoning < 0 {
		return fmt.Errorf("missing or invalid cost measurements for %q", r.Case)
	}
	if r.Duration != "" {
		d, err := time.ParseDuration(r.Duration)
		if err != nil || d < 0 || d.Milliseconds() != r.DurationMs {
			return fmt.Errorf("inconsistent duration for %q", r.Case)
		}
	}
	if (r.hasTokenTotal || r.TotalTokens != 0) && r.TotalTokens != u.Total() {
		return fmt.Errorf("inconsistent token total for %q", r.Case)
	}
	if len(r.Agents) == 0 || u.Total() <= 0 {
		return fmt.Errorf("missing agent or usage measurements for %q", r.Case)
	}
	if u.UncachedInput+u.CacheRead+u.CacheWrite <= 0 {
		return fmt.Errorf("missing input usage for %q", r.Case)
	}
	rounds := r.Experiments.SearchCheckpointRounds
	if rounds < 0 {
		return fmt.Errorf("invalid search checkpoint threshold for %q", r.Case)
	}
	var survey, reviewer, filter bool
	for _, a := range r.Agents {
		// The reminder follows N tool rounds. A successful reviewer still
		// needs a subsequent turn to submit its final response.
		if a.Stats.SearchCheckpointFired && (rounds == 0 || a.Kind != "reviewer" || r.ReviewedFiles < 2 || a.Stats.Turns <= rounds) {
			return fmt.Errorf("search checkpoint inconsistent with run settings or turns for %q", r.Case)
		}
		switch a.Kind {
		case "survey":
			survey = true
		case "reviewer":
			reviewer = true
		case "filter":
			filter = true
		}
		if a.Kind == "" || a.Stats.Turns <= 0 {
			return fmt.Errorf("missing agent statistics for %q", r.Case)
		}
	}
	if !survey || !r.hasPlanner() || !reviewer {
		return fmt.Errorf("missing survey, planner or reviewer measurements for %q", r.Case)
	}
	f := r.FilterReport
	if !r.Experiments.ConservativeFilter {
		if filter || (f != nil && (f.Enabled || f.EvaluatedCount != 0)) {
			return fmt.Errorf("unexpected filter execution for %q", r.Case)
		}
		return nil
	}
	if f == nil || !f.Enabled || filter != (f.EvaluatedCount > 0 && !f.ShortCircuited) {
		return fmt.Errorf("filter execution does not match experiment for %q", r.Case)
	}
	if f.KeptCount != r.TotalActual || f.EvaluatedCount != f.KeptCount+len(f.Removed) {
		return fmt.Errorf("inconsistent filter counts for %q", r.Case)
	}
	return nil
}

// A finding can occur in only one partition. Multiple findings may hit
// the same negative label, but each still contributes to total_actual.
func (r Report) findingIDs() (map[string]bool, error) {
	ids := make(map[string]bool)
	add := func(id string) error {
		if strings.TrimSpace(id) == "" || ids[id] {
			return fmt.Errorf("missing or repeated finding ID in %q", r.Case)
		}
		ids[id] = true
		return nil
	}
	for _, e := range r.Expected {
		if e.Matched != nil {
			if err := add(e.Matched.ID); err != nil {
				return nil, err
			}
		}
	}
	matches := len(ids)
	for _, hit := range r.KnownFalseHits {
		if strings.TrimSpace(hit.KnownID) == "" {
			return nil, fmt.Errorf("missing known negative ID in %q", r.Case)
		}
		if err := add(hit.ActualID); err != nil {
			return nil, err
		}
	}
	for _, a := range r.UnmatchedActual {
		if err := add(a.ID); err != nil {
			return nil, err
		}
	}
	if r.missingCounts || r.TotalExpected != len(r.Expected) || r.MatchedExpected != matches ||
		r.TotalActual != len(ids) || distinctKnownFalseHits(r.KnownFalseHits) > r.KnownFalseTotal {
		return nil, fmt.Errorf("invalid match counts for %q", r.Case)
	}
	return ids, nil
}

func (r Report) hasPlannerVerdict() bool {
	return r.Coverage == store.CoverageComplete && strings.TrimSpace(r.Verdict) != "" && !r.incomplete() && r.hasPlanner()
}

func (r Report) hasPlanner() bool {
	for _, a := range r.Agents {
		if a.Kind == "planner" && !a.Failed && !a.Stats.Failed && a.Error == "" && a.Stats.Turns > 0 {
			return true
		}
	}
	return false
}
