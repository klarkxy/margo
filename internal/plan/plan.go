package plan

import (
	"path/filepath"
	"slices"
	"sort"

	"github.com/klarkxy/margo/internal/diff"
)

const DefaultGroupDiffBudget = 40000

type Item struct {
	File  *diff.File
	Hunks []int
}

type Group struct {
	Index int
	Items []Item
}

// Options controls deterministic grouping and budget enforcement.
type Options struct {
	Budget    int
	MaxBudget int
	MaxGroups int
	// Fits optionally validates a candidate group against the full rendered
	// prompt budget for the active group budget (for example, diff plus task
	// boilerplate and rules).
	Fits func(g Group, budget int) bool
}

func (g Group) Paths() []string {
	seen := map[string]bool{}
	var out []string
	for _, item := range g.Items {
		if !seen[item.File.Path] {
			seen[item.File.Path] = true
			out = append(out, item.File.Path)
		}
	}
	sort.Strings(out)
	return out
}

func (g Group) Diff() string {
	items := make([]diff.ItemRef, 0, len(g.Items))
	for _, item := range g.Items {
		items = append(items, diff.ItemRef{File: item.File, Hunks: item.Hunks})
	}
	return diff.NumberedItems(items)
}

func (g Group) Size() int {
	return len(g.Diff())
}

// CommentOnly reports whether every item in the group is a comment-only change.
func (g Group) CommentOnly() bool {
	if len(g.Items) == 0 {
		return false
	}
	for _, item := range g.Items {
		if !isItemCommentOnly(item) {
			return false
		}
	}
	return true
}

type unit struct {
	key   string
	dir   string
	files []*diff.File
	size  int
}

func Groups(files []*diff.File, budget int) []Group {
	return GroupsWithOptions(files, Options{Budget: budget})
}

