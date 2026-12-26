package main

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// The Hugging Face export has one record per comment, not per pull
// request. pr_source_commit is the base branch revision. pr_target_commit
// is the reviewed revision. The review pipeline computes their merge base.
type aacrRow struct {
	URL      string `json:"pr_url"`
	Source   string `json:"pr_source_commit"`
	Target   string `json:"pr_target_commit"`
	Language string `json:"project_main_language"`
	Path     string `json:"path"`
	Side     string `json:"side"`
	From     int    `json:"from_line"`
	To       int    `json:"to_line"`
	Note     string `json:"note"`
	Category string `json:"category"`
	Label    *int   `json:"label"`
}

var aacrPR = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([1-9][0-9]*)/?$`)

// Inspect the shape before typed decoding. A PR export may retain upstream
// metadata, including null or unrelated coordinates. A complete flat label
// and a second, substantive PR input in one record would lose data either way.
func isAACRRow(fields map[string]json.RawMessage) (bool, error) {
	has := func(key string) bool {
		v := fields[key]
		return len(v) != 0 && string(v) != "null" && string(v) != `""`
	}
	hasString := func(keys ...string) bool {
		for _, key := range keys {
			if v := fields[key]; len(v) > 2 && v[0] == '"' {
				return true
			}
		}
		return false
	}
	legacy := hasString("patch", "diff", "unified_diff") ||
		(hasString("base", "base_sha", "base_commit") && hasString("head", "head_sha", "head_commit"))
	for _, key := range []string{"ground_truth", "expected", "defects", "issues", "comments", "review_comments", "known_false", "false_positives"} {
		if list := fields[key]; len(list) > 0 && list[0] == '[' {
			legacy = true
			break
		}
	}
	if legacy {
		if has("pr_url") && has("pr_source_commit") && has("pr_target_commit") && has("path") &&
			has("side") && has("from_line") && has("to_line") && has("label") {
			return false, fmt.Errorf("ambiguous AACR record: both a PR sample and a flat comment")
		}
		return false, nil
	}
	return has("pr_url") || has("pr_source_commit") || has("pr_target_commit") || has("side") || has("from_line") || has("to_line"), nil
}

func (s *AACRSample) decodeRow(data []byte) error {
	var row aacrRow
	if err := json.Unmarshal(data, &row); err != nil {
		return err
	}
	parts := aacrPR.FindStringSubmatch(row.URL)
	if parts == nil || !filepath.IsLocal(parts[1]) || path.Clean(parts[1]) != parts[1] {
		return fmt.Errorf("invalid AACR pr_url %q", row.URL)
	}
	number, err := strconv.Atoi(parts[2])
	if err != nil || !commitID.MatchString(row.Source) || !commitID.MatchString(row.Target) {
		return fmt.Errorf("invalid AACR PR number or revisions for %s", row.URL)
	}
	if !strings.EqualFold(row.Side, "right") {
		return fmt.Errorf("AACR %s: expected right-side coordinates, got %q", row.URL, row.Side)
	}
	if row.Label == nil || (*row.Label != 0 && *row.Label != 1) {
		return fmt.Errorf("AACR %s: label must be 0 or 1", row.URL)
	}
	if cleanSlashPath(row.Path) == "" || row.From < 1 || row.To < row.From {
		return fmt.Errorf("AACR %s: invalid comment location", row.URL)
	}
	*s = AACRSample{
		ID: parts[1] + "#" + parts[2], Repo: parts[1], PRNumber: number,
		Base: strings.ToLower(row.Source), Head: strings.ToLower(row.Target), Language: row.Language, flat: true,
		Comments: []AACRComment{{
			Path: row.Path, StartLine: row.From, EndLine: row.To,
			Summary: row.Note, Kind: row.Category, FalsePositive: *row.Label == 0,
		}},
	}
	return nil
}

// Merge only flat rows for the same revision. Repeated IDs in the older
// per-PR format still identify independent samples and are disambiguated later.
func groupAACRRows(samples []AACRSample) []AACRSample {
	type revision struct{ id, base, head string }
	index := make(map[revision]int)
	out := make([]AACRSample, 0, len(samples))
	for _, sample := range samples {
		if sample.flat {
			key := revision{sample.ID, sample.Base, sample.Head}
			if i, ok := index[key]; ok {
				out[i].Comments = append(out[i].Comments, sample.Comments...)
				continue
			}
			index[key] = len(out)
		}
		out = append(out, sample)
	}
	return out
}

func selectAACRSample(samples []AACRSample, name string) ([]AACRSample, error) {
	if name == "" {
		return samples, nil
	}
	for _, s := range samples {
		if sanitize(s.ID) == name {
			return []AACRSample{s}, nil
		}
	}
	return nil, fmt.Errorf("no AACR sample named %q", name)
}
