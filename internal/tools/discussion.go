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

const discussionSchema = `{"type":"object","additionalProperties":false,"required":["number","kind"],"properties":{"number":{"type":"integer","minimum":1},"kind":{"type":"string","enum":["body","comments","reviews"]},"page":{"type":"integer","minimum":1,"maximum":20},"keyword":{"type":"string","maxLength":128},"offset":{"type":"integer","minimum":0},"cursor":{"type":"string"}}}`

// Discussions belongs to one review, including its endpoint retries.
type Discussions struct {
	client        *gh.Client
	owner, repo   string
	pr            int
	prs           map[int]bool
	bodies        map[int]gh.DiscussionComment
	mu            sync.RWMutex
	pages         map[string]discussionPage
	pending       map[string]*cacheFlight[discussionPage]
	reviewPages   map[string]reviewPage
	reviewPending map[string]*cacheFlight[reviewPage]
	requests      atomic.Int32
	failed        atomic.Bool
}

func NewDiscussions(client *gh.Client, owner, repo string, pr int, bodies map[int]gh.DiscussionComment) *Discussions {
	prs := make(map[int]bool)
	if pr > 0 {
		prs[pr] = true
	}
	return &Discussions{
		client:        client,
		owner:         owner,
		repo:          repo,
		pr:            pr,
		prs:           prs,
		bodies:        bodies,
		pages:         make(map[string]discussionPage),
		pending:       make(map[string]*cacheFlight[discussionPage]),
		reviewPages:   make(map[string]reviewPage),
		reviewPending: make(map[string]*cacheFlight[reviewPage]),
	}
}

// MarkPRs registers authorized same-repository pull request numbers so
// read_discussion exposes /pull/{n} URLs and kind=reviews for them.
func (d *Discussions) MarkPRs(numbers ...int) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.prs == nil {
		d.prs = make(map[int]bool)
	}
	for _, n := range numbers {
		if n > 0 {
			d.prs[n] = true
		}
	}
}

func (d *Discussions) isPR(number int) bool {
	if number <= 0 {
		return false
	}
	if number == d.pr {
		return true
	}
	d.mu.RLock()
	ok := d.prs[number]
	d.mu.RUnlock()
	return ok
}

func (d *Discussions) MarkIncomplete() { d.failed.Store(true) }

func (d *Discussions) Incomplete() bool { return d != nil && d.failed.Load() }

type discussionPage struct {
	rows       []gh.DiscussionComment
	contiguous bool
}

type discussionRow struct {
	ID        int64
	EntryKind string
	State     string
	CommitID  string
	Path      string
	Line      int
	Outdated  bool
	Side      string
	InReplyTo int64
	Author    string
	Body      string
	CreatedAt string
	UpdatedAt string
}

type reviewPage struct {
	rawReviews      []gh.DiscussionReview
	rawComments     []gh.DiscussionReviewComment
	rows            []discussionRow
	reviewsChecked  bool
	commentsChecked bool
	reviewsErr      string
	commentsErr     string
	contiguous      bool
	skippedEmpty    int
}

func (d *Discussions) fetchPage(ctx context.Context, number, page int) ([]gh.DiscussionComment, error) {
	if d.requests.Add(1) > 20 {
		return nil, fmt.Errorf("discussion request limit reached")
	}
	return d.client.DiscussionPage(ctx, d.owner, d.repo, number, page)
}

func (d *Discussions) fetchReviewsPage(ctx context.Context, number, page int) ([]gh.DiscussionReview, error) {
	if d.requests.Add(1) > 20 {
		return nil, fmt.Errorf("discussion request limit reached")
	}
	return d.client.PullReviewsPage(ctx, d.owner, d.repo, number, page)
}

