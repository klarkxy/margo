package tray

import (
	"sort"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type AttentionKind string

const (
	AttentionFailed  AttentionKind = "failed"
	AttentionPublish AttentionKind = "publish_unconfirmed"
	AttentionDraft   AttentionKind = "draft"
	AttentionAccess  AttentionKind = "access"
)

type Attention struct {
	Kind      AttentionKind
	Secondary []AttentionKind
	Repo      string
	Number    int
	Item      PRItem
	Access    gh.RepoAccess
}

// Check whether publishing succeeded before offering another review or retry.
var attentionOrder = []AttentionKind{AttentionPublish, AttentionDraft, AttentionFailed, AttentionAccess}

func attentionMatches(kind AttentionKind, item PRItem) bool {
	switch kind {
	case AttentionFailed:
		return item.Badge == BadgeError
	case AttentionPublish:
		return len(item.PendingDrafts) != 0
	case AttentionDraft:
		// A pending publication is not a separate draft for review.
		return item.HasDraft
	}
	return false
}

func (a Attention) latestActionTime() time.Time {
	switch a.Kind {
	case AttentionPublish:
		var latest time.Time
		for _, draft := range a.Item.PendingDrafts {
			if draft.CreatedAt.After(latest) {
				latest = draft.CreatedAt
			}
		}
		return latest
	case AttentionDraft:
		return a.Item.Summary.CreatedAt
	case AttentionFailed:
		if a.Item.View.Last != nil {
			return a.Item.View.Last.FinishedAt
		}
	}
	return time.Time{}
}

func sortAttention(entries []Attention) {
	sort.SliceStable(entries, func(i, j int) bool {
		left, right := entries[i].latestActionTime(), entries[j].latestActionTime()
		if !left.Equal(right) {
			return left.After(right)
		}
		if entries[i].Repo != entries[j].Repo {
			return entries[i].Repo < entries[j].Repo
		}
		return entries[i].Number > entries[j].Number
	})
}

func attentionItems(groups []RepoGroup, access []gh.RepoAccess) []Attention {
	byKind := make(map[AttentionKind][]Attention)
	seen := make(map[string]bool)
	for _, group := range groups {
		for _, item := range group.Items {
			key := prKeyForParts(item.Repo, item.Number)
			if seen[key] || closedForInbox(item.View) {
				continue
			}
			entry := Attention{Repo: item.Repo, Number: item.Number, Item: item}
			for _, kind := range attentionOrder {
				if !attentionMatches(kind, item) {
					continue
				}
				if entry.Kind == "" {
					entry.Kind = kind
				} else {
					entry.Secondary = append(entry.Secondary, kind)
				}
			}
			if entry.Kind != "" {
				seen[key] = true
				byKind[entry.Kind] = append(byKind[entry.Kind], entry)
			}
		}
	}

	for _, status := range access {
		if repoAccessActionable(status) {
			byKind[AttentionAccess] = append(byKind[AttentionAccess], Attention{Kind: AttentionAccess, Repo: status.Repo, Access: status})
		}
	}

	var out []Attention
	for _, kind := range attentionOrder {
		entries := byKind[kind]
		sortAttention(entries)
		out = append(out, entries...)
	}
	return out
}
