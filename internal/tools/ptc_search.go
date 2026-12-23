package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/agent"
)

func (env Env) queryFiles(ctx context.Context, raw json.RawMessage) ([]string, *depWalkResult, error) {
	a, err := parseFindArgs(raw)
	if err != nil {
		return nil, nil, err
	}
	return env.queryFilesParsed(ctx, a)
}

func (env Env) queryFilesParsed(ctx context.Context, a findArgs) ([]string, *depWalkResult, error) {
	if a.Base {
		lines, err := env.queryBaseFiles(ctx, a.Glob)
		return lines, nil, err
	}
	env = env.withSensitivePaths()
	if env.localDependencyGlob(a.Glob) {
		res, err := env.dependencyFiles(ctx, a.Glob)
		return nil, &res, err
	}
	lines, err := env.backend().FindFiles(ctx, a.Glob)
	if err != nil {
		return nil, nil, err
	}
	lines = env.filterAllowedPaths(lines)
	sort.Strings(lines)
	return lines, nil, ctx.Err()
}

type grepResult struct {
	units    []grepUnit
	counts   []pathCount
	notes    []string
	versions map[string]string
	hit      bool
}

func (env Env) queryGrep(ctx context.Context, o grepOptions, notes []string, native bool) (grepResult, error) {
	env = env.withSensitivePaths()
	var matches []GrepMatch
	var err error
	if o.base {
		baseRev := env.baseRevision()
		if baseRev == "" {
			return grepResult{}, fmt.Errorf("no base version is available")
		}
		cleanGlob, gerr := env.normalizeBaseGlob(o.glob, true)
		if gerr != nil {
			return grepResult{}, gerr
		}
		matches, err = env.backend().GrepBase(ctx, GrepRequest{Pattern: o.pattern, Glob: cleanGlob, IgnoreCase: o.ignoreCase, Context: o.context, Mode: o.mode})
		if err != nil {
			return grepResult{}, err
		}
		if native {
			notes = prependBaseGrepNotes(baseRev, notes)
		}
	} else {
		if env.localDependencyGlob(o.glob) {
			return env.queryDependencyGrep(ctx, o, notes, native)
		}
		matches, err = env.backend().Grep(ctx, GrepRequest{Pattern: o.pattern, Glob: o.glob, IgnoreCase: o.ignoreCase, Context: o.context, Mode: o.mode})
		if err != nil {
			return grepResult{}, err
		}
	}
	var entries []grepEntry
	counts := map[string]int{}
	var matchRe = compileGrepRegex(o.pattern, o.ignoreCase)
	for _, m := range matches {
		if err := ctx.Err(); err != nil {
			return grepResult{}, err
		}
		if env.deniedPath(m.Path) {
			continue
		}
		if o.mode == "content" {
			if m.Binary {
				m.Text = "[binary file matches]"
			}
			col, matchLen := m.Column, 0
			if m.IsHit && !m.Binary {
				col, matchLen = locateGrepMatch(matchRe, m.Text, col)
			}
			entries = append(entries, grepEntry{path: m.Path, line: m.Line, column: col, matchLen: matchLen, text: m.Text, binary: m.Binary, match: m.IsHit})
		} else if m.IsHit {
			counts[m.Path] += max(1, m.Count)
		}
	}
	r := grepResult{notes: notes}
	if o.mode == "content" {
		r.units = buildGrepUnits(entries, o.context)
	} else {
		for path, count := range counts {
			r.counts = append(r.counts, pathCount{path, count})
		}
		sort.Slice(r.counts, func(i, j int) bool { return r.counts[i].path < r.counts[j].path })
	}
	return r, ctx.Err()
}

func (r grepResult) render(o grepOptions, limit int) string {
	switch o.mode {
	case "files":
		files := make([]string, len(r.counts))
		for i, c := range r.counts {
			files[i] = c.path
		}
		return renderGrepFiles(o, files, r.notes, limit)
	case "count":
		return renderGrepCount(o, r.counts, r.notes, limit)
	default:
		return renderGrepContent(o, r.units, r.notes, limit)
	}
}

type searchContext struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

type searchItem struct {
	Path           string          `json:"path"`
	Version        string          `json:"version"`
	Kind           string          `json:"kind"`
	Line           int             `json:"line,omitempty"`
	Text           *string         `json:"text,omitempty"`
	Count          int             `json:"count,omitempty"`
	Context        []searchContext `json:"context,omitempty"`
	TextClipped    bool            `json:"text_clipped,omitempty"`
	ContextClipped bool            `json:"context_clipped,omitempty"`
	matchOffset    int
	matchLen       int
}

type searchMeta struct {
	side     string
	revision string
}

