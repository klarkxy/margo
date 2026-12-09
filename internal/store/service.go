package store

import "time"

type OwnerWatchSnapshot struct {
	Private      []string             `json:"private,omitempty"`
	UnknownUntil map[string]time.Time `json:"unknown_until,omitempty"`
}
