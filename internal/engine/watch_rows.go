package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
	"github.com/klarkxy/margo/internal/watch"
)

func watchTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func watchRows(cfg store.Config, src watch.DiscoverySnapshot, retained map[string]watch.RepoFacts, work map[string]bool, stale bool) WatchInventory {
	v := WatchInventory{access: []gh.RepoAccess{}, State: "complete", Owners: []WatchOwner{}, Repos: []WatchRepo{}, LastFullCoverageAt: watchTime(src.LastFullCoverageAt)}
	owners := ownerKeys(cfg)
	for _, k := range slices.Sorted(maps.Keys(owners)) {
		o := src.Owners[k]
		row := WatchOwner{Name: owners[k], State: o.State, Persistence: o.Persistence, LastAttemptAt: watchTime(o.LastAttemptAt), LastCompleteAt: watchTime(o.LastCompleteAt), NextDiscoveryAt: watchTime(o.NextDiscoveryAt), Errors: append([]string{}, o.Errors...)}
		if row.State == "" {
			row.State = "loading"
		}
		if row.State != "complete" || row.Persistence == "failed" {
			v.State = "partial"
		}
		v.Owners = append(v.Owners, row)
	}
	names := map[string]string{}
	configured := map[string]bool{}
	for _, r := range cfg.Repos {
		if k := store.RepoKey(r.Name); k != "" {
			names[k] = strings.TrimSpace(r.Name)
			configured[k] = true
		}
	}
	for k, r := range src.Repositories {
		owner, _, _ := strings.Cut(k, "/")
		if owners[owner] != "" {
			names[k] = watch.DiscoveredRepoName(owners[owner], r)
			if names[k] == "" {
				names[k] = k
			}
			v.Summary.Discovered++
		}
	}
	for k, f := range retained {
		owner, _, _ := strings.Cut(k, "/")
		if owners[owner] != "" && f.PreviouslyInScope && !f.ExcludedFromOwnerWatch && f.RenamedTo == "" && names[k] == "" {
			names[k] = k
		}
	}
	for k := range src.Invited {
		owner, _, _ := strings.Cut(k, "/")
		if owners[owner] != "" && names[k] == "" {
			names[k] = k
		}
	}
	for k := range work {
		if names[k] == "" {
			names[k] = k
		}
	}
	resolver := watch.NewScopeResolver(cfg)
	for _, k := range slices.Sorted(maps.Keys(names)) {
		owner, _, _ := strings.Cut(k, "/")
		access := src.Access[k]
		f := retained[k]
		f.History = work[k]
		f.Authoritative = src.Owners[owner].State == "complete"
		f.Invitation = src.Invited[k] || (f.Invitation && (configured[k] || owners[owner] != ""))
		r := WatchRepo{Name: names[k], Sources: []string{}, Flags: []string{}, Scan: "not_applicable", ReadPulls: string(gh.AccessUndetermined), WriteReview: string(gh.AccessUndetermined)}
		if repo, ok := src.Repositories[k]; ok && owners[owner] != "" {
			r.Sources = append(r.Sources, "owner")
			f.Listed, f.Fork, f.Archived, f.Disabled = true, repo.Fork, repo.Archived, repo.Disabled
			if repo.Fork {
				r.Flags = append(r.Flags, "fork")
			}
			if repo.Archived {
				r.Flags = append(r.Flags, "archived")
			}
			if repo.Disabled {
				r.Flags = append(r.Flags, "disabled")
			}
			if repo.Private {
				r.Flags = append(r.Flags, "private")
			}
		}
		if configured[k] {
			r.Sources = append(r.Sources, "config")
		}
		if f.Invitation {
			r.Sources = append(r.Sources, "invitation")
		}
		if work[k] {
			r.Sources = append(r.Sources, "open_work")
		}
		scope := resolver.Resolve(r.Name, f)
		r.facts = f
		r.WatchMode, r.InScope, r.ScopeReason = scope.Mode, scope.InScope, scope.ScopeReason
		if scope.ScopeReason == "retained_blocked" {
			r.Sources = append(r.Sources, "blocked")
		}
		if access.Repo != "" {
			// The route never echoes invitation query strings or fragments.
			access.InviteURL, _, _ = strings.Cut(access.InviteURL, "?")
			access.InviteURL, _, _ = strings.Cut(access.InviteURL, "#")
			v.access = append(v.access, access)
		}
		if access.ReadPulls != "" {
			r.ReadPulls = string(access.ReadPulls)
		}
		if access.WriteReview != "" {
			r.WriteReview = string(access.WriteReview)
		}
		scan := src.Scans[k]
		if r.InScope {
			v.Summary.InScope++
			r.AutoHoldReason = src.AutoHolds[k]
			r.Scan = scan.State
			if stale || r.Scan == "" {
				r.Scan = "not_attempted"
			}
			if access.Blocked {
				r.Scan = "blocked"
				r.AutoHoldReason = "access_blocked"
			}
			if scan.ErrorCode != "" && !stale {
				r.ErrorCode = &scan.ErrorCode
			}
			switch r.Scan {
			case "success":
				v.Summary.Success++
				r.OpenCount = &scan.LastOpenCount
			case "blocked":
				v.Summary.Blocked++
			case "rate_limited":
				v.Summary.RateLimited++
			case "failed":
				v.Summary.Failed++
			case "cooldown":
				v.Summary.NotAttempted++
			default:
				r.Scan = "not_attempted"
				v.Summary.NotAttempted++
			}
			if r.Scan != "success" && r.AutoHoldReason == "" {
				r.AutoHoldReason = "scan_unverified"
			}
		}
		r.LastSuccessAt = watchTime(scan.LastSuccessAt)
		r.NextRetryAt = watchTime(scan.NextRetryAt)
		if r.Scan != "success" && r.LastSuccessAt != nil {
			r.LastOpenCount = &scan.LastOpenCount
			r.Stale = true
		}
		v.Repos = append(v.Repos, r)
	}
	if v.Summary.Success != v.Summary.InScope || src.InvitationError != "" || len(store.ConfigIssues(cfg)) > 0 {
		v.State = "partial"
	}
	if src.LastAttemptAt.IsZero() {
		v.State = "loading"
	}
	return v
}

