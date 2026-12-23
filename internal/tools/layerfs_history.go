package tools

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/agent"
)

func (b *layerfsBackend) GitLog(ctx context.Context, rel string, n int) (string, error) {
	if b.snap.GitDir != "" {
		return gitHistory(ctx, b.env, b.snap.HeadSHA, rel, "log", "--oneline", "--no-color", "-n", strconv.Itoa(n))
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
		return n > 0 && out.Len() < agent.ProgramOutputCap
	})
	if err != nil {
		b.shouldFallback(ctx, err, false)
		return "", err
	}
	return out.String(), nil
}

func (b *layerfsBackend) Blame(ctx context.Context, rel string, start, end int) (string, error) {
	if b.snap.GitDir != "" {
		return gitHistory(ctx, b.env, b.snap.HeadSHA, rel, "blame", "-L", fmt.Sprintf("%d,%d", start, end))
	}
	blob, err := b.ReadHead(ctx, rel)
	if err != nil {
		return "", err
	}
	if blob.Binary {
		return "", fmt.Errorf("read %s: binary file (%d bytes)", rel, blob.Size)
	}
	lines := splitLines(blob.Content)
	var out strings.Builder
	for start <= end && out.Len() < agent.ProgramOutputCap {
		var page struct {
			Ranges []struct {
				Start, End int
				Commit     string
			}
			Next    int `json:"next_line"`
			Partial bool
		}
		args := append(b.args("blame", "/"+rel, false), "--line", strconv.Itoa(start), "--limit", strconv.Itoa(min(2000, end-start+1)))
		if err := b.snap.Client.Call(ctx, nil, &page, args...); err != nil {
			b.shouldFallback(ctx, err, false)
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
			b.shouldFallback(ctx, err, false)
			return "", err
		}
		start = next
	}
	return out.String(), nil
}
