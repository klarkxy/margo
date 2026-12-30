package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/runner"
	"github.com/klarkxy/margo/internal/secret"
	"github.com/klarkxy/margo/internal/store"
)

type GitHubManagedAccount struct {
	Login         string `json:"login"`
	Source        string `json:"source"`
	Active        bool   `json:"active"`
	KeyStoreError string `json:"key_store_error,omitempty"`
}

type GitHubAuthStatus struct {
	Mode            string                 `json:"mode"`
	ConfiguredUser  string                 `json:"configured_user,omitempty"`
	ActiveUser      string                 `json:"active_user,omitempty"`
	VerifiedLogin   string                 `json:"verified_login,omitempty"`
	Source          string                 `json:"source"`
	IdentityError   string                 `json:"identity_error,omitempty"`
	RestartRequired bool                   `json:"restart_required,omitempty"`
	GHAvailable     bool                   `json:"gh_available"`
	Accounts        []GitHubManagedAccount `json:"accounts"`
	DefaultGH       []gh.DefaultGHAccount  `json:"default_gh"`
	DefaultGHError  string                 `json:"default_gh_error,omitempty"`
	WebLogin        gh.WebLoginSnapshot    `json:"web_login"`
}

type cachedGitHubIdentity struct {
	client *gh.Client
	user   string
	token  string
	login  string
	err    string
	ready  bool
}

func (c cachedGitHubIdentity) matches(client *gh.Client) bool {
	return client != nil && c.ready && c.client == client && c.token == client.CurrentToken() &&
		strings.EqualFold(c.user, strings.TrimSpace(client.User))
}

func (h *Handler) currentGitHub() *gh.Client {
	h.githubMu.RLock()
	defer h.githubMu.RUnlock()
	return h.github
}

func (h *Handler) activeGitHubUser() string {
	c := h.currentGitHub()
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.User)
}

// The file may already name the target while the live client still uses
// another account. Without a client, activating a dedicated login always
// requires fresh consent, even when the configured name matches.
func (h *Handler) githubAccountChanges(configured, target string) bool {
	target = strings.TrimSpace(target)
	if cur := h.currentGitHub(); cur != nil {
		return !strings.EqualFold(strings.TrimSpace(cur.User), target)
	}
	return target != "" || strings.TrimSpace(configured) != ""
}

// Selecting default credentials builds a new client whose underlying token may
// belong to another GitHub user. Keep auto-post only when both the file and
// live client already used default credentials and both clients verify as the
// same login.
func (h *Handler) defaultGitHubAccountChanges(configured, prevLogin, nextLogin string, nextClient *gh.Client) bool {
	if h.githubAccountChanges(configured, "") || strings.TrimSpace(configured) != "" {
		return true
	}
	if nextClient == nil {
		return true
	}
	prevLogin = strings.TrimSpace(prevLogin)
	nextLogin = strings.TrimSpace(nextLogin)
	return prevLogin == "" || nextLogin == "" || !strings.EqualFold(prevLogin, nextLogin)
}

func (h *Handler) restartRequiredFor(cfg store.Config) bool {
	configured := strings.TrimSpace(cfg.GitHub.User)
	cur := h.currentGitHub()
	if cur == nil {
		return configured != "" && h.onGitHubChanged == nil && h.newGitHub == nil
	}
	return !strings.EqualFold(configured, strings.TrimSpace(cur.User))
}

func (h *Handler) githubEndpoint() (string, *http.Client) {
	if h.githubBaseURL != "" || h.githubHTTP != nil {
		return h.githubBaseURL, h.githubHTTP
	}
	if cur := h.currentGitHub(); cur != nil {
		return cur.BaseURL, cur.HTTP
	}
	return "", nil
}

func (h *Handler) buildClientForUser(ctx context.Context, user string) (*gh.Client, error) {
	user = strings.TrimSpace(user)
	if h.newGitHub != nil {
		return h.newGitHub(ctx, user)
	}
	client, err := gh.NewClientFor(ctx, user)
	if err != nil {
		return nil, err
	}
	baseURL, httpClient := h.githubEndpoint()
	if baseURL != "" {
		client.BaseURL = baseURL
	}
	if httpClient != nil {
		client.HTTP = httpClient
	}
	return client, nil
}

func (h *Handler) verifyTokenIdentity(ctx context.Context, token string) (string, error) {
	baseURL, httpClient := h.githubEndpoint()
	return gh.VerifyTokenIdentity(ctx, baseURL, httpClient, token)
}

