package tools

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klarkxy/margo/internal/gh"
)

const discussionSchema = `{"type":"object","additionalProperties":false,"required":["number","kind"],"properties":{"number":{"type":"integer","minimum":1},"kind":{"type":"string","enum":["body","comments"]},"page":{"type":"integer","minimum":1,"maximum":20},"keyword":{"type":"string","maxLength":128},"offset":{"type":"integer","minimum":0},"cursor":{"type":"string"}}}`

// Discussions belongs to one review, including its endpoint retries.
type Discussions struct {
	client      *gh.Client
	owner, repo string
	pr          int
	bodies      map[int]gh.DiscussionComment
	mu          sync.RWMutex
	pages       map[string]discussionPage
	pending     map[string]*cacheFlight[discussionPage]
	requests    atomic.Int32
	failed      atomic.Bool
}

func NewDiscussions(client *gh.Client, owner, repo string, pr int, bodies map[int]gh.DiscussionComment) *Discussions {
	return &Discussions{
		client: client, owner: owner, repo: repo, pr: pr, bodies: bodies,
		pages:   make(map[string]discussionPage),
		pending: make(map[string]*cacheFlight[discussionPage]),
	}
}

func (d *Discussions) MarkIncomplete() { d.failed.Store(true) }

func (d *Discussions) Incomplete() bool { return d != nil && d.failed.Load() }

type discussionPage struct {
	rows       []gh.DiscussionComment
	contiguous bool
}

func (d *Discussions) fetchPage(ctx context.Context, number, page int) ([]gh.DiscussionComment, error) {
	if d.requests.Add(1) > 20 {
		return nil, fmt.Errorf("discussion request limit reached")
	}
	return d.client.DiscussionPage(ctx, d.owner, d.repo, number, page)
}

func (d *Discussions) comments(ctx context.Context, number, page int) (discussionPage, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	key := fmt.Sprintf("%d/%d", number, page)
	return loadFlight(ctx, &d.mu, d.pages, d.pending, nil, key, func(ctx context.Context) (discussionPage, error) {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		d.mu.RLock()
		prev := d.pages[fmt.Sprintf("%d/%d", number, page-1)]
		d.mu.RUnlock()
		rows, err := d.fetchPage(ctx, number, page)
		if err != nil {
			return discussionPage{}, err
		}
		result := discussionPage{rows: rows, contiguous: page == 1}
		// GitHub uses offsets. Recheck the preceding page after fetching this one
		// so a deletion before the boundary cannot silently skip a comment.
		if prev.contiguous && len(prev.rows) == 20 {
			current, err := d.fetchPage(ctx, number, page-1)
			result.contiguous = err == nil && slices.Equal(prev.rows, current)
		}
		return result, nil
	})
}

type discussionEntry struct {
	URL     string `json:"url"`
	Author  string `json:"author"`
	Created string `json:"created_at"`
	Updated string `json:"updated_at"`
	Text    string `json:"untrusted_text"`
}

type discussionResult struct {
	Source     string            `json:"source"`
	Coverage   string            `json:"coverage"`
	Page       int               `json:"page"`
	Scanned    int               `json:"scanned"`
	Matches    int               `json:"matches"`
	NextPage   int               `json:"next_page,omitempty"`
	NextCursor string            `json:"next_cursor,omitempty"`
	NextOffset int               `json:"next_offset,omitempty"`
	Entries    []discussionEntry `json:"entries"`
}

