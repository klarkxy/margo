package source

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/klarkxy/margo/internal/diff"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/tools"
)

var layerName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)

func prepareExternal(ctx context.Context, o Options) (*ReviewInput, func(), error) {
	store, project, _ := strings.Cut(o.LayerFSProject, "/")
	if !layerName.MatchString(store) || !layerName.MatchString(project) || o.RepoDir != "" || (o.Head != "" && (o.LayerFSBranch != "" || o.Base == "")) || (o.Head == "" && o.LayerFSBranch == "") {
		return nil, nil, errors.New("expected <store>/<project> and either --layerfs-branch or --base with --head")
	}
	for _, ref := range []string{o.Head, o.Base, o.LayerFSBranch} {
		if ref != "" && !layerName.MatchString(ref) {
			return nil, nil, errors.New("invalid LayerFS reference")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, o.LayerFS.SyncDuration())
	defer cancel()
	c, err := layerfs.OpenExisting(o.LayerFS, o.LayerFSRoot)
	if err != nil {
		return nil, nil, err
	}
	if err = c.ProbeStrict(ctx); err != nil {
		return nil, nil, err
	}
	in, err := externalDiff(ctx, c, c.Root(), o)
	if err != nil {
		return nil, nil, err
	}
	return in, func() {}, nil
}

type layerChange struct {
	Path, Change, Type string
	NoText             string `json:"no_text"`
	Omitted            bool   `json:"hunks_omitted"`
	Hunks              []struct{ Op, Text string }
}

// The v2 cursor pins both commits. Use those IDs for all subsequent tool reads.
func externalDiff(ctx context.Context, c layerfs.Caller, root string, o Options) (*ReviewInput, error) {
	branch, ref := o.LayerFSBranch, o.Head
	if branch != "" {
		ref = branch
	} else {
		branch = "main"
	}
	args := []string{"commit", "diff", o.LayerFSProject, ref, "--detail", "--with", "patch"}
	if o.Base != "" {
		args = append(args, "--from", o.Base)
	}
	in := &ReviewInput{Mode: ModeLayerFS, Diff: &diff.Set{}}
	seen := map[string]bool{}
	for cursor := ""; ; {
		var page struct {
			From, To string
			Items    []layerChange
			Next     string `json:"next_cursor"`
		}
		call := args
		if cursor != "" {
			call = append(call, "--cursor", cursor)
		}
		if err := c.Call(ctx, nil, &page, call...); err != nil {
			return nil, err
		}
		if page.Items == nil || !layerName.MatchString(page.To) || (page.From != "" && !layerName.MatchString(page.From)) || (page.From == "" && o.Base != "") || (cursor != "" && (page.From != in.Base || page.To != in.Head)) {
			return nil, errors.New("invalid LayerFS commit diff")
		}
		in.Base, in.MergeBase, in.Head = page.From, page.From, page.To
		for _, row := range page.Items {
			if row.Change == "mtime" || row.Change == "identity" || row.Type == "dir" {
				continue
			}
			f, err := row.file()
			if err != nil {
				return nil, err
			}
			in.Diff.Files = append(in.Diff.Files, f)
		}
		cursor = page.Next
		if cursor == "" {
			break
		}
		if seen[cursor] || len(seen) >= 1000 {
			return nil, errors.New("invalid LayerFS pagination")
		}
		seen[cursor] = true
	}
	in.Diff.Sort()
	generated := map[string]bool{}
	detectGeneratedFiles(ctx, "", "", in.Diff.Files, o.GeneratedGlobs, generated, nil)
	if err := excludeFiles(in.Diff, generated); err != nil {
		return nil, err
	}
	snap := &layerfs.Snapshot{Client: c, Project: o.LayerFSProject, Root: root, Base: branch, Head: branch, BaseSHA: in.Base, HeadSHA: in.Head, Backend: "layerfs-strict"}
	in.FS = tools.NewLayerFSBackend(snap, nil, "", in.SensitivePaths())
	return in, nil
}

func (row layerChange) file() (*diff.File, error) {
	rel := strings.TrimPrefix(row.Path, "/")
	f := &diff.File{Path: rel}
	switch row.Change {
	case "added":
		f.Status = diff.StatusAdded
	case "modified":
		f.Status = diff.StatusModified
	case "removed":
		f.Status = diff.StatusDeleted
	default:
		return nil, fmt.Errorf("unknown LayerFS change %q", row.Change)
	}
	if !tools.AllowedSnapshotPath(rel, nil) {
		f.ExcludedReason = sensitivePathReason
		return f, nil
	}
	if row.NoText == "binary" {
		f.Binary = true
		return f, nil
	}
	if row.Omitted || row.NoText != "" {
		f.ExcludedReason = diff.ExclusionSizeLimit
		return f, nil
	}
	h := &diff.Hunk{BaseStart: 1, HeadStart: 1}
	for _, l := range row.Hunks {
		if l.Op != " " && l.Op != "+" && l.Op != "-" {
			return nil, errors.New("invalid LayerFS patch operation")
		}
		line := diff.Line{Text: l.Text, Kind: diff.LineKind(l.Op[0])}
		if l.Op != "-" {
			h.HeadCount++
			line.HeadLine = h.HeadCount
		} else {
			f.Deleted++
		}
		if l.Op != "+" {
			h.BaseCount++
			line.BaseLine = h.BaseCount
		} else {
			f.Added++
		}
		h.Lines = append(h.Lines, line)
	}
	if len(h.Lines) > 0 {
		f.Hunks = []*diff.Hunk{h}
	}
	return f, nil
}