type inventorySource interface {
	DiscoverySnapshot() watch.DiscoverySnapshot
	DiscoveryLogin() string
	RetainedFacts() map[string]watch.RepoFacts
}

func (e *Engine) rebuildInventory(stale bool, failed bool) {
	d := &e.discovery
	var src watch.DiscoverySnapshot
	var retained map[string]watch.RepoFacts
	login := e.me
	if w, ok := e.watcher.(inventorySource); ok {
		src = w.DiscoverySnapshot()
		retained = w.RetainedFacts()
		login = w.DiscoveryLogin()
	}
	work := map[string]bool{}
	for k, pr := range e.prs {
		if pr.running != nil || pr.publishing || e.hasOpenWork(k) {
			work[k.FullName()] = true
		}
	}
	inv := watchRows(e.cfg, src, retained, work, stale)
	if _, ok := e.watcher.(inventorySource); !ok {
		inv.access = nil
	}
	if failed {
		inv.State = "failed"
		if inv.LastFullCoverageAt != nil {
			inv.State = "stale"
		}
	}
	if d.instance == "" {
		d.instance = newRequestID(e.clock.Now())
	}
	d.sequence++
	inv.InventoryVersion = fmt.Sprintf("%s.%d", d.instance, d.sequence)
	inv.Login = login
	d.inventory = inv
	for k, pr := range e.prs {
		if ra := pr.running; ra != nil && ra.target == nil && !e.monitorsReplies(k.FullName()) {
			ra.pendingRevoked = true
		}
	}
}

func (e *Engine) inventorySnapshot(views []*PRView) WatchInventory {
	d := &e.discovery
	inv := d.inventory
	if inv.State == "" {
		inv.State = "loading"
		inv.Owners = []WatchOwner{}
		inv.Repos = []WatchRepo{}
	}
	inv.ConfigRevision = d.revision
	inv.Paused = e.paused
	if e.paused {
		inv.State = "paused"
	}
	inv.NextPollAt = watchTime(d.next)
	if d.refresh.RefreshID != "" {
		r := d.refresh
		inv.Refresh = &r
	}
	for _, pv := range views {
		if pv.VerificationPending {
			inv.Summary.PendingProbes++
		}
	}
	return inv
}

// WatchStatus returns snapshot permissions and the last committed display
// settings, used if the live configuration is unavailable.
func (s *Snapshot) WatchStatus() (string, store.WatchSettings, []gh.RepoAccess) {
	settings, _ := store.ResolveWatch(s.config)
	language := s.config.Language
	if language == "" {
		language = "zh"
	}
	return language, settings, s.Watch.access
}