func (d *Discussions) fetchReviewCommentsPage(ctx context.Context, number, page int) ([]gh.DiscussionReviewComment, error) {
	if d.requests.Add(1) > 20 {
		return nil, fmt.Errorf("discussion request limit reached")
	}
	return d.client.PullReviewCommentsPage(ctx, d.owner, d.repo, number, page)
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

func (d *Discussions) reviews(ctx context.Context, number, page int) (reviewPage, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	key := fmt.Sprintf("%d/%d", number, page)
	return loadFlight(ctx, &d.mu, d.reviewPages, d.reviewPending, nil, key, func(ctx context.Context) (reviewPage, error) {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		d.mu.RLock()
		prev, hasPrev := d.reviewPages[fmt.Sprintf("%d/%d", number, page-1)]
		d.mu.RUnlock()

		wantReviews := page == 1 || !hasPrev || prev.reviewsErr != "" || len(prev.rawReviews) == 20
		wantComments := page == 1 || !hasPrev || prev.commentsErr != "" || len(prev.rawComments) == 20

		var rawReviews []gh.DiscussionReview
		var reviewsErr error
		var rawComments []gh.DiscussionReviewComment
		var commentsErr error

		var wg sync.WaitGroup
		if wantReviews {
			wg.Go(func() {
				rawReviews, reviewsErr = d.fetchReviewsPage(ctx, number, page)
			})
		}
		if wantComments {
			wg.Go(func() {
				rawComments, commentsErr = d.fetchReviewCommentsPage(ctx, number, page)
			})
		}
		wg.Wait()

		if (wantReviews && reviewsErr != nil) && (!wantComments || commentsErr != nil) {
			return reviewPage{}, reviewsErr
		}
		if (wantComments && commentsErr != nil) && (!wantReviews || reviewsErr != nil) {
			return reviewPage{}, commentsErr
		}

		res := reviewPage{
			rawReviews:      rawReviews,
			rawComments:     rawComments,
			reviewsChecked:  wantReviews && reviewsErr == nil,
			commentsChecked: wantComments && commentsErr == nil,
			contiguous:      page == 1,
		}
		if wantReviews && reviewsErr != nil {
			res.reviewsErr = gh.IssueReadError(reviewsErr)
		}
		if wantComments && commentsErr != nil {
			res.commentsErr = gh.IssueReadError(commentsErr)
		}

		if page > 1 && hasPrev && prev.contiguous && prev.reviewsErr == "" && prev.commentsErr == "" {
			ok := true
			if len(prev.rawReviews) == 20 && res.reviewsChecked {
				current, err := d.fetchReviewsPage(ctx, number, page-1)
				if err != nil || !slices.Equal(prev.rawReviews, current) {
					ok = false
				}
			}
			if ok && len(prev.rawComments) == 20 && res.commentsChecked {
				current, err := d.fetchReviewCommentsPage(ctx, number, page-1)
				if err != nil || !slices.Equal(prev.rawComments, current) {
					ok = false
				}
			}
			res.contiguous = ok
		}

		filtered, skipped := gh.FilterDiscussionReviews(rawReviews)
		res.skippedEmpty = skipped
		res.rows = make([]discussionRow, 0, len(filtered)+len(rawComments))
		for _, r := range filtered {
			res.rows = append(res.rows, discussionRow{
				ID:        r.ID,
				EntryKind: "review",
				State:     r.State,
				CommitID:  r.CommitID,
				Author:    r.Author,
				Body:      r.Body,
				CreatedAt: r.SubmittedAt,
				UpdatedAt: r.SubmittedAt,
			})
		}
		for _, c := range rawComments {
			line := c.Line
			outdated := false
			if line <= 0 && c.OriginalLine > 0 {
				line = c.OriginalLine
				outdated = true
			}
			commitID := c.CommitID
			if commitID == "" {
				commitID = c.OriginalCommitID
			}
			res.rows = append(res.rows, discussionRow{
				ID:        c.ID,
				EntryKind: "review_comment",
				CommitID:  commitID,
				Path:      c.Path,
				Line:      line,
				Outdated:  outdated,
				Side:      c.Side,
				InReplyTo: c.InReplyToID,
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				UpdatedAt: c.UpdatedAt,
			})
		}
		return res, nil
	})
}

type discussionEntry struct {
	URL       string `json:"url"`
	Kind      string `json:"kind,omitempty"`
	State     string `json:"state,omitempty"`
	CommitID  string `json:"commit_id,omitempty"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Outdated  bool   `json:"outdated,omitempty"`
	Side      string `json:"side,omitempty"`
	InReplyTo int64  `json:"in_reply_to,omitempty"`
	Author    string `json:"author"`
	Created   string `json:"created_at"`
	Updated   string `json:"updated_at"`
	Text      string `json:"untrusted_text"`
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
	body, hasBody := d.bodies[q.Number]
	isCurrentPR := q.Number == d.pr
	if !isCurrentPR && !hasBody {
		return "Outside authorized discussion scope", nil
	}
	isPR := d.isPR(q.Number)
	resource := "issues"
	if isPR {
		resource = "pull"
	}
	out := discussionResult{Source: fmt.Sprintf("https://github.com/%s/%s/%s/%d", d.owner, d.repo, resource, q.Number), Page: q.Page, Entries: []discussionEntry{}}
	var rows []discussionRow
	switch q.Kind {
	case "body":
		if q.Page != 1 {
			return "Discussion bodies are only available on page 1", nil
		}
		if !hasBody {
			return "Pull request description is already included in the prompt above; use kind=comments or kind=reviews for PR discussion.", nil
		}
		rows = []discussionRow{{
			Author:    body.Author,
			Body:      body.Body,
			CreatedAt: body.CreatedAt,
			UpdatedAt: body.UpdatedAt,
		}}
		if isPR {
			out.Coverage = "Pull request description only"
		} else {
			out.Coverage = "Issue body only"
		}
	case "comments":
		page, err := d.comments(ctx, q.Number, q.Page)
		if err != nil {
			d.MarkIncomplete()
			return fmt.Sprintf("%s comments page %d unavailable (%s); coverage unknown. Continue code review and note uncertainty.", out.Source, q.Page, gh.IssueReadError(err)), nil
		}
		out.Coverage = "Only this page of ordinary comments, up to 20; no other pages searched"
		rows = make([]discussionRow, len(page.rows))
		for i, c := range page.rows {
			rows[i] = discussionRow{
				ID:        c.ID,
				Author:    c.Author,
				Body:      c.Body,
				CreatedAt: c.CreatedAt,
				UpdatedAt: c.UpdatedAt,
			}
		}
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
	case "reviews":
		if !isPR {
			return "Only pull requests have reviews; use kind=body or kind=comments for issues", nil
		}
		page, err := d.reviews(ctx, q.Number, q.Page)
		if err != nil {
			d.MarkIncomplete()
			return fmt.Sprintf("%s reviews page %d unavailable (%s); coverage unknown. Continue code review and note uncertainty.", out.Source, q.Page, gh.IssueReadError(err)), nil
		}
		out.Coverage = "Only this page of submitted PR reviews and inline review comments (up to 20 each); no other pages searched"
		if page.skippedEmpty > 0 {
			out.Coverage += fmt.Sprintf("; %d empty review shell(s) skipped", page.skippedEmpty)
		}
		if page.reviewsErr != "" {
			d.MarkIncomplete()
			out.Coverage += fmt.Sprintf(". Review summaries unavailable (%s)", page.reviewsErr)
		}
		if page.commentsErr != "" {
			d.MarkIncomplete()
			out.Coverage += fmt.Sprintf(". Inline review comments unavailable (%s)", page.commentsErr)
		}
		if !page.contiguous {
			d.MarkIncomplete()
			out.Coverage += ". Cross-page coverage incomplete: reviews may have shifted. Start a fresh review and reread from page 1."
		}
		rows = page.rows
		if len(page.rawReviews) == 20 || len(page.rawComments) == 20 {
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
func (out discussionResult) cursor(rows []discussionRow, kind, keyword string, offset int) string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode([]any{out.Source, kind, out.Page, keyword, offset})
	for _, row := range rows {
		_ = enc.Encode(row)
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (row discussionRow) matchesKeyword(filter string) bool {
	if filter == "" {
		return true
	}
	if strings.Contains(strings.ToLower(row.Body), filter) {
		return true
	}
	if row.Path != "" && strings.Contains(strings.ToLower(row.Path), filter) {
		return true
	}
	if row.State != "" && strings.Contains(strings.ToLower(row.State), filter) {
		return true
	}
	return false
}

func (out discussionResult) render(rows []discussionRow, kind, keyword string, offset, limit int) (string, error) {
	out.Scanned = len(rows)
	filter := strings.ToLower(keyword)
	matches := make([]discussionRow, 0, len(rows))
	for _, row := range rows {
		if row.matchesKeyword(filter) {
			matches = append(matches, row)
		}
	}
	out.Matches = len(matches)
	// Offset counts UTF-8 bytes across matching bodies, plus one separator per entry.
	pos := 0
	wrapper := out
	wrapper.NextPage = 20
	wrapper.NextOffset = 1 << 20
	wrapper.NextCursor = strings.Repeat("x", 44)
	wrapperBytes, _ := json.Marshal(wrapper)
	budget := min(limit, 16000) - len(wrapperBytes) - 32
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
			switch row.EntryKind {
			case "review":
				link += fmt.Sprintf("#pullrequestreview-%d", row.ID)
			case "review_comment":
				link += fmt.Sprintf("#discussion_r%d", row.ID)
			default:
				link += fmt.Sprintf("#issuecomment-%d", row.ID)
			}
		}
		entry := discussionEntry{
			URL:       link,
			Kind:      row.EntryKind,
			State:     row.State,
			CommitID:  row.CommitID,
			Path:      row.Path,
			Line:      row.Line,
			Outdated:  row.Outdated,
			Side:      row.Side,
			InReplyTo: row.InReplyTo,
			Author:    row.Author,
			Created:   row.CreatedAt,
			Updated:   row.UpdatedAt,
		}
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
