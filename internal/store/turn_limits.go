package store

import "fmt"

// TurnLimits counts completed model turns, including the final answer.
// Zero-valued fields inherit defaults so existing configs need no migration.
type TurnLimits struct {
	FirstReminder  int `json:"first_reminder,omitempty"`
	SecondReminder int `json:"second_reminder,omitempty"`
	Max            int `json:"max,omitempty"`
}

func (s TurnLimits) Resolved() TurnLimits {
	if s.Max == 0 {
		s.Max = 20
	}
	// The agent reserves the last two turns for tool-free completion.
	if s.Max >= 5 {
		if s.SecondReminder == 0 {
			s.SecondReminder = min(s.Max-s.Max/4, s.Max-3)
		}
		if s.FirstReminder == 0 && s.SecondReminder > 0 {
			s.FirstReminder = min(s.Max/2, s.SecondReminder-1)
		}
	}
	return s
}

func (s TurnLimits) Validate() error {
	s = s.Resolved()
	if s.Max < 5 || s.FirstReminder < 1 || s.SecondReminder <= s.FirstReminder || s.SecondReminder > s.Max-3 {
		return fmt.Errorf("expected 1 <= first_reminder < second_reminder <= max - 3 (got %d, %d, %d)", s.FirstReminder, s.SecondReminder, s.Max)
	}
	return nil
}

// ReviewerTurns schedules independent, recurring reminders for each reviewer.
// It does not restrict how many turns a reviewer may take.
type ReviewerTurns struct {
	FirstReminder int `json:"first_reminder,omitempty"`
	Interval      int `json:"interval,omitempty"`
}

func (r ReviewerTurns) Resolved() ReviewerTurns {
	if r.FirstReminder == 0 {
		r.FirstReminder = 10
	}
	if r.Interval == 0 {
		r.Interval = 5
	}
	return r
}

func (r ReviewerTurns) Validate() error {
	if r.FirstReminder < 0 || r.Interval < 0 {
		return fmt.Errorf("first_reminder and interval must be nonnegative")
	}
	return nil
}
