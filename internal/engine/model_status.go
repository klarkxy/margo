package engine

import (
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// ModelStatus is a sanitized per-canonical-model status summary aggregated
// across default, routed, pool, and in-flight models.
type ModelStatus struct {
	Model          string    `json:"model"`
	Health         string    `json:"health"`
	Cause          string    `json:"cause,omitempty"`
	Until          time.Time `json:"until,omitempty,omitzero"`
	Probing        bool      `json:"probing,omitempty"`
	PRInUse        int       `json:"pr_in_use"`
	PRLimit        int       `json:"pr_limit,omitempty"`
	WorkerInUse    int       `json:"worker_in_use"`
	WorkerReserved int       `json:"worker_reserved,omitempty"`
	WorkerLimit    int       `json:"worker_limit,omitempty"`
	WaitingPRs     int       `json:"waiting_prs"`
}

// ModelStatuses returns a deterministic, sanitized per-model status list
// aggregated from the latest immutable snapshot, live breakers, and worker pool,
// along with the deduplicated count of unique waiting PRs.
func (e *Engine) ModelStatuses() ([]ModelStatus, int) {
	snap := e.Snapshot()
	if snap == nil {
		return nil, 0
	}
	cfg := snap.config
	now := e.clock.Now()

	seen := map[string]bool{}
	var canonicals []string
	addSelection := func(sel string) {
		sel = strings.TrimSpace(sel)
		if sel == "" {
			return
		}
		if store.IsPoolSyntax(sel) {
			members, _, _, err := store.ExpandModelCandidates(cfg, sel)
			if err != nil {
				return
			}
			for _, m := range members {
				c := store.CanonicalModelEndpoint(cfg, m)
				if c != "" && !store.IsPoolSyntax(c) && !seen[c] {
					seen[c] = true
					canonicals = append(canonicals, c)
				}
			}
			return
		}
		c := store.CanonicalModelEndpoint(cfg, sel)
		if c != "" && !store.IsPoolSyntax(c) && !seen[c] {
			seen[c] = true
			canonicals = append(canonicals, c)
		}
	}

	addSelection(cfg.Model)
	for _, pool := range cfg.Pools {
		for _, m := range pool.Models {
			addSelection(m)
		}
	}
	for _, r := range cfg.Routes {
		addSelection(r.Model)
	}
	for _, r := range cfg.Repos {
		addSelection(r.Model)
	}
	for _, o := range cfg.Owners {
		addSelection(o.Model)
	}
	for _, p := range cfg.People {
		addSelection(p.Model)
	}
	for m := range cfg.Models {
		if !store.IsPoolSyntax(m) {
			addSelection(m)
		}
	}

	waitingByModel := map[string]int{}
	uniqueWaiting := 0
	inFlight := make(map[string][]string)
	for _, pv := range snap.PRs {
		if pv.Dispatch != nil {
			active := pv.Dispatch.ActiveModel
			for _, c := range pv.Dispatch.Candidates {
				if active == c.Model || active == c.Canonical {
					active = ""
				}
				if pv.Running != nil && c.breakerKey != "" && !slices.Contains(inFlight[c.Canonical], c.breakerKey) {
					inFlight[c.Canonical] = append(inFlight[c.Canonical], c.breakerKey)
				}
				if c.Canonical != "" && !seen[c.Canonical] {
					seen[c.Canonical] = true
					canonicals = append(canonicals, c.Canonical)
				}
			}
			addSelection(active)
		}
		isWaiting := pv.Running == nil && (pv.Action == policy.ActionWait ||
			(pv.Action == policy.ActionRun && pv.Dispatch != nil && pv.Dispatch.WaitReason != "" && pv.Dispatch.WaitReason != WaitReasonReady))
		if !isWaiting {
			continue
		}
		uniqueWaiting++
		if pv.Dispatch == nil || len(pv.Dispatch.Candidates) == 0 {
			continue
		}
		counted := map[string]bool{}
		for _, c := range pv.Dispatch.Candidates {
			key := c.Canonical
			if key == "" {
				key = store.CanonicalModelEndpoint(cfg, c.Model)
			}
			if key == "" || counted[key] {
				continue
			}
			counted[key] = true
			waitingByModel[key]++
		}
	}

	if len(canonicals) == 0 {
		return nil, uniqueWaiting
	}
	slices.Sort(canonicals)

	bKeys := make([]string, len(canonicals))
	var prior []int
	for i, c := range canonicals {
		bKeys[i] = breakerKeyFor(cfg, c)
		for _, key := range inFlight[c] {
			if key != bKeys[i] {
				bKeys = append(bKeys, key)
				prior = append(prior, i)
			}
		}
	}
	healths := e.breakers.EndpointStatuses(bKeys, now)
	// During a reload a public model name can span several provider targets.
	// Report the most restrictive live state until the old attempts leave.
	rank := map[string]int{"degraded": 1, "half_open": 2, "probing": 3, "open": 4}
	for j, i := range prior {
		old, current := healths[len(canonicals)+j], healths[i]
		if rank[old.State] > rank[current.State] || (old.State == current.State && old.Until.After(current.Until)) {
			healths[i] = old
		}
	}
	_, _, _, caps := e.pool.EndpointCapacities(canonicals)

	out := make([]ModelStatus, len(canonicals))
	for i, c := range canonicals {
		h := healths[i]
		cp := caps[i]
		out[i] = ModelStatus{
			Model:          c,
			Health:         h.State,
			Cause:          h.Cause.Reason,
			Until:          h.Until,
			Probing:        h.Probing,
			PRInUse:        cp.PRInUse,
			PRLimit:        cp.PRLimit,
			WorkerInUse:    cp.WorkerInUse,
			WorkerReserved: cp.WorkerReserved,
			WorkerLimit:    cp.WorkerLimit,
			WaitingPRs:     waitingByModel[c],
		}
	}
	return out, uniqueWaiting
}
