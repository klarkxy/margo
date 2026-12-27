package review

import (
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/source"
)

func TestCheckpointRequirementIdentity(t *testing.T) {
	link := source.LinkedIssue{Number: 12, Relation: "closing", Title: "valid", Body: "first\r\nsecond"}
	unread := source.LinkedIssue{Number: 12, Relation: "closing", ReadError: "unavailable"}
	mention := source.LinkedIssue{Number: 12, Relation: "mention", Body: link.Body}
	for _, tc := range []struct {
		name     string
		from, to []source.LinkedIssue
	}{
		{"added", nil, []source.LinkedIssue{link}},
		{"removed", []source.LinkedIssue{link}, nil},
		{"promoted", []source.LinkedIssue{mention}, []source.LinkedIssue{link}},
		{"downgraded", []source.LinkedIssue{link}, []source.LinkedIssue{mention}},
		{"first successful read", []source.LinkedIssue{unread}, []source.LinkedIssue{link}},
		{"first empty read", []source.LinkedIssue{unread}, []source.LinkedIssue{{Number: 12, Relation: "closing"}}},
		{"changed relation", []source.LinkedIssue{link}, []source.LinkedIssue{{Number: 12, Relation: "requirement", Title: link.Title, Body: link.Body}}},
		{"changed title", []source.LinkedIssue{link}, []source.LinkedIssue{{Number: 12, Relation: "closing", Title: "different", Body: link.Body}}},
		{"changed number", []source.LinkedIssue{link}, []source.LinkedIssue{{Number: 13, Relation: "closing", Title: link.Title, Body: link.Body}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cp Checkpoint
			if !cp.refreshRequirements(&source.PRRef{Issues: tc.from}) {
				t.Fatal("initial observation rejected")
			}
			encoded, _ := json.Marshal(cp)
			var loaded Checkpoint
			if err := json.Unmarshal(encoded, &loaded); err != nil {
				t.Fatal(err)
			}
			if loaded.refreshRequirements(&source.PRRef{Issues: tc.to}) {
				t.Fatal("stale conclusions reused")
			}
			after, _ := json.Marshal(loaded)
			if string(encoded) != string(after) {
				t.Fatal("failed check modified saved requirements")
			}
		})
	}
}

func TestCheckpointCatalogLimitDoesNotHideConfirmedDowngrade(t *testing.T) {
	original := source.LinkedIssue{Number: 50, Relation: "closing", Title: "title", Body: "same"}
	var cp Checkpoint
	cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{original}})
	// Omission alone cannot prove the link was removed.
	if !cp.refreshRequirements(&source.PRRef{DiscoveryNote: gh.IssueCatalogTruncated}) || cp.Requirements[50] == "" {
		t.Fatal("lost omitted requirement")
	}
	for _, kind := range []string{"mention", "requirement"} {
		current := original
		current.Relation = kind
		pr := &source.PRRef{Issues: []source.LinkedIssue{current}, DiscoveryNote: "closing query incomplete. " + gh.IssueCatalogTruncated}
		if !cp.refreshRequirements(pr) || cp.RequirementLinks.Kinds[50] != "closing" {
			t.Fatal("lost confirmed identity during outage")
		}
		pr.DiscoveryNote = gh.IssueCatalogTruncated
		if cp.refreshRequirements(pr) {
			t.Fatalf("accepted confirmed downgrade to %s", kind)
		}
	}
}

func TestCheckpointIncompleteDiscoveryValidatesMentionedRequirement(t *testing.T) {
	link := source.LinkedIssue{Number: 42, Relation: "closing", Title: "required", Body: "one\r\ntwo"}
	for _, tc := range []struct {
		name, title, body, readError string
		reuse                        bool
	}{
		{"normalized", "required", "one\ntwo", "", true},
		{"unavailable", "", "", "timeout", true},
		{"body changed", "required", "three", "", false},
		{"title changed", "different", "one\ntwo", "", false},
		{"body removed", "required", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cp Checkpoint
			cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{link}})
			digest := cp.Requirements[42]
			partial := &source.PRRef{DiscoveryNote: "closing lookup failed", Issues: []source.LinkedIssue{
				{Number: 42, Relation: "mention", Title: tc.title, Body: tc.body, ReadError: tc.readError},
				{Number: 43, Relation: "mention", Title: "unrelated"},
			}}
			if got := cp.refreshRequirements(partial); got != tc.reuse {
				t.Fatalf("reuse = %v, want %v", got, tc.reuse)
			}
			if len(cp.Requirements) != 1 || cp.Requirements[42] != digest || cp.RequirementLinks.Kinds[42] != "closing" || cp.RequirementLinks.Titles[42] != link.Title {
				t.Fatal("changed confirmed requirements during partial discovery")
			}
		})
	}
}

func TestCheckpointRequirementsRetainLastKnownFactsAcrossOutages(t *testing.T) {
	link := source.LinkedIssue{Number: 12, Relation: "closing", Body: "one\r\ntwo", Title: "test"}
	pr := &source.PRRef{Issues: []source.LinkedIssue{link}}
	for _, earlyV8 := range []bool{true, false} {
		var cp Checkpoint
		cp.refreshRequirements(pr)
		if earlyV8 {
			cp.RequirementLinks = nil
		}
		cp.SurveyDone = true
		outage := &source.PRRef{DiscoveryNote: "incomplete"}
		if !cp.refreshRequirements(outage) || !cp.RequirementLinks.Incomplete || cp.Requirements[12] == "" {
			t.Fatal("discovery failure lost facts")
		}
		missing := source.LinkedIssue{Number: 12, Relation: "closing", ReadError: "unavailable"}
		if !cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{missing}}) {
			t.Fatal("read failure discarded healthy work")
		}
		same := link
		same.Body = "one\ntwo"
		same.DiscussionError = "timeout"
		if !cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{same}}) {
			t.Fatal("equivalent body lost progress")
		}
		if !cp.refreshRequirements(outage) {
			t.Fatal("second outage discarded progress")
		}
		changed := link
		changed.Body = "new content"
		if cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{changed}}) {
			t.Fatal("missed edit during outage")
		}
	}
}

func TestCheckpointUnreadRequirementRelation(t *testing.T) {
	for _, tc := range []struct {
		before, after, note string
		reuse               bool
	}{
		{"requirement", "closing", "", false},
		{"requirement", "closing", "incomplete", false},
		{"closing", "requirement", "", false},
		{"closing", "requirement", gh.IssueCatalogTruncated, false},
		{"closing", "requirement", "closing lookup failed", true},
		{"closing", "closing", "", true},
	} {
		var cp Checkpoint
		cp.refreshRequirements(&source.PRRef{Issues: []source.LinkedIssue{{Number: 12, Relation: tc.before, Title: "known", Body: "facts"}}})
		pr := &source.PRRef{DiscoveryNote: tc.note, Issues: []source.LinkedIssue{{Number: 12, Relation: tc.after, ReadError: "timeout"}}}
		if got := cp.refreshRequirements(pr); got != tc.reuse || cp.RequirementLinks.Kinds[12] != tc.before || cp.RequirementLinks.Titles[12] != "known" {
			t.Errorf("%+v reused=%t links=%+v", tc, got, cp.RequirementLinks)
		}
	}
}
