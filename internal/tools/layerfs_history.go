package tools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (b layerfsBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	if b.RepoDir != "" {
		return b.worktreeBackend.GitLog(ctx, rel, n)
	}
	var out strings.Builder
	args := append(b.args("history", "/"+rel, false), "--limit", strconv.Itoa(min(1000, n)))
	err := b.pages(ctx, args, func(row layerRow) bool {
		subject, _, _ := strings.Cut(row.Message, "\n")
		if subject == "" {
			subject = row.Change
		}
		fmt.Fprintf(&out, "%.12s %s\n", row.Commit, strings.TrimSuffix(subject, "\r"))
		n--
		return n > 0 && out.Len() < b.cap()
	})
	if err != nil {
		b.fallback(ctx, err)
		return "", err
	}
	return out.String(), nil
}

func (b layerfsBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	if b.RepoDir != "" {
		return b.worktreeBackend.Blame(ctx, rel, start, end)
	}
	content, _, err := b.readHeadFile(ctx, rel)
	if err != nil {
		return "", err
	}
	lines := splitLines(content)
	var out strings.Builder
	for start <= end && out.Len() < b.cap() {
		var page struct {
			Ranges []struct {
				Start, End int
				Commit     string
			}
			Next    int `json:"next_line"`
			Partial bool
		}
		args := append(b.args("blame", "/"+rel, false), "--line", strconv.Itoa(start), "--limit", strconv.Itoa(min(2000, end-start+1)))
		if err := b.Snapshot.Client.Call(ctx, nil, &page, args...); err != nil {
			b.fallback(ctx, err)
			return "", err
		}
		next := start
		for _, r := range page.Ranges {
			if r.Commit == "" {
				r.Commit = "unknown"
			}
			for i := max(start, r.Start); i <= min(end, r.End, len(lines)); i++ {
				fmt.Fprintf(&out, "%.12s (LayerFS %d) %s\n", r.Commit, i, lines[i-1])
				next = i + 1
			}
		}
		if page.Partial {
			out.WriteString("[partial blame]\n")
		}
		if next <= start || (page.Next != 0 && page.Next != next) {
			err := errors.New("invalid layerfs blame ranges")
			b.fallback(ctx, err)
			return "", err
		}
		start = next
	}
	return out.String(), nil
}
