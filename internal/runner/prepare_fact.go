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

// WithPreparePR carries a single dispatch's observation. Publication always reads live.
func WithPreparePR(ctx context.Context, host, identity string, pr gh.PR, started time.Time) context.Context {
	return context.WithValue(ctx, prepareFactKey{}, prepareFact{host, identity, pr, started})
}

func preparePR(ctx context.Context, client *gh.Client, req PRRequest, now time.Time) (gh.PR, error) {
	if err := ctx.Err(); err != nil {
		return gh.PR{}, err
	}
	if fact, ok := ctx.Value(prepareFactKey{}).(prepareFact); ok {
		host, id := client.ReadIdentity()
		pr := fact.pr
		age := now.Sub(fact.started)
		if host != "" && host == fact.host && id == fact.identity && age >= 0 && age < 5*time.Second &&
			pr.Matches(req.Owner, req.Repo, req.Number) && pr.State == "open" && pr.HeadSHA != "" &&
			(req.ExpectedHead == "" || strings.EqualFold(req.ExpectedHead, pr.HeadSHA)) {
			return pr, nil
		}
	}
	return client.GetPR(ctx, req.Owner, req.Repo, req.Number)
}
