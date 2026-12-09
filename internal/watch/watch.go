package watch

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

const maxPollConcurrency = 8

// MaxPollConcurrency bounds concurrent repo fetches and access probes.
const MaxPollConcurrency = maxPollConcurrency

// OwnerSnapshots persists per-owner visibility snapshots.
type OwnerSnapshots interface {
	LoadOwnerWatchSnapshot(owner string) (*store.OwnerWatchSnapshot, error)
	SaveOwnerWatchSnapshot(owner string, snapshot store.OwnerWatchSnapshot) error
}

// PullsCache keeps the GitHub ETag/page cache text per lowercase repo.
type PullsCache interface {
	GetPullsCache(repo string) (string, error)
	SavePullsCache(repo, cache string) error
}

type Options struct {
	GitHub *gh.Client
	Owners OwnerSnapshots
	Pulls  PullsCache
	Now    func() time.Time
	Logf   func(format string, args ...any)
	// Wake is called when access recovery makes new work possible.
	Wake func()
	// OpenRepos lazily lists open-pull repos grouped by lowercase owner (used
	// during owner discovery). Nil means none.
	OpenRepos func() (map[string][]string, error)
}

// Watcher observes GitHub: identity, owner discovery, repo access, open pull
// lists and checks state. It holds no service or database dependencies.
type Watcher struct {
	github    *gh.Client
	owners    OwnerSnapshots
	pulls     PullsCache
	now       func() time.Time
	logf      func(format string, args ...any)
	wake      func()
	openRepos func() (map[string][]string, error)

	mu                     sync.Mutex
	ownersMu               sync.Mutex
	checksCache            map[string]headChecksEntry
	checksLogged           map[string]bool
	user                   string
	initialAccessProbed    bool
	repoAccess             map[string]gh.RepoAccess
	discovered             map[string][]gh.Repo
	discoveryAt            map[string]time.Time
	discoveryAuthoritative map[string]bool
	vanishedPrivate        map[string]bool
	vanishedUnknown        map[string]time.Time
	pendingReconcile       map[string]bool
	health                 Health
	logged                 map[string]string
}

func New(opts Options) *Watcher {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.Wake == nil {
		opts.Wake = func() {}
	}
	return &Watcher{
		github: opts.GitHub, owners: opts.Owners, pulls: opts.Pulls,
		now: opts.Now, logf: opts.Logf, wake: opts.Wake, openRepos: opts.OpenRepos,
		discovered: map[string][]gh.Repo{}, discoveryAt: map[string]time.Time{}, discoveryAuthoritative: map[string]bool{},
	}
}

func (w *Watcher) logOnce(key string, err error) {
	w.mu.Lock()
	if err == nil {
		delete(w.logged, key)
		w.mu.Unlock()
		return
	}
	if w.logged == nil {
		w.logged = map[string]string{}
	}
	msg := err.Error()
	if w.logged[key] == msg {
		w.mu.Unlock()
		return
	}
	w.logged[key] = msg
	w.mu.Unlock()
	w.logf("%s", msg)
}

// BlockedInterval is the re-probe interval for blocked repos, for the legacy
// tick interval shortening.
func (w *Watcher) BlockedInterval() time.Duration { return blockedAccessInterval }

// SetGitHub replaces the GitHub client, e.g. in tests or after an identity
// change, and resets the cached identity.
func (w *Watcher) SetGitHub(c *gh.Client) {
	w.mu.Lock()
	w.github = c
	w.user = ""
	w.mu.Unlock()
}

// GitHub returns the current client.
func (w *Watcher) GitHub() *gh.Client {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.github
}

func splitRepo(name string) (string, string, bool) {
	owner, repo, ok := strings.Cut(name, "/")
	return owner, repo, ok && owner != "" && repo != ""
}

// CurrentUser returns the cached review-account login, fetching it once.
func (w *Watcher) CurrentUser(ctx context.Context) (string, error) {
	w.mu.Lock()
	user := w.user
	ghClient := w.github
	w.mu.Unlock()
	if user != "" {
		return user, nil
	}
	if ghClient == nil {
		return "", errors.New("github client not configured")
	}
	user, err := ghClient.CurrentUser(ctx)
	if err != nil {
		return "", err
	}
	w.mu.Lock()
	if w.github == ghClient {
		w.user = user
	}
	w.mu.Unlock()
	return user, nil
}

func RepoExcluded(cfg store.Config, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, repo := range cfg.Repos {
		if strings.EqualFold(strings.TrimSpace(repo.Name), name) && repo.EffectiveWatchMode() == store.RepoWatchExclude {
			return true
		}
	}
	return false
}

func WatchedOwners(cfg store.Config) []string {
	seen := map[string]bool{}
	var owners []string
	for _, raw := range cfg.Watch.Owners {
		owner := strings.TrimSpace(raw)
		key := strings.ToLower(owner)
		if owner == "" || seen[key] {
			continue
		}
		seen[key] = true
		owners = append(owners, owner)
	}
	return owners
}

func DiscoveredRepoName(owner string, repo gh.Repo) string {
	if repo.FullName == "" && repo.Name != "" {
		return owner + "/" + repo.Name
	}
	return repo.FullName
}
