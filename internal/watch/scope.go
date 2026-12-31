package watch

import (
	"strings"

	"github.com/klarkxy/margo/internal/store"
)

type RepoFacts struct {
	Listed, Disabled, Archived, Fork                   bool
	Blocked, PreviouslyInScope, ExcludedFromOwnerWatch bool
	Invitation, History, Authoritative                 bool
	RenamedTo                                          string
}

type ScopeDecision struct {
	InScope       bool   `json:"in_scope"`
	ScopeReason   string `json:"scope_reason"`
	ConfigIndices []int  `json:"config_indices"`
	Mode          string `json:"mode"`
}

type ScopeResolver struct {
	cfg    store.Config
	index  map[string][]int
	owners map[string]bool
}

// IncludeForks applies to discovery only. Explicit repository choices still win.
func IncludeForks(cfg store.Config, owner string) bool {
	if o := store.FindOwner(cfg, owner); o != nil && o.IncludeForks != nil {
		return *o.IncludeForks
	}
	return cfg.Watch.IncludeForks
}

func NewScopeResolver(cfg store.Config) ScopeResolver {
	r := ScopeResolver{cfg: cfg, index: store.RepoIndex(cfg), owners: map[string]bool{}}
	for _, o := range WatchedOwners(cfg) {
		r.owners[strings.ToLower(o)] = true
	}
	return r
}

func ResolveRepoScope(cfg store.Config, name string, facts RepoFacts) ScopeDecision {
	return NewScopeResolver(cfg).Resolve(name, facts)
}

// Resolve determines eligibility for discovery, not read or publish access.
// Its inputs are an immutable config and effective listing, never PR counts.
func (r ScopeResolver) Resolve(name string, f RepoFacts) ScopeDecision {
	key := store.RepoKey(name)
	ids := r.index[key]
	d := ScopeDecision{ConfigIndices: ids}
	if len(ids) > 1 || !store.ValidRepoName(name) {
		d.Mode = ""
		d.ScopeReason = "config_conflict"
		return d
	}
	if len(ids) == 1 {
		d.Mode = r.cfg.Repos[ids[0]].EffectiveWatchMode()
	}
	owner, _, _ := strings.Cut(key, "/")
	switch {
	case d.Mode == store.RepoWatchExclude:
		d.ScopeReason = "explicit_exclude"
	case d.Mode == store.RepoWatchInclude:
		d.ScopeReason = "explicit_include"
		d.InScope = true
	case !r.owners[owner]:
		d.ScopeReason = "owner_unconfigured"
	case f.Listed && f.Disabled:
		d.ScopeReason = "disabled"
	case f.Listed && f.Archived:
		d.ScopeReason = "archived"
	case f.Listed && f.Fork && !IncludeForks(r.cfg, owner):
		d.ScopeReason = "fork"
	case f.Listed:
		d.ScopeReason = "owner"
		d.InScope = true
	case f.Invitation:
		d.ScopeReason = "invitation_only"
	case f.Blocked && f.PreviouslyInScope && f.RenamedTo == "" && !f.ExcludedFromOwnerWatch:
		d.ScopeReason = "retained_blocked"
		d.InScope = true
	case f.History || f.Authoritative:
		d.ScopeReason = "not_listed"
	default:
		d.ScopeReason = "pending_discovery"
	}
	return d
}
