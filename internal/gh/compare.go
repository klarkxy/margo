package gh

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

type CompareFile struct {
	SHA              string `json:"sha"`
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
	Patch            string `json:"patch"`
}

type CompareResult struct {
	Status       string
	AheadBy      int
	BehindBy     int
	TotalCommits int
	BaseSHA      string
	MergeBaseSHA string
	Files        []CompareFile
}

func validCompareRef(ref string) bool {
	if ref == "" || strings.Contains(ref, "...") || strings.ContainsAny(ref, "/\\?#") {
		return false
	}
	return strings.IndexFunc(ref, unicode.IsSpace) < 0
}

// CompareCommits fetches GitHub's three-dot commit comparison (merge-base(base, head)..head).
// Passing per_page=1 minimizes commit payload size while still returning the complete page-1
// file list (up to GitHub's 300-file compare limit) and merge_base_commit metadata.
func (c *Client) CompareCommits(ctx context.Context, owner, repo, base, head string) (CompareResult, error) {
	if strings.TrimSpace(owner) == "" || strings.TrimSpace(repo) == "" {
		return CompareResult{}, fmt.Errorf("compare commits: owner and repo are required")
	}
	if !validCompareRef(base) || !validCompareRef(head) {
		return CompareResult{}, fmt.Errorf("compare commits: invalid base or head ref")
	}
	path := fmt.Sprintf("/repos/%s/%s/compare/%s...%s?per_page=1",
		url.PathEscape(owner), url.PathEscape(repo),
		url.PathEscape(base), url.PathEscape(head),
	)
	var payload struct {
		Status       string `json:"status"`
		AheadBy      int    `json:"ahead_by"`
		BehindBy     int    `json:"behind_by"`
		TotalCommits int    `json:"total_commits"`
		BaseCommit   struct {
			SHA string `json:"sha"`
		} `json:"base_commit"`
		MergeBaseCommit struct {
			SHA string `json:"sha"`
		} `json:"merge_base_commit"`
		Files []CompareFile `json:"files"`
	}
	if err := c.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return CompareResult{}, err
	}
	if payload.Status == "" || payload.MergeBaseCommit.SHA == "" || payload.Files == nil {
		return CompareResult{}, fmt.Errorf("%w: incomplete compare response", ErrResponseDecode)
	}
	for _, f := range payload.Files {
		if f.Filename == "" {
			return CompareResult{}, fmt.Errorf("%w: compare file missing filename", ErrResponseDecode)
		}
		if (f.Status == "renamed" || f.Status == "copied") && f.PreviousFilename == "" {
			return CompareResult{}, fmt.Errorf("%w: compare %s file missing previous_filename", ErrResponseDecode, f.Status)
		}
	}
	return CompareResult{
		Status:       payload.Status,
		AheadBy:      payload.AheadBy,
		BehindBy:     payload.BehindBy,
		TotalCommits: payload.TotalCommits,
		BaseSHA:      payload.BaseCommit.SHA,
		MergeBaseSHA: payload.MergeBaseCommit.SHA,
		Files:        payload.Files,
	}, nil
}