func (env Env) readDiscussion(ctx context.Context, raw json.RawMessage) (string, error) {
	d := env.Discussions
	if d == nil {
		return "GitHub discussion unavailable for this review", nil
	}
	var q struct {
		Number, Page, Offset  int
		Kind, Keyword, Cursor string
	}
	q.Page = 1
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF ||
		q.Number < 1 || q.Page < 1 || q.Page > 20 || q.Offset < 0 || utf8.RuneCountInString(q.Keyword) > 128 {
		return "Invalid discussion arguments", nil
	}
	body, linked := d.bodies[q.Number]
	resource := "issues"
	if q.Number == d.pr {
		resource = "pull"
		linked = false
	} else if !linked {
		return "Outside authorized discussion scope", nil
	}
	out := discussionResult{Source: fmt.Sprintf("https://github.com/%s/%s/%s/%d", d.owner, d.repo, resource, q.Number), Page: q.Page, Entries: []discussionEntry{}}
	var rows []gh.DiscussionComment
	switch q.Kind {
	case "body":
		if !linked || q.Page != 1 {
			return "Only linked requirement Issue bodies are available on page 1", nil
		}
		rows = []gh.DiscussionComment{body}
		out.Coverage = "Issue body only"
	case "comments":
		page, err := d.comments(ctx, q.Number, q.Page)
		if err != nil {
			d.MarkIncomplete()
			return fmt.Sprintf("%s comments page %d unavailable (%s); coverage unknown. Continue code review and note uncertainty.", out.Source, q.Page, gh.IssueReadError(err)), nil
		}
		out.Coverage = "Only this page of ordinary comments, up to 20; no other pages searched"
		rows = page.rows
		if !page.contiguous {
			d.MarkIncomplete()
			out.Coverage += ". Cross-page coverage incomplete: comments may have shifted. Start a fresh review and reread from page 1."
		}
		if len(rows) == 20 {
			if q.Page < 20 {
				out.NextPage = q.Page + 1
			} else {
				out.Coverage += "; page limit reached, more may exist"
			}
		}
	default:
		return "Invalid discussion kind", nil
	}
	if q.Offset > 0 && q.Cursor != out.cursor(rows, q.Kind, q.Keyword, q.Offset) {
		d.MarkIncomplete()
		return "Missing or stale discussion cursor. Coverage is uncertain. Discard earlier fragments and reread this page from offset 0 without a cursor.", nil
	}
	return out.render(rows, q.Kind, q.Keyword, q.Offset, env.cap())
}

// Include unfiltered rows so edits that change membership also invalidate a continuation.
func (out discussionResult) cursor(rows []gh.DiscussionComment, kind, keyword string, offset int) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode([]any{out.Source, kind, out.Page, keyword, offset})
	for _, row := range rows {
		_ = enc.Encode(row)
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (out discussionResult) render(rows []gh.DiscussionComment, kind, keyword string, offset, limit int) (string, error) {
	out.Scanned = len(rows)
	filter := strings.ToLower(keyword)
	matches := make([]gh.DiscussionComment, 0, len(rows))
	for _, row := range rows {
		if keyword == "" || strings.Contains(strings.ToLower(row.Body), filter) {
			matches = append(matches, row)
		}
	}
	out.Matches = len(matches)
	// Offset counts UTF-8 bytes across matching bodies, plus one separator per entry.
	pos := 0
	budget := min(limit, 16000) - 512
	for _, row := range matches {
		end := pos + len(row.Body) + 1
		if end <= offset {
			pos = end
			continue
		}
		start := max(0, offset-pos)
		text := row.Body[start:]
		if !utf8.ValidString(text) {
			return "Invalid offset; use next_offset", nil
		}
		link := out.Source
		if row.ID != 0 {
			link += fmt.Sprintf("#issuecomment-%d", row.ID)
		}
		entry := discussionEntry{link, row.Author, row.CreatedAt, row.UpdatedAt, ""}
		meta, _ := json.Marshal(entry)
		budget -= len(meta) + 1
		if budget < 24 {
			out.NextOffset = pos + start
			break
		}
		size := min(len(text), budget)
		for {
			for size > 0 && size < len(text) && !utf8.RuneStart(text[size]) {
				size--
			}
			encoded, _ := json.Marshal(text[:size])
			if len(encoded)-2 <= budget {
				budget -= len(encoded) - 2
				break
			}
			size /= 2
		}
		entry.Text = text[:size]
		out.Entries = append(out.Entries, entry)
		if size < len(text) {
			out.NextOffset = pos + start + size
			break
		}
		pos = end
	}
	if out.NextOffset > 0 {
		out.NextPage = 0
		out.NextCursor = out.cursor(rows, kind, keyword, out.NextOffset)
	}
	if len(out.Entries) == 0 && (out.Matches > 0 || offset != 0) {
		return "Invalid offset or output limit too small", nil
	}
	data, _ := json.Marshal(out)
	if len(data) > limit {
		return "Discussion output limit too small", nil
	}
	return string(data), nil
}
