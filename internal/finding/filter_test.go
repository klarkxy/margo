package finding

import "testing"

func TestFilterKnown(t *testing.T) {
	known := []Finding{{ID: "a", Kind: KindBug, Path: "x.go", StartLine: 10, EndLine: 12}}
	for _, tc := range []struct {
		name string
		f    Finding
		want bool
	}{
		{"same id", Finding{ID: "a", Kind: KindSecurity, Path: "y.go", StartLine: 1, EndLine: 1}, false},
		{"nearby", Finding{ID: "b", Kind: KindBug, Path: "x.go", StartLine: 15, EndLine: 16}, false},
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
