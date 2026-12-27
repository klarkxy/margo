package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Exercise the same loader for a single report, a suite header and a suite
// case. Decoding into typed values alone collapses missing fields into zeroes.
func loadEditedReport(t *testing.T, v any, edit func(map[string]any)) SuiteReport {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	edit(raw)
	b, err = json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := loadSuiteOrReport(p)
	if err != nil {
		t.Fatalf("diagnostic loading: %v", err)
	}
	return s
}

func TestStrictRunSettingsFromJSON(t *testing.T) {
	r := comparisonFixture("settings", "approved", false)
	r.Effort = "" // Explicit provider default.
	base := comparisonSuite(r)
	base.Effort = ""
	for _, scope := range []string{"single", "header", "case"} {
		t.Run(scope, func(t *testing.T) {
			var src any = base
			if scope == "single" {
				src = r
			}
			if err := validatePair(base, loadEditedReport(t, src, func(map[string]any) {})); err != nil {
				t.Fatalf("explicit default effort: %v", err)
			}
			for _, key := range []string{"effort", "plan", "experiments"} {
				for _, null := range []bool{false, true} {
					s := loadEditedReport(t, src, func(raw map[string]any) {
						if scope == "case" {
							raw = raw["cases"].([]any)[0].(map[string]any)
						}
						if null {
							raw[key] = nil
						} else {
							delete(raw, key)
						}
					})
					if validatePair(s, s) == nil {
						t.Errorf("accepted missing %s (null=%v)", key, null)
					}
				}
			}
		})
	}
	r.Plan = " "
	s := loadEditedReport(t, r, func(map[string]any) {})
	if validatePair(s, s) == nil {
		t.Fatal("blank plan accepted")
	}
}

func TestStrictKnownNegativeIdentity(t *testing.T) {
	r := comparisonFixture("negative", "approved", false)
	r.KnownFalseTotal = 1
	r.KnownFalseHits = []KnownFalseHit{{KnownID: "K1", ActualID: "a"}, {KnownID: "K1", ActualID: "b"}}
	r.TotalActual += 2
	for _, value := range []any{nil, "", "  "} {
		s := loadEditedReport(t, r, func(raw map[string]any) {
			hits := raw["known_false_hits"].([]any)
			hits[0].(map[string]any)["known_id"] = value
			hits[1].(map[string]any)["known_id"] = value
			if value == nil {
				delete(hits[0].(map[string]any), "known_id")
			}
		})
		if err := validatePair(s, s); err == nil || !strings.Contains(err.Error(), "known negative ID") {
			t.Errorf("expected rejection for missing negative ID %v, got %v", value, err)
		}
	}
}

func TestStrictReferenceIDsMustBeUniqueWithinCase(t *testing.T) {
	r := comparisonFixture("same", "approved", false)
	duplicate := r.Expected[0]
	duplicate.Matched = nil
	duplicate.ID = " " + duplicate.ID + " "
	duplicate.Path = "other.go"
	r.Expected = append(r.Expected, duplicate)
	r.TotalExpected++
	s := loadEditedReport(t, r, func(map[string]any) {})
	if err := validatePair(s, s); err == nil || !strings.Contains(err.Error(), "duplicate reference ID") {
		t.Fatalf("strict pairing counted the same reference twice: %v", err)
	}
	r.Expected[1].ID = "other"
	s = comparisonSuite(r, comparisonFixture("different", "approved", false))
	if err := validatePair(s, s); err != nil {
		t.Fatalf("different cases may reuse a local reference ID: %v", err)
	}
}

func TestAACRGeneratedIDsAvoidLaterExplicitReferences(t *testing.T) {
	s := AACRSample{ID: "mixed", LocalRepo: "repo", Base: "base", Head: "head",
		Comments: []AACRComment{{Path: "a.go", StartLine: 1}, {ID: "A1", Path: "a.go", StartLine: 2},
			{Path: "b.go", StartLine: 1, FalsePositive: true}},
		KnownFalse: []AACRComment{{ID: "FP1", Path: "b.go", StartLine: 2}}}
	c, err := s.ToCase("")
	if err != nil || len(c.Expected) != 2 || len(c.KnownFalse) != 2 ||
		c.Expected[0].ID != "A2" || c.Expected[1].ID != "A1" || c.KnownFalse[0].ID != "FP2" || c.KnownFalse[1].ID != "FP1" {
		t.Fatalf("generated IDs collided with supplied references: %+v, %v", c, err)
	}
}

func TestStrictCompactLabelIdentity(t *testing.T) {
	r := comparisonFixture("compact", "approved", false)
	compact := func(digest string) SuiteReport {
		t.Helper()
		return loadEditedReport(t, r, func(raw map[string]any) {
			ref := raw["expected"].([]any)[0].(map[string]any)
			for _, k := range []string{"kind", "summary", "source"} {
				delete(ref, k)
			}
			if digest != "" {
				raw["expected_sha256"] = digest
			}
		})
	}
	a := compact(strings.Repeat("c", 64))
	if err := validatePair(a, a); err != nil {
		t.Fatal(err)
	}
	b := compact(strings.Repeat("d", 64))
	if validatePair(a, b) == nil {
		t.Fatal("same location but different reference identity accepted")
	}
	for _, d := range []string{"", "invalid", strings.Repeat("g", 64)} {
		bad := compact(d)
		if validatePair(bad, bad) == nil {
			t.Errorf("accepted compact report with digest %q", d)
		}
	}
}
