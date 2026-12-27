package store

import "testing"

func TestResolveIntensity(t *testing.T) {
	for _, tc := range []struct{ configured, requested, want string }{
		{"", "", IntensityLight},
		{IntensityMedium, "", IntensityMedium},
		{IntensityMedium, IntensityHeavy, IntensityHeavy},
		{"", IntensityLight, IntensityLight},
	} {
		if got := ResolveIntensity(tc.configured, tc.requested); got != tc.want {
			t.Errorf("ResolveIntensity(%q, %q) = %q, want %q", tc.configured, tc.requested, got, tc.want)
		}
	}
}

func TestValidateRejectsUnknownIntensity(t *testing.T) {
	if ValidIntensity("extreme") {
		t.Fatal("extreme accepted")
	}
	for _, s := range []string{"", IntensityLight, IntensityMedium, IntensityHeavy} {
		if !ValidIntensity(s) {
			t.Errorf("%q rejected", s)
		}
	}
}
