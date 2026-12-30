package runner

import (
	"context"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

type prepareFactKey struct{}
type prepareFact struct {
	host, identity string
	pr             gh.PR
	started        time.Time
}

const preparePRFreshWindow = 5 * time.Second

// WithPreparePR carries a single dispatch's observation. Publication always reads live.
func WithPreparePR(ctx context.Context, host, identity string, pr gh.PR, started time.Time) context.Context {
	return context.WithValue(ctx, prepareFactKey{}, prepareFact{host, identity, pr, started})
}

// PreparePRFresh uses the response time, including time spent waiting for
// admission. Both the engine and the runner must reject an expired detail.
func PreparePRFresh(received, now time.Time) bool {
	age := now.Sub(received)
	return age >= 0 && age < preparePRFreshWindow
}

// PreparePRRemaining returns how much of the preflight freshness window remains.
func PreparePRRemaining(received, now time.Time) time.Duration {
	age := now.Sub(received)
	if age < 0 || age >= preparePRFreshWindow {
		return 0
	}
	return preparePRFreshWindow - age
}

type fastNoOpCheckedKey struct{}
type fastNoOpCheckedFact struct {
	host, identity string
	owner, repo    string
	number         int
	headSHA        string
	baselineID     string
}

// WithFastNoOpChecked records that engine preflight already evaluated the
// zero-fetch no-op check for this exact pull revision and baseline so the
// runner can fall straight through to Git without duplicating compare reads.
func WithFastNoOpChecked(ctx context.Context, host, identity, owner, repo string, number int, headSHA, baselineID string) context.Context {
	return context.WithValue(ctx, fastNoOpCheckedKey{}, fastNoOpCheckedFact{
		host:       host,
		identity:   identity,
		owner:      owner,
		repo:       repo,
		number:     number,
		headSHA:    headSHA,
		baselineID: baselineID,
	})
}

func fastNoOpAlreadyChecked(ctx context.Context, client *gh.Client, req PRRequest, headSHA, baselineID string) bool {
	if client == nil || headSHA == "" || baselineID == "" {
		return false
	}
	fact, ok := ctx.Value(fastNoOpCheckedKey{}).(fastNoOpCheckedFact)
	if !ok {
		return false
	}
	host, id := client.ReadIdentity()
	return host != "" && host == fact.host && id == fact.identity &&
		strings.EqualFold(req.Owner, fact.owner) && strings.EqualFold(req.Repo, fact.repo) &&
		req.Number == fact.number && strings.EqualFold(headSHA, fact.headSHA) &&
		baselineID == fact.baselineID
}

func preparePR(ctx context.Context, client *gh.Client, req PRRequest, now time.Time) (gh.PR, error) {
	pr, _, err := preparePRWithTime(ctx, client, req, now)
	return pr, err
}

func preparePRWithTime(ctx context.Context, client *gh.Client, req PRRequest, now time.Time) (gh.PR, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return gh.PR{}, time.Time{}, err
	}
	if fact, ok := ctx.Value(prepareFactKey{}).(prepareFact); ok {
		host, id := client.ReadIdentity()
		pr := fact.pr
		if host != "" && host == fact.host && id == fact.identity && PreparePRFresh(fact.started, now) &&
			pr.Matches(req.Owner, req.Repo, req.Number) && pr.State == "open" && pr.HeadSHA != "" &&
			(req.ExpectedHead == "" || strings.EqualFold(req.ExpectedHead, pr.HeadSHA)) {
			return pr, fact.started, nil
		}
	}
	pr, err := client.GetPR(ctx, req.Owner, req.Repo, req.Number)
	return pr, time.Now(), err
}
