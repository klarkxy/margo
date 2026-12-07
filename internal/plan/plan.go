package plan

import (
	"path/filepath"
	"sort"
	"strings"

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

type unit struct {
	key   string
	dir   string
	files []*diff.File
	size  int
}

func Groups(files []*diff.File, budget int) []Group {
	if budget <= 0 {
		budget = DefaultGroupDiffBudget
	}
	files = append([]*diff.File(nil), files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	units := makeUnits(files, budget)
	var groups []Group
	byDir := map[string][]unit{}
	var dirs []string
	for _, u := range units {
		if len(u.files) == 1 && u.size > budget {
			groups = append(groups, splitFile(u.files[0], budget)...)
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
			if len(current) > 0 && size+u.size > budget {
				flush()
			}
			current = append(current, u)
			size += u.size
		}
		flush()
	}
	sort.SliceStable(groups, func(i, j int) bool { return firstPath(groups[i]) < firstPath(groups[j]) })
	merged := groups[:0]
	for _, g := range groups {
		if len(merged) > 0 {
			prev := &merged[len(merged)-1]
			if prev.Size() < budget/4 && g.Size() < budget/4 && prev.Size()+g.Size() <= budget {
				prev.Items = append(prev.Items, g.Items...)
				sort.Slice(prev.Items, func(i, j int) bool { return prev.Items[i].File.Path < prev.Items[j].File.Path })
				continue
			}
		}
		merged = append(merged, g)
	}
	groups = merged
	for i := range groups {
		groups[i].Index = i + 1
	}
	return groups
}

func makeUnits(files []*diff.File, budget int) []unit {
	byKey := map[string]*unit{}
	var order []string
	for _, f := range files {
		key, _ := testKey(f.Path)
		u := byKey[key]
		if u == nil {
			u = &unit{key: key, dir: filepath.ToSlash(filepath.Dir(filepath.FromSlash(f.Path)))}
			byKey[key] = u
			order = append(order, key)
		}
		u.files = append(u.files, f)
		u.size += len(diff.NumberedFile(f, nil))
	}
	sort.Strings(order)
	out := make([]unit, 0, len(order))
	for _, key := range order {
		out = append(out, *byKey[key])
	}
	return out
}

func testKey(p string) (string, bool) {
	dir, base := filepath.Split(p)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for _, suffix := range []string{"_test", ".test", ".spec"} {
		if strings.HasSuffix(stem, suffix) {
			return dir + strings.TrimSuffix(stem, suffix) + ext, true
		}
	}
	return p, false
}

func splitFile(f *diff.File, budget int) []Group {
	if len(f.Hunks) == 0 {
		return []Group{{Items: []Item{{File: f}}}}
	}
	var groups []Group
	var hunks []int
	size := len(diff.NumberedFile(f, []int{}))
	flush := func() {
		if len(hunks) == 0 {
			return
		}
		groups = append(groups, Group{Items: []Item{{File: f, Hunks: append([]int(nil), hunks...)}}})
		hunks = nil
		size = len(diff.NumberedFile(f, []int{}))
	}
	for i := range f.Hunks {
		hs := len(diff.NumberedFile(f, []int{i}))
		if len(hunks) > 0 && size+hs > budget {
			flush()
		}
		hunks = append(hunks, i)
		size += hs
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

// Capped groups files like Groups but returns at most maxGroups groups. Over
// the cap, it packs neighbouring groups across directories and doubles the
// per-group budget, up to maxBudget, until the groups fit; if they still do
// not, it drops the largest groups and returns them separately.
// maxGroups <= 0 means no limit.
func Capped(files []*diff.File, budget, maxBudget, maxGroups int) (kept, dropped []Group) {
	if budget <= 0 {
		budget = DefaultGroupDiffBudget
	}
	groups := Groups(files, budget)
	if maxGroups <= 0 || len(groups) <= maxGroups {
		return groups, nil
	}
	groups = pack(groups, budget)
	for len(groups) > maxGroups && budget < maxBudget {
		budget = min(budget*2, maxBudget)
		groups = pack(Groups(files, budget), budget)
	}
	if len(groups) <= maxGroups {
		return groups, nil
	}
	sizes := make([]int, len(groups))
	order := make([]int, len(groups))
	for i, g := range groups {
		sizes[i] = g.Size()
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return sizes[order[a]] > sizes[order[b]] })
	drop := map[int]bool{}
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
	for i := range kept {
		kept[i].Index = i + 1
	}
	return kept, dropped
}

// pack merges neighbouring groups, in path order, while each merged group
// stays within budget.
func pack(groups []Group, budget int) []Group {
	var out []Group
	size := 0
	for _, g := range groups {
		gs := g.Size()
		if len(out) > 0 && size+gs <= budget {
			prev := &out[len(out)-1]
			prev.Items = mergeItems(prev.Items, g.Items)
			size = prev.Size()
			continue
		}
		out = append(out, Group{Items: append([]Item(nil), g.Items...)})
		size = gs
	}
	for i := range out {
		out[i].Index = i + 1
	}
	return out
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
