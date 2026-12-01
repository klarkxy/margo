package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/finding"
)

type DraftExcluded struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type PostRecord struct {
	ReviewID int64     `json:"review_id"`
	HTMLURL  string    `json:"html_url"`
	PostedAt time.Time `json:"posted_at"`
	Dropped  []string  `json:"dropped,omitempty"`
}

type Draft struct {
	ID                   string            `json:"id"`
	Owner                string            `json:"owner"`
	Repo                 string            `json:"repo"`
	Number               int               `json:"number"`
	Title                string            `json:"title"`
	HTMLURL              string            `json:"html_url"`
	BaseSHA              string            `json:"base_sha"`
	HeadSHA              string            `json:"head_sha"`
	Model                string            `json:"model"`
	Effort               string            `json:"effort"`
	Plan                 string            `json:"plan"`
	Language             string            `json:"language"`
	CreatedAt            time.Time         `json:"created_at"`
	Findings             []finding.Finding `json:"findings"`
	Excluded             []DraftExcluded   `json:"excluded,omitempty"`
	LogDir               string            `json:"log_dir,omitempty"`
	IncompleteDirections []string          `json:"incomplete_directions,omitempty"`
	Posted               *PostRecord       `json:"posted,omitempty"`
}

func draftsDir() (string, error) {
	cache, err := CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "drafts"), nil
}

func validDraftID(id string) error {
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid draft id %q", id)
	}
	return nil
}

func draftPath(id string) (string, error) {
	if err := validDraftID(id); err != nil {
		return "", err
	}
	dir, err := draftsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id+".json"), nil
}

func nextDraftID(d Draft) (string, error) {
	head := d.HeadSHA
	if len(head) > 7 {
		head = head[:7]
	}
	base := fmt.Sprintf("%s-%d-%s", strings.ToLower(d.Repo), d.Number, head)
	for k := 1; ; k++ {
		id := fmt.Sprintf("%s-%d", base, k)
		path, err := draftPath(id)
		if err != nil {
			return "", err
		}
		_, err = os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
	}
}

func SaveDraft(d *Draft) error {
	if d == nil {
		return fmt.Errorf("draft is nil")
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now()
	}
	if d.ID == "" {
		id, err := nextDraftID(*d)
		if err != nil {
			return err
		}
		d.ID = id
	}
	path, err := draftPath(d.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func LoadDraft(id string) (Draft, error) {
	var d Draft
	path, err := draftPath(id)
	if err != nil {
		return d, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return Draft{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return d, nil
}

func ListDrafts() ([]Draft, error) {
	dir, err := draftsDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]Draft, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		d, err := LoadDraft(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func DeleteDraft(id string) error {
	path, err := draftPath(id)
	if err != nil {
		return err
	}
	return os.Remove(path)
}