func GroupsWithOptions(files []*diff.File, opts Options) []Group {
	budget := opts.Budget
	if budget <= 0 {
		budget = DefaultGroupDiffBudget
	}
	opts.Budget = budget
	if len(files) == 0 {
		return nil
	}

	sorted := append([]*diff.File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	units := makeUnits(sorted, opts)
	var groups []Group
	byDir := map[string][]unit{}
	var dirs []string
	for _, u := range units {
		if len(u.files) == 1 && !groupFits(Group{Items: []Item{{File: u.files[0]}}}, u.size, opts) {
			groups = append(groups, splitFile(u.files[0], opts)...)
			continue
		}
		if _, ok := byDir[u.dir]; !ok {
			dirs = append(dirs, u.dir)
		}
		byDir[u.dir] = append(byDir[u.dir], u)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		var current []unit
		size := 0
		flush := func() {
			if len(current) == 0 {
				return
			}
			groups = append(groups, groupFromUnits(current))
			current = nil
			size = 0
		}
		for _, u := range byDir[dir] {
			if len(current) > 0 {
				nextSize := size + 1 + u.size
				if nextSize > budget || (opts.Fits != nil && !opts.Fits(groupFromUnits(append(append([]unit(nil), current...), u)), budget)) {
					flush()
				}
			}
			if len(current) == 0 {
				size = u.size
			} else {
				size += 1 + u.size
			}
			current = append(current, u)
		}
		flush()
	}
	sort.SliceStable(groups, func(i, j int) bool { return firstPath(groups[i]) < firstPath(groups[j]) })
	merged := groups[:0]
	for _, g := range groups {
		if len(merged) > 0 {
			prev := &merged[len(merged)-1]
			prevSize := prev.Size()
			gSize := g.Size()
			if prevSize < budget/4 && gSize < budget/4 {
				candidate := Group{Items: mergeItems(prev.Items, g.Items)}
				if groupFits(candidate, candidate.Size(), opts) {
					prev.Items = candidate.Items
					continue
				}
			}
		}
		merged = append(merged, g)
	}
	return reindexGroups(merged)
}

func groupFits(g Group, renderedSize int, opts Options) bool {
	if renderedSize > opts.Budget {
		return false
	}
	if opts.Fits != nil && !opts.Fits(g, opts.Budget) {
		return false
	}
	return true
}

type cluster struct {
	ids  []int
	size int // exact rendered byte length of diff.Numbered for ids
}

func makeUnits(files []*diff.File, opts Options) []unit {
	analysis := analyzeFiles(files)
	clusters := make([]*cluster, len(files))
	for i := range files {
		clusters[i] = &cluster{ids: []int{i}, size: analysis.profiles[i].size}
	}

	buildGroup := func(ids []int) Group {
		items := make([]Item, len(ids))
		for i, id := range ids {
			items[i] = Item{File: files[id]}
		}
		return Group{Items: items}
	}

	for _, edge := range analysis.edges {
		if edge.score < mergeAffinityThreshold {
			break
		}
		x, y := clusters[edge.left], clusters[edge.right]
		if x == y {
			continue
		}
		combinedSize := x.size + 1 + y.size
		if combinedSize > opts.Budget {
			continue
		}
		ids := slices.Concat(x.ids, y.ids)
		slices.Sort(ids)
		if opts.Fits != nil && !opts.Fits(buildGroup(ids), opts.Budget) {
			continue
		}
		x.ids = ids
		x.size = combinedSize
		for _, id := range y.ids {
			clusters[id] = x
		}
	}

	var out []unit
	for id, c := range clusters {
		if c.ids[0] != id {
			continue
		}
		uFiles := make([]*diff.File, len(c.ids))
		for i, fid := range c.ids {
			uFiles[i] = files[fid]
		}
		out = append(out, unit{
			key:   uFiles[0].Path,
			dir:   unitDir(c.ids, files, analysis.profiles),
			files: uFiles,
			size:  c.size,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

func unitDir(ids []int, files []*diff.File, profiles []fileProfile) string {
	// Prefer a non-test, non-header source file's directory as the primary
	// directory for a cross-directory affinity cluster.
	for _, id := range ids {
		if !profiles[id].test && !profiles[id].header {
			return filepath.ToSlash(filepath.Dir(filepath.FromSlash(files[id].Path)))
		}
	}
	return filepath.ToSlash(filepath.Dir(filepath.FromSlash(files[ids[0]].Path)))
}

func splitFile(f *diff.File, opts Options) []Group {
	if len(f.Hunks) == 0 {
		return []Group{{Items: []Item{{File: f}}}}
	}
	headerSize := len(diff.NumberedFile(f, []int{}))
	var groups []Group
	var hunks []int
	size := headerSize
	flush := func() {
		if len(hunks) == 0 {
			return
		}
		groups = append(groups, Group{Items: []Item{{File: f, Hunks: append([]int(nil), hunks...)}}})
		hunks = nil
		size = headerSize
	}
	for i := range f.Hunks {
		hunkBytes := len(diff.NumberedFile(f, []int{i})) - headerSize
		if len(hunks) > 0 {
			nextHunks := append(append([]int(nil), hunks...), i)
			if size+hunkBytes > opts.Budget || (opts.Fits != nil && !opts.Fits(Group{Items: []Item{{File: f, Hunks: nextHunks}}}, opts.Budget)) {
				flush()
			}
		}
		hunks = append(hunks, i)
		size += hunkBytes
	}
	flush()
	return groups
}

func groupFromUnits(units []unit) Group {
	var items []Item
	for _, u := range units {
		for _, f := range u.files {
			items = append(items, Item{File: f})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].File.Path < items[j].File.Path })
	return Group{Items: items}
}

func firstPath(g Group) string {
	paths := g.Paths()
	if len(paths) == 0 {
		return ""
	}
	return paths[0]
}

func reindexGroups(groups []Group) []Group {
	for i := range groups {
		groups[i].Index = i + 1
	}
	return groups
}

func Capped(files []*diff.File, budget, maxBudget, maxGroups int) (kept, dropped []Group) {
	return CappedWithOptions(files, Options{
		Budget:    budget,
		MaxBudget: maxBudget,
		MaxGroups: maxGroups,
	})
}

func CappedWithOptions(files []*diff.File, opts Options) (kept, dropped []Group) {
	budget := opts.Budget
	if budget <= 0 {
		budget = DefaultGroupDiffBudget
	}
	maxBudget := max(opts.MaxBudget, budget)
	curOpts := opts
	curOpts.Budget = budget

	groups := GroupsWithOptions(files, curOpts)
	// Heavy reviews have no group limit. They still benefit from sharing
	// a reviewer when adjacent directory groups fit the original budget.
	if len(groups) > 1 {
		groups = packWithFits(groups, budget, opts.Fits)
	}
	if opts.MaxGroups <= 0 || len(groups) <= opts.MaxGroups {
		return groups, nil
	}
	for len(groups) > opts.MaxGroups && budget < maxBudget {
		budget = min(budget*2, maxBudget)
		curOpts.Budget = budget
		groups = packWithFits(GroupsWithOptions(files, curOpts), budget, opts.Fits)
	}
	if len(groups) <= opts.MaxGroups {
		return groups, nil
	}

	var logicFiles, commentFiles []*diff.File
	for _, f := range files {
		if IsCommentOnly(f) {
			commentFiles = append(commentFiles, f)
		} else {
			logicFiles = append(logicFiles, f)
		}
	}
	if len(logicFiles) > 0 && len(commentFiles) > 0 {
		logicGroups := packWithFits(GroupsWithOptions(logicFiles, curOpts), budget, opts.Fits)
		commentGroups := packWithFits(GroupsWithOptions(commentFiles, curOpts), budget, opts.Fits)
		if len(logicGroups) >= opts.MaxGroups {
			kept, logicDropped := dropLargestGroups(logicGroups, opts.MaxGroups)
			dropped = append(dropped, commentGroups...)
			dropped = append(dropped, logicDropped...)
			return reindexGroups(kept), dropped
		}
		keptComments, droppedComments := dropLargestGroups(commentGroups, opts.MaxGroups-len(logicGroups))
		kept = append(kept, logicGroups...)
		kept = append(kept, keptComments...)
		sort.SliceStable(kept, func(i, j int) bool { return firstPath(kept[i]) < firstPath(kept[j]) })
		return reindexGroups(kept), droppedComments
	}

	kept, dropped = dropLargestGroups(groups, opts.MaxGroups)
	return reindexGroups(kept), dropped
}

func dropLargestGroups(groups []Group, maxGroups int) (kept, dropped []Group) {
	if maxGroups <= 0 {
		return nil, append([]Group(nil), groups...)
	}
	if len(groups) <= maxGroups {
		return append([]Group(nil), groups...), nil
	}
	sizes := make([]int, len(groups))
	order := make([]int, len(groups))
	for i, g := range groups {
		sizes[i] = g.Size()
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return sizes[order[a]] > sizes[order[b]] })
	drop := make([]bool, len(groups))
	for _, i := range order[:len(groups)-maxGroups] {
		drop[i] = true
	}
	for i, g := range groups {
		if drop[i] {
			dropped = append(dropped, g)
		} else {
			kept = append(kept, g)
		}
	}
	return kept, dropped
}

func pack(groups []Group, budget int) []Group {
	return packWithFits(groups, budget, nil)
}

func packWithFits(groups []Group, budget int, fits func(Group, int) bool) []Group {
	var out []Group
	for _, g := range groups {
		if len(out) > 0 {
			prev := &out[len(out)-1]
			candidate := Group{Items: mergeItems(prev.Items, g.Items)}
			if candidate.Size() <= budget && (fits == nil || fits(candidate, budget)) {
				prev.Items = candidate.Items
				continue
			}
		}
		out = append(out, Group{Items: append([]Item(nil), g.Items...)})
	}
	return reindexGroups(out)
}

func mergeItems(a, b []Item) []Item {
	out := append([]Item(nil), a...)
	for _, item := range b {
		merged := false
		for i := range out {
			if out[i].File == item.File && out[i].Hunks != nil && item.Hunks != nil {
				out[i].Hunks = append(append([]int(nil), out[i].Hunks...), item.Hunks...)
				sort.Ints(out[i].Hunks)
				merged = true
				break
			}
		}
		if !merged {
			out = append(out, item)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].File.Path < out[j].File.Path })
	return out
}