type searchPage struct {
	Side       string            `json:"side,omitempty"`
	Revision   string            `json:"revision,omitempty"`
	Items      []json.RawMessage `json:"items"`
	Truncated  bool              `json:"truncated"`
	NextOffset int               `json:"next_offset,omitempty"`
}

func (env Env) searchJSON(ctx context.Context, name string, raw json.RawMessage) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	env = env.withSensitivePaths()
	switch name {
	case "find_files":
		q, err := parseFindArgs(raw)
		if err != nil {
			return nil, err
		}
		paths, deps, err := env.queryFilesParsed(ctx, q)
		if err != nil {
			return nil, err
		}
		total := len(paths)
		if deps != nil {
			total = len(deps.files)
		}
		version := "head"
		var meta searchMeta
		if q.Base {
			version = "base"
			meta = searchMeta{side: "base", revision: env.baseRevision()}
		}
		return searchPageJSON(ctx, env.cap(), 0, total, total, false, deps != nil && deps.hit, meta, func(i int) searchItem {
			if deps != nil {
				f := deps.files[i]
				return searchItem{Path: f.path, Version: deps.version(f), Kind: "file"}
			}
			return searchItem{Path: paths[i], Version: version, Kind: "file"}
		})
	case "grep":
		o, notes, err := parseGrepArgs(raw)
		if err != nil {
			return nil, err
		}
		r, err := env.queryGrep(ctx, o, notes, false)
		if err != nil {
			return nil, err
		}
		total := len(r.units)
		if o.mode != "content" {
			total = len(r.counts)
		}
		version := "head"
		var meta searchMeta
		if o.base {
			version = "base"
			meta = searchMeta{side: "base", revision: env.baseRevision()}
		}
		return searchPageJSON(ctx, env.cap(), o.offset, o.maxResults, total, true, r.hit, meta, func(i int) searchItem {
			item := searchItem{Version: version, Kind: "match"}
			if o.mode == "content" {
				u := r.units[i]
				item.Path, item.Line = u.path, u.line
				for _, e := range u.entries {
					if e.binary {
						item.Kind = "binary"
						item.Line = 0
					} else if e.match {
						item.Text = &e.text
						if e.column > 0 {
							item.matchOffset = e.column - 1
							item.matchLen = e.matchLen
						}
					} else {
						item.Context = append(item.Context, searchContext{e.line, e.text})
					}
				}
			} else {
				c := r.counts[i]
				item.Path, item.Kind = c.path, "file"
				if o.mode == "count" {
					item.Kind, item.Count = "count", c.count
				}
			}
			if v := r.versions[item.Path]; v != "" {
				item.Version = v
			}
			return item
		})
	default:
		return nil, fmt.Errorf("unknown search tool %q", name)
	}
}

// Count encoded bytes, including escaping, commas and the continuation field.
func searchPageJSON(ctx context.Context, limit, offset, maxResults, total int, pageable, incomplete bool, meta searchMeta, at func(int) searchItem) (json.RawMessage, error) {
	page := searchPage{Side: meta.side, Revision: meta.revision, Items: []json.RawMessage{}, Truncated: incomplete}
	used := 0
	for i := offset; i < total && i-offset < maxResults; i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		header := searchPage{Side: meta.side, Revision: meta.revision, Items: []json.RawMessage{}, Truncated: incomplete || i+1 < total}
		if pageable && i+1 < total {
			header.NextOffset = i + 1
		}
		envelope, _ := json.Marshal(header)
		budget := limit - len(envelope) - used
		item := at(i)
		data, _ := json.Marshal(item)
		if len(data) > budget {
			if len(page.Items) > 0 {
				break
			}
			if len(item.Context) > 0 {
				item.Context = nil
				item.ContextClipped = true
				data, _ = json.Marshal(item)
			}
			if len(data) > budget && item.Text != nil {
				text := *item.Text
				item.TextClipped = true
				if item.matchOffset > 0 {
					_, data = clipCenteredJSONText(item, text, budget)
				} else {
					lo, hi := 0, min(len(text), max(0, budget))
					for lo < hi {
						mid := (lo + hi + 1) / 2
						*item.Text = text[:mid]
						trial, _ := json.Marshal(item)
						if len(trial) <= budget {
							lo = mid
						} else {
							hi = mid - 1
						}
					}
					for lo > 0 && lo < len(text) && !utf8.RuneStart(text[lo]) {
						lo--
					}
					*item.Text = text[:lo]
					data, _ = json.Marshal(item)
				}
			}
			if len(data) > budget {
				return nil, agent.ErrReadBudget
			}
			incomplete = true
		}
		page.Items = append(page.Items, data)
		used += len(data) + 1
		page.NextOffset = header.NextOffset
		page.Truncated = incomplete || header.Truncated
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(page)
	if len(data) > limit {
		return nil, agent.ErrReadBudget
	}
	return data, err
}
