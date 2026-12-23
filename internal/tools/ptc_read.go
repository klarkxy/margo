package tools

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
)

// ReadJSON returns items in request or search order. An empty items array is
// conclusive only when truncated is false. Paths are repository-relative and
// versions are head, base or local (installed dependency). Line numbers are
// one-based. Resume grep with offset=next_offset and ranges with start_line=
// next_start_line. Without a cursor, narrow the glob or range, or raise the
// git_log max when more commits are needed. Policy failures return no data.
func (t simpleTool) ReadJSON(ctx context.Context, args json.RawMessage, limit int) (json.RawMessage, error) {
	env := t.env
	if limit > 0 {
		env.OutputCap = min(env.cap(), limit)
	}
	if t.name != "read_diff" && env.Snapshot == nil && env.RepoDir == "" {
		return nil, errors.New("missing repository")
	}
	if err := env.Snapshot.Err(); err != nil {
		return nil, err
	}
	var data json.RawMessage
	var err error
	switch t.name {
	case "grep", "find_files":
		data, err = env.searchJSON(ctx, t.name, args)
	case "file_stats", "git_log", "blame":
		data, err = env.metadataJSON(ctx, t.name, args)
	case "read_file", "read_base_file", "read_files":
		data, err = env.filesJSON(ctx, t.name, args)
	case "read_diff":
		data, err = env.readDiffJSON(ctx, args)
	default:
		return nil, errors.New("unsupported read")
	}
	if failure := env.Snapshot.Err(); failure != nil {
		return nil, failure
	}
	return data, err
}

// Text contains contiguous source lines joined with LF, without native display
// markers. Outline text is sparse and its line numbers are in Lines. Next is
// the first unread line. A clipped line has no column continuation.
type readBlock struct {
	OK        bool    `json:"ok"`
	Path      string  `json:"path"`
	Version   string  `json:"version"`
	Kind      string  `json:"kind,omitempty"`
	Start     int     `json:"start_line,omitempty"`
	End       int     `json:"end_line,omitempty"`
	Total     int     `json:"total_lines"`
	Text      *string `json:"text,omitempty"`
	Lines     []int   `json:"lines,omitempty"`
	Truncated bool    `json:"truncated"`
	Clipped   bool    `json:"text_clipped,omitempty"`
	Next      int     `json:"next_start_line,omitempty"`
	Error     string  `json:"error,omitempty"`
}

func (env Env) filesJSON(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	var batch batchRangeArgs
	if name == "read_files" {
		if err := json.Unmarshal(raw, &batch); err != nil {
			return nil, err
		}
	} else {
		a, err := decodeRange(raw)
		if err != nil {
			return nil, err
		}
		batch.Files = []batchRangeItem{{Path: a.Path, StartLine: a.StartLine, EndLine: a.EndLine, Outline: a.Outline, Base: name == "read_base_file"}}
	}
	items, outcomes, err := env.prepareFiles(ctx, batch)
	if err != nil {
		return nil, err
	}
	page := struct {
		Items     []readBlock `json:"items"`
		Truncated bool        `json:"truncated"`
	}{Items: make([]readBlock, len(items))}
	for i, item := range items {
		b := &page.Items[i]
		b.Path, b.Version = item.rel, "head"
		if item.raw.Base {
			b.Version = "base"
		} else if blob, ok := env.cache.getHead(item.rel); ok {
			if blob.Local {
				b.Version = "local"
			} else if blob.FromBase {
				b.Version = "base"
			}
		}
		if outcomes[i].err != nil {
			b.Error = "read_failed"
			continue
		}
		p := outcomes[i].prepared
		b.OK, b.Kind, b.Start, b.Total, b.Text = true, "source", p.lo, len(p.lines), new(string)
		if p.outline {
			b.Kind = "outline"
		}
		b.End = p.hi
		if p.limited {
			b.Truncated = true
			b.Next = p.hi + 1
		}
	}
	envelope, _ := json.Marshal(page)
	remaining := env.cap() - len(envelope)
	for i, o := range outcomes {
		if o.err != nil {
			continue
		}
		b := &page.Items[i]
		before, _ := json.Marshal(b)
		b.fill(ctx, o.prepared, remaining/(len(items)-i))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		after, _ := json.Marshal(b)
		remaining -= len(after) - len(before)
		page.Truncated = page.Truncated || b.Truncated
	}
	data, err := json.Marshal(page)
	if len(data) > env.cap() {
		return nil, agent.ErrReadBudget
	}
	return data, err
}

func (b *readBlock) fill(ctx context.Context, p preparedRead, budget int) {
	var numbers iter.Seq[int] = func(yield func(int) bool) {
		for n := p.lo; n <= p.hi; n++ {
			if !yield(n) {
				return
			}
		}
	}
	if p.outline {
		numbers = func(yield func(int) bool) {
			for n := range outlineLines(p.prefix, p.lines, p.lo, p.hi) {
				if !yield(n) {
					return
				}
			}
		}
	}
	var text strings.Builder
	shown := 0
	// Reserve room for a cursor, clipping flag and outline array delimiters.
	budget -= 70
	for n := range numbers {
		if ctx.Err() != nil {
			return
		}
		line := p.lines[n-1]
		end := 0
		for chars := 0; end < len(line) && chars < maxLineChars; chars++ {
			_, size := utf8.DecodeRuneInString(line[end:])
			end += size
		}
		encoded, _ := json.Marshal(line[:end])
		cost := len(encoded) - 2
		if shown > 0 {
			cost += 2
		}
		if p.outline {
			num, _ := json.Marshal(n)
			cost += len(num) + 1
		}
		if cost > budget && shown > 0 {
			b.Truncated, b.Next, b.End = true, n, n-1
			break
		}
		if cost > budget {
			for end > 0 && cost > budget {
				end = trimIncompleteUTF8(line, end/2)
				encoded, _ = json.Marshal(line[:end])
				cost = len(encoded)
			}
		}
		if end < len(line) || !utf8.ValidString(line[:end]) {
			b.Clipped, b.Truncated = true, true
		}
		if shown > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(line[:end])
		shown++
		budget -= cost
		if p.outline {
			b.Lines = append(b.Lines, n)
		}
		if b.Clipped && n < p.hi {
			b.End, b.Next = n, n+1
			break
		}
	}
	*b.Text = text.String()
}
