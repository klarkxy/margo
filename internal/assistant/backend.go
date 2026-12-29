package assistant

import (
	"context"
	"iter"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// Backend exposes the Margo service capabilities the assistant tools operate on.
type Backend interface {
	LoadConfig() (cfg store.Config, revision string, activeRevision string, err error)
	SaveConfig(ctx context.Context, next store.Config, revision string) (saved store.Config, newRevision string, err error)
	PreviewWatch(cfg store.Config, revision string) (WatchPreview, error)
	TestRules(cfg store.Config, ref, author string) ([]store.EffectiveSetting, error)

	Status(ctx context.Context) (any, error)
	ListProviders(ctx context.Context) (any, error)
	ListRepos(ctx context.Context, filter, query string) (any, error)
	ListPulls(ctx context.Context, filter, repo, query string, limit int) (any, error)
	GetPRDetail(ctx context.Context, pr string, focus *Focus) (any, error)
	GetUsage(ctx context.Context, window string) (any, error)

	SetPaused(ctx context.Context, paused bool) error
	RequestReview(ctx context.Context, pr string, params state.ReviewParams) (key string, id string, err error)
	RetryReview(ctx context.Context, pr string, params state.ReviewParams) (key string, id string, err error)
	BatchRetryFailed(ctx context.Context, repo string) (any, error)
	CancelReview(ctx context.Context, pr string) error
	RefreshWatch(ctx context.Context) (any, error)

	PreparePostDraft(ctx context.Context, draftID string, drop []string) (*PreparedPost, error)
	ExecutePostDraft(ctx context.Context, p PreparedPost) (any, error)
	PrepareDiscardDraft(ctx context.Context, draftID string) (*PreparedDiscard, error)
	ExecuteDiscardDraft(ctx context.Context, draftID string) error
	PrepareAcceptInvitation(ctx context.Context, repo string) (*PreparedInvitation, error)
	ExecuteAcceptInvitation(ctx context.Context, p PreparedInvitation) (any, error)
}

// StreamFunc abstracts LLM resolution and streaming for tests.
type StreamFunc func(ctx context.Context, cfg store.Config, selection string, req llm.Request) (resolvedModel string, stream iter.Seq2[llm.Event, error], err error)
