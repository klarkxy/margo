package engine

import (
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/watch"
)

// WatchInventory is the immutable, credential-free view of one committed
// discovery generation. A nil count means unknown, not zero.
type WatchInventory struct {
	access             []gh.RepoAccess
	InventoryVersion   string        `json:"inventory_version"`
	ConfigRevision     string        `json:"config_revision"`
	Login              string        `json:"login,omitempty"`
	State              string        `json:"state"`
	Paused             bool          `json:"paused"`
	Refresh            *WatchRefresh `json:"refresh,omitempty"`
	NextPollAt         *time.Time    `json:"next_poll_at"`
	LastFullCoverageAt *time.Time    `json:"last_full_coverage_at"`
	Summary            WatchSummary  `json:"summary"`
	Owners             []WatchOwner  `json:"owners"`
	Repos              []WatchRepo   `json:"repos"`
}

type WatchRefresh struct {
	RefreshID string `json:"refresh_id"`
	State     string `json:"state"`
	Mode      string `json:"mode"`
	Coalesced bool   `json:"coalesced,omitempty"`
}

type WatchSummary struct {
	Discovered    int `json:"discovered"`
	InScope       int `json:"in_scope"`
	Success       int `json:"success"`
	Blocked       int `json:"blocked"`
	RateLimited   int `json:"rate_limited"`
	Failed        int `json:"failed"`
	NotAttempted  int `json:"not_attempted"`
	PendingProbes int `json:"pending_probes"`
}

type WatchOwner struct {
	Name            string     `json:"name"`
	State           string     `json:"state"`
	Persistence     string     `json:"persistence"`
	LastAttemptAt   *time.Time `json:"last_attempt_at"`
	LastCompleteAt  *time.Time `json:"last_complete_at"`
	NextDiscoveryAt *time.Time `json:"next_discovery_at"`
	Errors          []string   `json:"errors"`
}

type WatchRepo struct {
	facts          watch.RepoFacts
	Name           string     `json:"name"`
	Sources        []string   `json:"sources"`
	Flags          []string   `json:"flags"`
	WatchMode      string     `json:"watch_mode"`
	InScope        bool       `json:"in_scope"`
	ScopeReason    string     `json:"scope_reason"`
	ReadPulls      string     `json:"read_pulls"`
	WriteReview    string     `json:"write_review"`
	Scan           string     `json:"scan"`
	OpenCount      *int       `json:"open_count"`
	LastOpenCount  *int       `json:"last_open_count,omitempty"`
	LastSuccessAt  *time.Time `json:"last_success_at"`
	NextRetryAt    *time.Time `json:"next_retry_at,omitempty"`
	Stale          bool       `json:"stale"`
	ErrorCode      *string    `json:"error_code"`
	AutoHoldReason string     `json:"auto_hold_reason,omitempty"`
}

type WatchRuleHit struct {
	Index      int    `json:"index"`
	Name       string `json:"name,omitempty"`
	Action     string `json:"action,omitempty"`
	OpenPRs    int    `json:"open_prs"`
	Review     int    `json:"review"`
	Skip       int    `json:"skip"`
	UnknownPRs int    `json:"unknown_prs"`
}

type WatchRepoPreview struct {
	Name         string `json:"name"`
	OpenPRs      int    `json:"open_prs"`
	ReviewPRs    int    `json:"review_prs"`
	SkipPRs      int    `json:"skip_prs"`
	UnmatchedPRs int    `json:"unmatched_prs"`
	UnknownPRs   int    `json:"unknown_prs"`
	Complete     bool   `json:"complete,omitempty"`
}

type WatchPreview struct {
	Revision             string             `json:"revision"`
	InventoryVersion     string             `json:"inventory_version"`
	SnapshotVersion      uint64             `json:"snapshot_version,omitempty"`
	Login                string             `json:"login,omitempty"`
	Added                []string           `json:"added"`
	Removed              []string           `json:"removed"`
	UnknownOwners        []string           `json:"unknown_owners"`
	PolicyChanges        []string           `json:"policy_changes"`
	RequiresConfirmation bool               `json:"requires_confirmation"`
	RuleHits             []WatchRuleHit     `json:"rule_hits"`
	UnmatchedOpenPRs     int                `json:"unmatched_open_prs"`
	UnknownOpenPRs       int                `json:"unknown_open_prs"`
	UnknownCountsKnown   bool               `json:"unknown_counts_known,omitempty"`
	RepoHits             []WatchRepoPreview `json:"repo_hits,omitempty"`
}
