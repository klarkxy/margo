package followup

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
)

var ErrInvalidTrigger = errors.New("invalid recheck evidence")

var ErrThreadClosed = errors.New("review thread resolved")

// VerifyReply checks the queued evidence against GitHub immediately before a reply.
func VerifyReply(ctx context.Context, c *gh.Client, login string, viewer int64, q Recheck) error {
	return verifyReply(ctx, c, login, viewer, q, nil)
}

// FilterReply removes definitively invalid members before model input. Posting
// still requires every member of the resulting draft to pass verification.
func FilterReply(ctx context.Context, c *gh.Client, login string, viewer int64, q Recheck, head string, excluded map[int64]bool) (Recheck, error) {
	live := q
	live.Head = head
	err := verifyReply(ctx, c, login, viewer, live, excluded)
	if err != nil && !errors.Is(err, ErrThreadClosed) {
		return Recheck{}, err
	}
	var valid []Trigger
	for _, t := range q.Triggers {
		if !excluded[t.CommentID] {
			valid = append(valid, t)
		}
	}
	if len(valid) != len(q.Triggers) {
		key := q.Key()
		q.inboxKey = &key
		q.Triggers = valid
	}
	return q, err
}

func verifyReply(ctx context.Context, c *gh.Client, login string, viewer int64, q Recheck, excluded map[int64]bool) (err error) {
	k := q.PR
	if c == nil || login == "" || viewer <= 0 || q.RootID <= 0 || q.Head == "" || len(q.Triggers) == 0 || k.Number <= 0 || k.Owner == "" || k.Repo == "" {
		return errors.New("incomplete reply evidence")
	}
	ctx = gh.WithReadClass(ctx, gh.ReadFollowup)
	token := c.CurrentToken()
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		} else if token != c.CurrentToken() {
			err = errors.New("GitHub credential changed during reply verification")
		}
	}()
	user, err := c.FreshIdentity(ctx)
	if err != nil {
		return err
	}
	if user.ID != viewer || !strings.EqualFold(user.Login, login) {
		return errors.New("reply publisher changed")
	}
	pr, err := c.GetPR(ctx, k.Owner, k.Repo, k.Number)
	if err != nil {
		return err
	}
	if pr.State != "open" || pr.Locked || !pr.Matches(k.Owner, k.Repo, k.Number) || pr.HeadSHA != q.Head {
		return errors.New("pull request changed or locked")
	}
	comments, err := c.ListPullComments(ctx, k.Owner, k.Repo, k.Number)
	if err != nil {
		return err
	}
	live := make(map[int64]gh.PullComment, len(comments))
	for _, r := range comments {
		if _, duplicate := live[r.ID]; duplicate {
			return errors.New("ambiguous pull request comment")
		}
		live[r.ID] = r
	}
	if root := live[q.RootID]; root.InReplyToID != 0 || root.AuthorID != viewer {
		return fmt.Errorf("%w: missing or foreign review root", ErrInvalidTrigger)
	}
	valid := 0
	var authCache recheckAuthCache
	for _, t := range q.Triggers {
		r := live[t.CommentID]
		_, command := ParseRecheck(r.Body)
		if !command || t.CommentID <= 0 || r.InReplyToID != q.RootID || r.AuthorID != t.AuthorID || r.Body != t.Body || t.UpdatedAt.IsZero() || !r.LastUpdatedAt.Equal(t.UpdatedAt) {
			if excluded == nil {
				return fmt.Errorf("%w: recheck trigger changed", ErrInvalidTrigger)
			}
			excluded[t.CommentID] = true
			continue
		}
		allowed, err := authCache.canRecheck(ctx, c, pr, r)
		if err != nil {
			return err
		}
		if !allowed {
			if excluded == nil {
				return fmt.Errorf("%w: recheck author no longer authorized", ErrInvalidTrigger)
			}
			excluded[t.CommentID] = true
			continue
		}
		valid++
	}
	if valid == 0 {
		return ErrInvalidTrigger
	}
	open, err := c.ReplyOpen(ctx, k.Owner, k.Repo, k.Number, q.RootID)
	if errors.Is(err, gh.ErrReplyUnavailable) {
		return fmt.Errorf("%w: %w", ErrInvalidTrigger, err)
	}
	if err != nil {
		return err
	}
	if !open {
		return ErrThreadClosed
	}
	return ctx.Err()
}
