package review

import (
	"context"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/gitx"
)

// A newer head alone says nothing about the code cited as the fix.
func targetLineChanged(ctx context.Context, opts Options, path string, line int) (bool, error) {
	if line < 1 {
		return false, nil
	}
	old, head := strings.TrimSpace(opts.OriginalHead), strings.TrimSpace(opts.Input.Head)
	if old == "" || head == "" || strings.EqualFold(old, head) {
		return false, nil
	}
	cmd, err := gitx.Command(ctx, opts.Input.RepoDir, "diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "-U0", "--end-of-options", old, head, "--", ":(literal)"+path)
	if err != nil {
		return false, err
	}
	patch, err := cmd.Output()
	if err != nil {
		return false, err
	}
	set, err := diff.Parse(patch)
	if err != nil {
		return false, err
	}
	for _, file := range set.Files {
		if file.Path != path {
			continue
		}
		for _, h := range file.Hunks {
			// A deletion has no added line. Its surviving neighbors mark the boundary.
			if h.HeadCount == 0 && h.BaseCount > 0 && (line == h.HeadStart || line == h.HeadStart+1) {
				return true, nil
			}
			for _, change := range h.Lines {
				if change.Kind == diff.LineAdded && change.HeadLine == line {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
