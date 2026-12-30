package tray

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/api"
)

func sameLogin(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// Older services may expose the active account only in the configuration.
// An empty configured user selects default credentials, whose verified login
// can still be nonempty.
func (s *Snapshot) activeUser() string {
	if user := strings.TrimSpace(s.Config.ActiveGitHubUser); user != "" || s.Config.RestartRequired {
		return user
	}
	return strings.TrimSpace(s.Config.Config.GitHub.User)
}

func (s *Snapshot) login() string {
	if !s.Online {
		return ""
	}
	if s.AuthLoaded {
		if login := strings.TrimSpace(s.Auth.VerifiedLogin); login != "" {
			return login
		}
		if user := strings.TrimSpace(s.Auth.ActiveUser); user != "" {
			return user
		}
	}
	return s.activeUser()
}

func configAccountChanged(prev, next *Snapshot) bool {
	return prev.ConfigLoaded && next.ConfigLoaded && (!sameLogin(prev.activeUser(), next.activeUser()) ||
		!sameLogin(prev.Config.Config.GitHub.User, next.Config.Config.GitHub.User))
}

func accountChanged(prev, next *Snapshot) bool {
	if prev.generation != next.generation || prev.Online != next.Online || configAccountChanged(prev, next) || !sameLogin(prev.login(), next.login()) {
		return true
	}
	// A pending snapshot already invalidated the prior credential mode.
	if !prev.accountPending && prev.AuthLoaded && next.AuthLoaded && credentialsChanged(prev.Auth, next.Auth) {
		return true
	}
	return prev.Inventory.Login != "" && next.Inventory.Login != "" && !sameLogin(prev.Inventory.Login, next.Inventory.Login)
}

func credentialsChanged(prev, next api.GitHubAuthStatus) bool {
	return !sameLogin(prev.ActiveUser, next.ActiveUser) || !sameLogin(prev.ConfiguredUser, next.ConfiguredUser)
}

func missingEndpoint(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Status == http.StatusNotFound
}

func deniedRead(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && (e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden)
}

func (s *Snapshot) withAuth(newer *Snapshot) *Snapshot {
	next := *s
	next.Auth, next.AuthLoaded, next.AuthErr = newer.Auth, newer.AuthLoaded, newer.AuthErr
	next.authAt, next.authSequence = newer.authAt, newer.authSequence
	return &next
}

func (s *Snapshot) forgetAuth() {
	s.Auth, s.AuthLoaded, s.AuthErr, s.authAt = api.GitHubAuthStatus{}, false, nil, time.Time{}
}

func (s *Snapshot) clearInventoryRead() {
	s.Inventory, s.InventoryLoaded, s.inventoryAt = api.WatchInventory{}, false, time.Time{}
}

func (s *Snapshot) forgetInventory() {
	s.clearInventoryRead()
	s.Status.RepoAccess, s.Status.WatchedRepos = nil, nil
}

func (s *Snapshot) forgetPulls() {
	// inbox also synthesizes rows from unpaired drafts.
	s.PRs, s.Drafts, s.Items, s.PRsStale, s.removed = nil, nil, nil, true, nil
	// A live read can finish alongside pulls from a previous account.
	s.Live, s.LiveLoaded, s.LiveErr = api.LiveSnapshot{}, false, nil
}

func (s *Snapshot) conflictingAccount() bool {
	login := s.login()
	if s.Auth.RestartRequired || s.Config.RestartRequired || s.Auth.IdentityError != "" || s.Auth.Source == "none" {
		return true
	}
	// Config and auth can straddle a return to default credentials,
	// including a default token resolving to the same verified login.
	if s.ConfigLoaded && s.ConfigErr == nil && s.AuthLoaded && s.AuthErr == nil &&
		s.activeUser() == "" && s.Config.Config.GitHub.User == "" &&
		(s.Auth.ActiveUser != "" || s.Auth.ConfiguredUser != "") {
		return true
	}
	if deniedRead(s.AuthErr) || deniedRead(s.ConfigErr) || deniedRead(s.InventoryErr) || deniedRead(s.PRsErr) || deniedRead(s.DraftErr) {
		return true
	}
	if login == "" && (s.AuthLoaded && s.Inventory.Login != "" ||
		s.AuthErr != nil && !missingEndpoint(s.AuthErr) || s.ConfigErr != nil && !missingEndpoint(s.ConfigErr)) {
		return true
	}
	for _, user := range []string{s.activeUser(), s.Config.Config.GitHub.User, s.Auth.ActiveUser, s.Auth.ConfiguredUser, s.Inventory.Login} {
		if login != "" && user != "" && !sameLogin(login, user) {
			return true
		}
	}
	for _, access := range s.Status.RepoAccess {
		if login != "" && access.Reviewer != "" && !sameLogin(login, access.Reviewer) {
			return true
		}
	}
	return false
}

// The requests in one poll can finish on opposite sides of a login change.
// Only the inventory names its owner. Unlabelled pulls and drafts must be
// read again after a transition, even when their requests succeeded.
func (s *Snapshot) reconcileAccount(prev *Snapshot, readAuth, readInventory bool, pullsVersion string) {
	if configAccountChanged(prev, s) && !readAuth {
		s.Auth, s.AuthLoaded, s.authAt = api.GitHubAuthStatus{}, false, time.Time{}
	}
	newVersion := s.Status.InventoryVersion != "" && s.Status.InventoryVersion != prev.Status.InventoryVersion
	if missingEndpoint(s.InventoryErr) || (newVersion || prev.accountPending) && s.InventoryErr != nil {
		// Drop the previous inventory but still check the freshly read
		// status, which can identify the reviewer even on a legacy daemon.
		s.clearInventoryRead()
	}
	changed := prev.Online && accountChanged(prev, s)
	if changed && (!readInventory || s.InventoryErr != nil || s.Inventory.Login == "" || s.login() == "") {
		s.forgetInventory()
	}
	// A versioned workbench can report an empty login during discovery.
	// Do not adopt its unowned permissions across an account boundary.
	unowned := s.Status.Workbench && s.InventoryLoaded && s.Inventory.InventoryVersion != "" &&
		s.Inventory.Login == "" && (prev.accountPending || prev.Inventory.Login != "" || newVersion)
	if unowned || s.conflictingAccount() {
		s.forgetInventory()
		s.forgetPulls()
		if !readAuth && !prev.accountPending {
			s.authAt = time.Time{}
		}
		s.accountPending = true
		return
	}
	// Unversioned responses remain usable with older services.
	version := s.Inventory.InventoryVersion
	mismatched := version != "" && s.Status.InventoryVersion != "" && version != s.Status.InventoryVersion
	if mismatched {
		s.forgetInventory()
	}
	if version != "" && pullsVersion != "" && version != pullsVersion {
		s.PRsStale = true
	}
	// A missing route on a legacy service does not invalidate a fresh
	// workbench response. A failed read cannot establish new ownership.
	waitingInventory := !s.InventoryLoaded && !missingEndpoint(s.InventoryErr)
	waitingAuth := s.AuthErr != nil && !missingEndpoint(s.AuthErr)
	waitingConfig := s.ConfigErr != nil && !missingEndpoint(s.ConfigErr)
	s.accountPending = changed || mismatched ||
		(newVersion || prev.accountPending) && (waitingInventory || waitingAuth || waitingConfig)
	if s.accountPending {
		s.Status.RepoAccess, s.Status.WatchedRepos = nil, nil
	}
	// A partial workbench still cannot authorize PR actions, but a confirmed
	// account can recover its batch receipts independently of those reads.
	if s.accountPending || s.PRsStale || prev.accountPending && (s.PRsErr != nil || s.DraftErr != nil) {
		rows := s.PRs
		s.forgetPulls()
		// On the first poll only, keep readable rows from a verified inventory
		// under the stale banner. Never carry drafts or live data across versions.
		if prev.generation == 0 && !prev.accountPending && !s.accountPending && readAuth && readInventory &&
			s.Status.Workbench && s.InventoryLoaded && s.Inventory.Repos != nil && s.PRsErr == nil &&
			s.InventoryErr == nil && version != "" && version == s.Status.InventoryVersion &&
			s.Auth.VerifiedLogin != "" && sameLogin(s.Auth.VerifiedLogin, s.Inventory.Login) {
			s.PRs = rows
		}
	}
}

// The poller can already have a new account queued for the next frame.
func (a *App) currentAccount(epoch uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.last == nil || a.last.accountEpoch == epoch
}

// UI thread. Leave pending configuration edits and unrelated pages intact.
func (a *App) resetAccountUI(login string) {
	a.resetAssistantFocus()
	a.settings.example = ""
	a.invalidateTargets()
	a.prs = prsPage{split: a.prs.split, history: historyPage{account: login}}
	p := &a.repos
	p.selected, p.query, p.table = "", "", sortedTable{}
	p.clearInvite()
	p.adding, p.discovery, p.name = false, false, ""
	p.rule.preview, p.rule.showPreview = api.WatchPreview{}, false
	p.rule.result, p.rule.resultConfig, p.rule.errorText = nil, nil, ""
	a.cfg.confirm = nil
	a.cfg.typing, a.cfg.queued = nil, nil
	a.cfg.rollback = nil
	a.cfg.reconfirm = a.cfg.dirty()
	if a.cfg.dirty() {
		a.cfg.manualDraft = true
	}
	a.settings.github = accountForm{}
}

// Apply an explicit result immediately, and invalidate reads already in
// flight without waiting on the poller's network calls.
func (a *App) applyAccount(action string, auth api.GitHubAuthStatus, epoch uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snap.accountEpoch != epoch || a.last != nil && a.last.accountEpoch != epoch {
		return false
	}
	s := *a.snap
	s.Auth, s.AuthLoaded, s.AuthErr, s.authAt = auth, true, nil, time.Now()
	s.authSequence++
	// Removing a saved, inactive credential leaves the active client intact.
	mutated := action == "switch" || action == "import" || action == "token" || credentialsChanged(a.snap.Auth, auth)
	if mutated || !sameLogin(a.snap.login(), s.login()) || auth.IdentityError != "" || auth.RestartRequired || auth.Source == "none" {
		s.Config, s.ConfigLoaded = api.ConfigSnapshot{}, false
		s.forgetInventory()
		s.forgetPulls()
		s.PRsErr, s.DraftErr, s.InventoryErr = nil, nil, nil
		s.accountEpoch++
		s.accountPending = true
		a.resetAccountUI(s.login())
		a.notify = notifyTracker{}
		a.last = &s
		a.summary = summarize(&s)
	} else if a.last != nil {
		// The poller can already have newer workbench data queued.
		a.last = a.last.withAuth(&s)
	} else {
		a.last = &s
	}
	a.snap = &s
	return true
}
