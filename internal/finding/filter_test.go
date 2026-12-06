package finding

import "testing"

func TestFilterKnown(t *testing.T) {
	known := []Finding{{ID: "a", Kind: KindBug, Path: "x.go", StartLine: 10, EndLine: 12, Title: "Saving drops unknown roles"}}
	for _, tc := range []struct {
		name string
		f    Finding
		want bool
	}{
		{"same id", Finding{ID: "a", Kind: KindSecurity, Path: "y.go", StartLine: 1, EndLine: 1}, false},
		{"nearby distinct issue", Finding{ID: "b", Kind: KindBug, Path: "x.go", StartLine: 15, EndLine: 16, Title: "Role label ignores translations"}, true},
		{"four lines", Finding{ID: "b", Kind: KindBug, Path: "x.go", StartLine: 16, EndLine: 17}, true},
		{"different kind", Finding{ID: "b", Kind: KindSecurity, Path: "x.go", StartLine: 11, EndLine: 11}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FilterKnown([]Finding{tc.f}, known)
			if (len(got) == 1) != tc.want {
				t.Fatalf("got %#v", got)
			}
		})
	}
}

func TestFilterKnownMatchesSuffixedInstanceID(t *testing.T) {
	known := []Finding{{ID: "abc123-2", Kind: KindBug, Path: "x.go", StartLine: 10, EndLine: 12}}
	far := Finding{ID: "abc123", Kind: KindBug, Path: "x.go", StartLine: 20, EndLine: 21}
	if got := FilterKnown([]Finding{far}, known); len(got) != 0 {
		t.Fatalf("same base fingerprint with a suffix was not treated as known: %#v", got)
	}
	other := Finding{ID: "def456", Kind: KindBug, Path: "x.go", StartLine: 20, EndLine: 21}
	if got := FilterKnown([]Finding{other}, known); len(got) != 1 {
		t.Fatalf("different fingerprint was filtered: %#v", got)
	}
}
