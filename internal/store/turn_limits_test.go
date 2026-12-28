package store

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTurnLimitsConfig(t *testing.T) {
	IsolateUserDirsForTest(t)
	cfg := DefaultConfig()
	if got := cfg.SurveyTurns.Resolved(); got != (TurnLimits{10, 15, 20}) {
		t.Fatalf("default schedule = %+v", got)
	}
	if got := cfg.ReviewerTurns.Resolved(); got != (ReviewerTurns{10, 5}) {
		t.Fatalf("default reviewer schedule = %+v", got)
	}
	if data, err := json.Marshal(cfg); err != nil || strings.Contains(string(data), "_turns") {
		t.Fatalf("default config should omit survey_turns: %s, %v", data, err)
	}
	for _, tc := range []struct{ given, want TurnLimits }{
		{TurnLimits{Max: 5}, TurnLimits{1, 2, 5}},
		{TurnLimits{Max: 12}, TurnLimits{6, 9, 12}},
		{TurnLimits{Max: 32}, TurnLimits{16, 24, 32}},
		{TurnLimits{SecondReminder: 8}, TurnLimits{7, 8, 20}},
		{TurnLimits{4, 7, 12}, TurnLimits{4, 7, 12}},
	} {
		cfg.SurveyTurns = tc.given
		cfg.ReviewerTurns = ReviewerTurns{3, 6}
		if err := SaveConfig(cfg); err != nil {
			t.Fatal(err)
		}
		saved, err := LoadConfig()
		if err != nil || saved.ReviewerTurns != cfg.ReviewerTurns || saved.SurveyTurns != tc.given || saved.SurveyTurns.Resolved() != tc.want {
			t.Fatalf("schedule %+v: read %+v, want %+v, err=%v", tc.given, saved.SurveyTurns, tc.want, err)
		}
	}
	for _, bad := range []ReviewerTurns{{FirstReminder: -1}, {Interval: -1}} {
		cfg.ReviewerTurns = bad
		cfg.SurveyTurns = TurnLimits{}
		if len(ValidateConfigDraft(cfg)) == 0 || SaveConfig(cfg) == nil {
			t.Fatalf("accepted invalid reviewer schedule %+v", bad)
		}
	}
	cfg.ReviewerTurns = ReviewerTurns{}
	for _, bad := range []TurnLimits{{Max: -1}, {Max: 4}, {FirstReminder: -1}, {SecondReminder: -2}, {8, 8, 20}, {7, 5, 12}, {1, 10, 12}} {
		cfg.SurveyTurns = bad
		if len(ValidateConfigDraft(cfg)) == 0 || SaveConfig(cfg) == nil {
			t.Fatalf("accepted invalid schedule %+v", bad)
		}
	}
}
