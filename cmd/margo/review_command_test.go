package main

import "testing"

func TestResolvePlan(t *testing.T) {
	tests := []struct {
		name       string
		configPlan string
		flagPlan   string
		want       string
	}{
		{name: "flag overrides config", configPlan: "groups", flagPlan: "survey", want: "survey"},
		{name: "config plan", configPlan: "groups", want: "groups"},
		{name: "default survey", want: "survey"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolvePlan(tc.configPlan, tc.flagPlan); got != tc.want {
				t.Fatalf("resolvePlan(%q, %q) = %q, want %q", tc.configPlan, tc.flagPlan, got, tc.want)
			}
		})
	}
}