func (h *Handler) swapGitHubClient(ctx context.Context, client *gh.Client, ghCfg store.GitHubConfig, verifiedLogin string) {
	h.githubMu.Lock()
	h.github = client
	if client != nil && verifiedLogin != "" {
		h.identityCache = cachedGitHubIdentity{
			client: client,
			user:   strings.TrimSpace(client.User),
			token:  client.CurrentToken(),
			login:  verifiedLogin,
			ready:  true,
		}
	} else {
		h.identityCache = cachedGitHubIdentity{}
	}
	h.githubMu.Unlock()

	if h.onGitHubChanged != nil {
		h.onGitHubChanged(ctx, client, ghCfg)
	}
	if h.engine != nil {
		h.engine.GitHubChanged()
		_, _ = h.engine.RefreshWatch(ctx)
	}
}

func (h *Handler) tryApplyConfiguredGitHub(ctx context.Context, ghCfg store.GitHubConfig) {
	if h.onGitHubChanged == nil && h.newGitHub == nil {
		return
	}
	h.authOpMu.Lock()
	defer h.authOpMu.Unlock()
	target := strings.TrimSpace(ghCfg.User)
	cur := h.currentGitHub()
	if cur != nil && strings.EqualFold(strings.TrimSpace(cur.User), target) {
		return
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client, err := h.buildClientForUser(verifyCtx, target)
	if err != nil {
		if target == "" {
			h.swapGitHubClient(ctx, nil, ghCfg, "")
		}
		return
	}
	verified := ""
	if target != "" {
		login, verr := client.VerifyIdentity(verifyCtx)
		if verr != nil {
			return
		}
		verified = login
	}
	h.swapGitHubClient(ctx, client, ghCfg, verified)
}

func (h *Handler) verifiedIdentity(ctx context.Context, force bool) (string, string) {
	cur := h.currentGitHub()
	if cur == nil {
		return "", ""
	}
	h.githubMu.RLock()
	cached := h.identityCache
	h.githubMu.RUnlock()
	if !force && cached.matches(cur) {
		return cached.login, cached.err
	}

	verifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	login, err := cur.VerifyIdentity(verifyCtx)
	trimmedLogin := strings.TrimSpace(login)
	errText := ""
	if err != nil {
		errText = llm.SanitizeErrorText(err.Error())
	} else if trimmedLogin != "" {
		h.githubMu.Lock()
		if h.github == cur {
			h.identityCache = cachedGitHubIdentity{
				client: cur,
				user:   strings.TrimSpace(cur.User),
				token:  cur.CurrentToken(),
				login:  trimmedLogin,
				ready:  true,
			}
		}
		h.githubMu.Unlock()
	}
	return trimmedLogin, errText
}

func activeCredentialSource(ctx context.Context, configuredUser string, cur *gh.Client) string {
	configuredUser = strings.TrimSpace(configuredUser)
	if configuredUser != "" {
		if stored, _ := gh.InspectStoredAccount(configuredUser); stored {
			return "keyring"
		}
		if cur != nil && strings.EqualFold(strings.TrimSpace(cur.User), configuredUser) {
			return "gh"
		}
		_, src, err := gh.ResolveTokenForUser(ctx, configuredUser)
		if err == nil && src != "" {
			return src
		}
		return "none"
	}
	_, src, err := gh.ResolveDefaultToken(ctx)
	if err == nil && src != "" {
		return src
	}
	if cur != nil && strings.TrimSpace(cur.CurrentToken()) != "" {
		return "gh"
	}
	return "none"
}

func normalizeGitHubLoginInput(raw string) (string, error) {
	login := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	if login == "" {
		return "", nil
	}
	if strings.ContainsAny(login, " \t\r\n/\\:@") {
		return "", fmt.Errorf("%w: invalid GitHub login %q", runner.ErrUsage, raw)
	}
	return login, nil
}

func (h *Handler) saveGitHubConfigLocked(configFile *ConfigFile, mutate func(cfg *store.Config)) (store.Config, error) {
	for attempt := 0; attempt < 2; attempt++ {
		cfg, rev, err := configFile.Load()
		if err != nil {
			return store.Config{}, err
		}
		mutate(&cfg)
		if _, err := configFile.Save(cfg, rev); err != nil {
			if errors.Is(err, store.ErrConfigConflict) && attempt == 0 {
				continue
			}
			return store.Config{}, err
		}
		return cfg, nil
	}
	return store.Config{}, store.ErrConfigConflict
}

func (h *Handler) activateDedicatedAccountLocked(ctx context.Context, configFile *ConfigFile, login, token string, saveSecret bool) error {
	login = strings.TrimSpace(login)
	if login == "" {
		return errors.New("GitHub login must not be empty")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var hadPrevSecret bool
	var prevSecret string
	rollbackSecret := func() {
		if !saveSecret {
			return
		}
		if hadPrevSecret {
			_ = secret.SetGitHub(login, prevSecret)
		} else {
			_ = secret.DeleteGitHub(login)
		}
	}
	if saveSecret {
		if existing, gerr := secret.GetGitHub(login); gerr == nil {
			hadPrevSecret = true
			prevSecret = existing
		}
		if err := secret.SetGitHub(login, token); err != nil {
			return fmt.Errorf("could not store the GitHub token in the OS credential store: %s", llm.SanitizeErrorText(err.Error()))
		}
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := h.buildClientForUser(verifyCtx, login)
	if err != nil {
		rollbackSecret()
		return err
	}
	verifiedLogin, err := client.VerifyIdentity(verifyCtx)
	if err != nil {
		rollbackSecret()
		return err
	}
	if saveSecret && !strings.EqualFold(verifiedLogin, login) {
		rollbackSecret()
		return fmt.Errorf("verified GitHub login %q did not match %q", verifiedLogin, login)
	}
	if saveSecret && verifiedLogin != login {
		if err := secret.SetGitHub(verifiedLogin, token); err != nil {
			rollbackSecret()
			return fmt.Errorf("could not store the GitHub token in the OS credential store: %s", llm.SanitizeErrorText(err.Error()))
		}
	}
	if err := ctx.Err(); err != nil {
		rollbackSecret()
		return err
	}
	saved, err := h.saveGitHubConfigLocked(configFile, func(cfg *store.Config) {
		if h.githubAccountChanges(cfg.GitHub.User, verifiedLogin) {
			cfg.DisableAllAutoPost()
		}
		cfg.GitHub.User = verifiedLogin
		cfg.GitHub.Accounts = store.AddGitHubAccount(cfg.GitHub.Accounts, verifiedLogin)
	})
	if err != nil {
		rollbackSecret()
		return err
	}
	h.swapGitHubClient(ctx, client, saved.GitHub, verifiedLogin)
	return nil
}

var resolveGitHubTokenForUser = gh.ResolveTokenForUser

func (h *Handler) buildGitHubAuthStatus(ctx context.Context, configFile *ConfigFile, forceVerify, discoverGH bool) (GitHubAuthStatus, error) {
	// A web login reports success only after it saved its account. Read the
	// login first so a success never pairs with the config from before it.
	webLogin := h.webLogin.Snapshot()
	cfg, _, err := configFile.Load()
	if err != nil {
		return GitHubAuthStatus{}, err
	}
	configured := strings.TrimSpace(cfg.GitHub.User)
	mode := "default"
	if configured != "" {
		mode = "dedicated"
	}
	cur := h.currentGitHub()
	activeUser := ""
	if cur != nil {
		activeUser = strings.TrimSpace(cur.User)
	}
	verifiedLogin, identityErr := h.verifiedIdentity(ctx, forceVerify)
	source := activeCredentialSource(ctx, configured, cur)
	if cur == nil && identityErr == "" {
		if configured != "" {
			identityErr = fmt.Sprintf("no active GitHub credentials for %q", configured)
		} else if source == "none" {
			identityErr = "no GitHub credentials configured"
		} else {
			identityErr = "GitHub credentials detected after startup; restart margo serve or select an account"
		}
	}

	managedNames := store.ManagedGitHubAccounts(cfg.GitHub)
	accounts := make([]GitHubManagedAccount, 0, len(managedNames))
	for _, name := range managedNames {
		stored, storeErr := gh.InspectStoredAccount(name)
		accSource := "missing"
		if stored {
			accSource = "keyring"
		} else if cur != nil && strings.EqualFold(activeUser, name) {
			accSource = "gh"
		} else {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if _, src, rerr := resolveGitHubTokenForUser(probeCtx, name); rerr == nil && src != "" && src != "none" {
				accSource = src
			}
			cancel()
		}
		accounts = append(accounts, GitHubManagedAccount{
			Login:         name,
			Source:        accSource,
			Active:        configured != "" && strings.EqualFold(configured, name),
			KeyStoreError: llm.SanitizeErrorText(storeErr),
		})
	}

	status := GitHubAuthStatus{
		Mode:            mode,
		ConfiguredUser:  configured,
		ActiveUser:      activeUser,
		VerifiedLogin:   verifiedLogin,
		Source:          source,
		IdentityError:   identityErr,
		RestartRequired: h.restartRequiredFor(cfg),
		GHAvailable:     gh.GHAvailable(),
		Accounts:        accounts,
		DefaultGH:       []gh.DefaultGHAccount{},
		WebLogin:        webLogin,
	}

	if discoverGH {
		ghCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		baseURL, httpClient := h.githubEndpoint()
		discovered, derr := gh.DefaultGHAccounts(ghCtx, baseURL, httpClient)
		cancel()
		if derr != nil {
			status.DefaultGHError = llm.SanitizeErrorText(derr.Error())
		} else if discovered != nil {
			status.DefaultGH = discovered
			status.GHAvailable = true
		}
	}
	return status, nil
}

func (h *Handler) registerGitHubAuth(configFile *ConfigFile) {
	if h.webLogin == nil {
		h.webLogin = &gh.WebLoginManager{}
	}
	if h.webLogin.Verify == nil {
		h.webLogin.Verify = func(ctx context.Context, token string) (string, error) {
			return h.verifyTokenIdentity(ctx, token)
		}
	}
	if h.webLogin.OnComplete == nil {
		h.webLogin.OnComplete = func(ctx context.Context, login, token string) error {
			h.authOpMu.Lock()
			defer h.authOpMu.Unlock()
			return h.activateDedicatedAccountLocked(ctx, configFile, login, token, true)
		}
	}

	if h.handoff.begin != nil {
		// Login completion may outlive both the HTTP request and a canceled
		// login session. Include the entire credential save and rollback.
		complete := h.webLogin.OnComplete
		h.webLogin.OnComplete = func(ctx context.Context, login, token string) error {
			h.handoff.writes.RLock()
			defer h.handoff.writes.RUnlock()
			if h.handoff.accepted.Load() {
				return errors.New("service is restarting")
			}
			return complete(ctx, login, token)
		}
	}

	h.mux.HandleFunc("GET /api/github/auth", func(w http.ResponseWriter, r *http.Request) {
		forceVerify := r.URL.Query().Get("verify") == "1"
		discoverGH := r.URL.Query().Get("discover_gh") == "1"
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, forceVerify, discoverGH)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("POST /api/github/auth/token", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Token string `json:"token"`
		}
		if !decode(w, r, &body) {
			return
		}
		token := strings.TrimSpace(body.Token)
		if token == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token must not be empty"})
			return
		}
		verifyCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		login, err := h.verifyTokenIdentity(verifyCtx, token)
		cancel()
		if err != nil {
			msg := strings.ReplaceAll(llm.SanitizeErrorText(err.Error()), token, "[redacted]")
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
			return
		}
		h.authOpMu.Lock()
		err = h.activateDedicatedAccountLocked(r.Context(), configFile, login, token, true)
		h.authOpMu.Unlock()
		if err != nil {
			msg := strings.ReplaceAll(llm.SanitizeErrorText(err.Error()), token, "[redacted]")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msg})
			return
		}
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, false)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("POST /api/github/auth/import", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Login string `json:"login"`
		}
		if !decode(w, r, &body) {
			return
		}
		targetLogin, err := normalizeGitHubLoginInput(body.Login)
		if err != nil {
			writeError(w, err)
			return
		}
		ghCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		token, err := gh.DefaultGHToken(ghCtx, targetLogin)
		if err != nil {
			cancel()
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": llm.SanitizeErrorText(err.Error())})
			return
		}
		verifiedLogin, err := h.verifyTokenIdentity(ghCtx, token)
		cancel()
		if err != nil {
			msg := strings.ReplaceAll(llm.SanitizeErrorText(err.Error()), token, "[redacted]")
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": msg})
			return
		}
		if targetLogin != "" && !strings.EqualFold(verifiedLogin, targetLogin) {
			writeJSON(w, http.StatusBadGateway, map[string]string{
				"error": fmt.Sprintf("default gh returned identity %q instead of %q", verifiedLogin, targetLogin),
			})
			return
		}
		h.authOpMu.Lock()
		err = h.activateDedicatedAccountLocked(r.Context(), configFile, verifiedLogin, token, true)
		h.authOpMu.Unlock()
		if err != nil {
			msg := strings.ReplaceAll(llm.SanitizeErrorText(err.Error()), token, "[redacted]")
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": msg})
			return
		}
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, true)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("POST /api/github/auth/web/start", func(w http.ResponseWriter, r *http.Request) {
		var body struct{}
		if !decode(w, r, &body) {
			return
		}
		_ = h.webLogin.Start(r.Context(), 1500*time.Millisecond)
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, false)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("POST /api/github/auth/web/cancel", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionID string `json:"session_id"`
		}
		if !decode(w, r, &body) {
			return
		}
		_ = h.webLogin.Cancel(strings.TrimSpace(body.SessionID))
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, false)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("POST /api/github/auth/select", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Login string `json:"login"`
		}
		if !decode(w, r, &body) {
			return
		}
		targetLogin, err := normalizeGitHubLoginInput(body.Login)
		if err != nil {
			writeError(w, err)
			return
		}
		h.authOpMu.Lock()
		if err := r.Context().Err(); err != nil {
			h.authOpMu.Unlock()
			writeError(w, err)
			return
		}
		if targetLogin != "" {
			err = h.activateDedicatedAccountLocked(r.Context(), configFile, targetLogin, "", false)
		} else {
			verifyCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			prevLogin := ""
			if cur := h.currentGitHub(); cur != nil && strings.TrimSpace(cur.User) == "" {
				prevToken := cur.CurrentToken()
				login, _ := h.verifiedIdentity(verifyCtx, false)
				if prevToken != "" && cur.CurrentToken() == prevToken {
					prevLogin = login
				}
			}
			client, cerr := h.buildClientForUser(verifyCtx, "")
			verified := ""
			if cerr == nil && client != nil {
				verified, _ = client.CurrentUser(verifyCtx)
			}
			cancel()
			if err := r.Context().Err(); err != nil {
				h.authOpMu.Unlock()
				writeError(w, err)
				return
			}
			var saved store.Config
			saved, err = h.saveGitHubConfigLocked(configFile, func(cfg *store.Config) {
				if h.defaultGitHubAccountChanges(cfg.GitHub.User, prevLogin, verified, client) {
					cfg.DisableAllAutoPost()
				}
				cfg.GitHub.User = ""
			})
			if err == nil {
				h.swapGitHubClient(r.Context(), client, saved.GitHub, verified)
			}
		}
		h.authOpMu.Unlock()
		if err != nil {
			writeError(w, err)
			return
		}
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, false)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})

	h.mux.HandleFunc("DELETE /api/github/auth/accounts/{login}", func(w http.ResponseWriter, r *http.Request) {
		rawLogin, uerr := url.PathUnescape(r.PathValue("login"))
		if uerr != nil {
			rawLogin = r.PathValue("login")
		}
		targetLogin, err := normalizeGitHubLoginInput(rawLogin)
		if err != nil || targetLogin == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid GitHub login is required"})
			return
		}
		h.authOpMu.Lock()
		var hadPrevSecret bool
		var prevSecret string
		if existing, gerr := secret.GetGitHub(targetLogin); gerr == nil {
			hadPrevSecret = true
			prevSecret = existing
		}
		// A logout may have expired while waiting for an invitation PATCH
		// or reading the rollback secret. Do not start a canceled mutation.
		if err := r.Context().Err(); err != nil {
			h.authOpMu.Unlock()
			writeError(w, err)
			return
		}
		if derr := secret.DeleteGitHub(targetLogin); derr != nil && !errors.Is(derr, secret.ErrNotFound) {
			h.authOpMu.Unlock()
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "could not delete the GitHub token from the OS credential store: " + llm.SanitizeErrorText(derr.Error()),
			})
			return
		}
		var wasActive bool
		saved, serr := h.saveGitHubConfigLocked(configFile, func(cfg *store.Config) {
			wasActive = strings.EqualFold(strings.TrimSpace(cfg.GitHub.User), targetLogin)
			cfg.GitHub.Accounts = store.RemoveGitHubAccount(cfg.GitHub.Accounts, targetLogin)
			if wasActive {
				cfg.GitHub.User = ""
				if cfg.AnyAutoPostEnabled() {
					cfg.DisableAllAutoPost()
				}
			}
		})
		if serr != nil && hadPrevSecret {
			_ = secret.SetGitHub(targetLogin, prevSecret)
		}
		if serr == nil && wasActive {
			verifyCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
			client, cerr := h.buildClientForUser(verifyCtx, "")
			verified := ""
			if cerr == nil && client != nil {
				verified, _ = client.CurrentUser(verifyCtx)
			}
			cancel()
			h.swapGitHubClient(r.Context(), client, saved.GitHub, verified)
		}
		h.authOpMu.Unlock()
		if serr != nil {
			writeError(w, serr)
			return
		}
		status, err := h.buildGitHubAuthStatus(r.Context(), configFile, false, false)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
	})
}
