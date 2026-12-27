package review

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/source"
)

// A present, empty set is different from an old checkpoint with no link
// metadata. An empty digest means discovery succeeded but the body wasn't read.
type requirementLinks struct {
	Incomplete bool           `json:"incomplete,omitempty"`
	Kinds      map[int]string `json:"kinds,omitempty"`
	Titles     map[int]string `json:"titles,omitempty"`
}

func (cp *Checkpoint) refreshRequirements(pr *source.PRRef) bool {
	if pr == nil {
		return true
	}
	known := cp.RequirementLinks != nil || cp.Requirements != nil || cp.SurveyDone || len(cp.InProgressAgents) > 0 || len(cp.Directions) > 0 || cp.RecheckDone || len(cp.CompletedReviewers) > 0
	return cp.updateRequirements(pr, known)
}

// A partial discovery may omit or downgrade a closing link. Only a complete
// observation can establish that a requirement disappeared. Preserve the last
// known body across read failures, including an empty but successfully read one.
func (cp *Checkpoint) updateRequirements(pr *source.PRRef, compare bool) bool {
	if pr == nil {
		return true
	}
	next := &requirementLinks{Incomplete: pr.DiscoveryNote != "", Kinds: make(map[int]string), Titles: make(map[int]string)}
	// The catalog cap can hide an issue but cannot downgrade one that
	// was returned. A partial closing-link query can do both.
	closingIncomplete := next.Incomplete && pr.DiscoveryNote != gh.IssueCatalogTruncated
	digests := make(map[int]string)
	if next.Incomplete && compare {
		maps.Copy(digests, cp.Requirements)
		if cp.RequirementLinks != nil {
			maps.Copy(next.Kinds, cp.RequirementLinks.Kinds)
			maps.Copy(next.Titles, cp.RequirementLinks.Titles)
		}
	}
	for _, issue := range pr.Issues {
		n := issue.Number
		prior, exists := cp.Requirements[n]
		kind := issue.Relation
		if !issue.IsRequirement() {
			// A failed closing-link lookup can leave only the PR's mention.
			// Its independently fetched title and body are still authoritative.
			if !compare || !exists {
				continue
			}
			if !closingIncomplete {
				return false
			}
			if kind != "mention" {
				continue
			}
			kind = next.Kinds[n]
		}
		if kind == "" {
			kind = "requirement"
		}
		if compare && !exists && issue.ReadError == "" {
			return false
		}
		if compare && cp.RequirementLinks != nil {
			if old := cp.RequirementLinks.Kinds[n]; old != "" && old != kind {
				// Link discovery and the subsequent body read are independent.
				if !closingIncomplete || kind == "closing" {
					return false
				}
				kind = old
			}
		}
		next.Kinds[n] = kind
		if issue.ReadError != "" {
			digests[n] = prior
			if cp.RequirementLinks != nil {
				if old, ok := cp.RequirementLinks.Titles[n]; ok {
					next.Titles[n] = old
				}
			}
			continue
		}
		body := gh.NormalizeText(issue.Body)
		title := strings.Join(strings.Fields(issue.Title), " ")
		// Keep the original v8 body digest, even through an outage on upgrade.
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		if compare && exists && prior != digest {
			return false
		}
		if compare && cp.RequirementLinks != nil {
			if old, ok := cp.RequirementLinks.Titles[n]; ok && old != title {
				return false
			}
		}
		next.Titles[n] = title
		digests[n] = digest
	}
	if compare && !next.Incomplete {
		for n := range cp.Requirements {
			if _, ok := digests[n]; !ok {
				return false
			}
		}
	}
	cp.Requirements, cp.RequirementLinks = digests, next
	return true
}
