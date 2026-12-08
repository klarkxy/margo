package store

import "time"

type Pull struct {
	Repo              string     `json:"repo"`
	Number            int        `json:"number"`
	Title             string     `json:"title"`
	Author            string     `json:"author"`
	AuthorAssociation string     `json:"author_association"`
	HTMLURL           string     `json:"html_url"`
	HeadSHA           string     `json:"head_sha"`
	HeadSeenAt        *time.Time `json:"head_seen_at,omitempty"`
	Draft             bool       `json:"draft"`
	Tracked           bool       `json:"tracked"`
	Eligible          bool       `json:"eligible"`
	State             string     `json:"state"`
	UpdatedAt         *time.Time `json:"updated_at,omitempty"`
}

type OwnerWatchSnapshot struct {
	Private      []string             `json:"private,omitempty"`
	UnknownUntil map[string]time.Time `json:"unknown_until,omitempty"`
}
