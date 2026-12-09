package tray

import (
	"sort"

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
	Kind   AttentionKind
	Repo   string
	Number int
	Item   PRItem
	Access gh.RepoAccess
}

var attentionOrder = []AttentionKind{AttentionFailed, AttentionPublish, AttentionDraft, AttentionAccess}

func attentionMatches(kind AttentionKind, item PRItem) bool {
	switch kind {
	case AttentionFailed:
		return item.Badge == BadgeError
	case AttentionPublish:
		return len(item.PendingDrafts) != 0
	case AttentionDraft:
		return item.hasDraftWork()
	}
	return false
}

func sortAttention(entries []Attention) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].Repo != entries[j].Repo {
			return entries[i].Repo < entries[j].Repo
		}
		return entries[i].Number > entries[j].Number
	})
}

func attentionItems(groups []RepoGroup, access []gh.RepoAccess) []Attention {
	var out []Attention
	seen := make(map[string]bool)
	for _, kind := range attentionOrder {
		if kind == AttentionAccess {
			var entries []Attention
			for _, status := range access {
				if !repoAccessActionable(status) {
					continue
				}
				entries = append(entries, Attention{Kind: kind, Repo: status.Repo, Access: status})
			}
			sortAttention(entries)
			out = append(out, entries...)
			continue
		}

		var entries []Attention
		for _, group := range groups {
			for _, item := range group.Items {
				key := prKeyForParts(item.Repo, item.Number)
				if seen[key] || !attentionMatches(kind, item) {
					continue
				}
				seen[key] = true
				entries = append(entries, Attention{Kind: kind, Repo: item.Repo, Number: item.Number, Item: item})
			}
		}
		sortAttention(entries)
		out = append(out, entries...)
	}
	return out
}
