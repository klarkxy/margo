package tray

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
)

type gitHubAuthUIState struct {
	repoRefreshLogin string
	repoRetryAt      time.Time

	loaded          bool
	loading         bool
	discovering     bool
	busy            bool
	pollingWeb      bool
	legacy          bool
	importPanelOpen bool
	tokenPanelOpen  bool
	tokenInput      string
	tokenGen        uint64
	copiedCode      string
	gen             uint64
	status          api.GitHubAuthStatus
	loadErr         error
	actionErr       string
	lastWebSession  string
	lastWebState    gh.WebLoginState
}

func missingGitHubAuthRoute(err error) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

func (m *Model) clearGitHubAuthSecrets() {
	m.ghAuth.tokenInput = ""
	m.ghAuth.tokenPanelOpen = false
	m.ghAuth.tokenGen++
	m.ghAuth.copiedCode = ""
}

func (m *Model) gitHubAuthSnapshot() (api.GitHubAuthStatus, bool, bool, bool, bool, string, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.ghAuth.status
	st.Accounts = append([]api.GitHubManagedAccount(nil), st.Accounts...)
	st.DefaultGH = append([]gh.DefaultGHAccount(nil), st.DefaultGH...)
	loadErrText := ""
	if m.ghAuth.loadErr != nil {
		loadErrText = m.ghAuth.loadErr.Error()
	}
	return st, m.ghAuth.loaded, m.ghAuth.discovering, m.ghAuth.busy, m.ghAuth.legacy, m.ghAuth.actionErr, loadErrText
}

// A changed inventory login can retry immediately. Throttle redraws for the same login.
func (m *Model) refreshRepoIdentity(login string) {
	m.mu.Lock()
	cooling := strings.EqualFold(m.ghAuth.repoRefreshLogin, login) && time.Now().Before(m.ghAuth.repoRetryAt)
	if m.ghAuth.pollingWeb || m.ghAuth.loading || m.ghAuth.busy || cooling {
		m.mu.Unlock()
		return
	}
	m.ghAuth.repoRefreshLogin = login
	m.ghAuth.repoRetryAt = time.Now().Add(30 * time.Second)
	m.mu.Unlock()
	m.loadGitHubAuthStatus(true, false)
}

func (m *Model) ensureGitHubAuthStatus() {
	m.loadGitHubAuthStatus(false, false)
}

func (m *Model) syncConfigAfterGitHubMutation(ctx context.Context) {
	m.cfgOpMu.Lock()
	defer m.cfgOpMu.Unlock()
	snap, err := m.client.Config(ctx)
	m.mu.Lock()
	m.cfgGen++
	m.clearDiscoveryLocked()
	if m.applyConfigReadLocked(snap, err, nil) {
		m.cfgSaveTip = ""
		m.cfgApplyErr = nil
		m.stopAutoPostErr = nil
	}
	m.mu.Unlock()
}

func (m *Model) loadGitHubAuthStatus(force, discoverGH bool) {
	m.mu.Lock()
	if m.ghAuth.legacy || m.ghAuth.pollingWeb {
		m.mu.Unlock()
		return
	}
	if !force && !discoverGH && (m.ghAuth.loaded || m.ghAuth.loading || m.ghAuth.busy) {
		m.mu.Unlock()
		return
	}
	if discoverGH && m.ghAuth.discovering {
		m.mu.Unlock()
		return
	}
	m.ghAuth.loading = true
	if discoverGH {
		m.ghAuth.discovering = true
	}
	m.ghAuth.gen++
	gen := m.ghAuth.gen
	m.mu.Unlock()

	go func() {
		timeout := refreshTimeout
		if discoverGH {
			timeout = 10 * time.Second
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		st, err := m.client.GitHubAuth(ctx, false, discoverGH)

		shouldRefreshModel := false
		startPoll := false

		m.mu.Lock()
		if m.ghAuth.gen != gen {
			if discoverGH {
				m.ghAuth.discovering = false
			}
			m.mu.Unlock()
			return
		}
		m.ghAuth.loading = false
		if err == nil && st.IdentityError == "" && strings.EqualFold(st.VerifiedLogin, m.ghAuth.repoRefreshLogin) {
			m.ghAuth.repoRefreshLogin = ""
		}
		if discoverGH {
			m.ghAuth.discovering = false
		}
		if missingGitHubAuthRoute(err) {
			m.ghAuth.legacy = true
			m.ghAuth.loaded = true
			m.mu.Unlock()
			if m.Redraw != nil {
				m.Redraw()
			}
			return
		}
		var pollGen uint64
		if err != nil {
			m.ghAuth.loadErr = err
			m.ghAuth.loaded = true
		} else {
			if !discoverGH && len(st.DefaultGH) == 0 && len(m.ghAuth.status.DefaultGH) > 0 && st.DefaultGHError == "" {
				st.DefaultGH = m.ghAuth.status.DefaultGH
			}
			prevSession := m.ghAuth.lastWebSession
			prevState := m.ghAuth.lastWebState
			m.ghAuth.lastWebSession = st.WebLogin.SessionID
			m.ghAuth.lastWebState = st.WebLogin.State
			if st.WebLogin.State == gh.WebLoginSucceeded && (prevSession != st.WebLogin.SessionID || prevState != gh.WebLoginSucceeded) {
				shouldRefreshModel = true
			}
			m.ghAuth.status = st
			m.ghAuth.loadErr = nil
			m.ghAuth.loaded = true
			if st.WebLogin.InProgress() && !m.ghAuth.pollingWeb {
				m.ghAuth.pollingWeb = true
				pollGen = m.ghAuth.gen
				startPoll = true
			}
		}
		m.mu.Unlock()

		if shouldRefreshModel {
			rctx, rcancel := context.WithTimeout(context.Background(), refreshTimeout)
			m.syncConfigAfterGitHubMutation(rctx)
			_, _ = m.Refresh(rctx)
			rcancel()
		}
		if startPoll {
			go m.pollGitHubWebLogin(pollGen)
		}
		if m.Redraw != nil {
			m.Redraw()
		}
	}()
}

func (m *Model) pollGitHubWebLogin(gen uint64) {
	defer func() {
		m.mu.Lock()
		if m.ghAuth.gen == gen {
			m.ghAuth.pollingWeb = false
		}
		m.mu.Unlock()
	}()
	consecutiveErrs := 0
	for {
		time.Sleep(800 * time.Millisecond)
		m.mu.Lock()
		stale := m.ghAuth.gen != gen
		m.mu.Unlock()
		if stale {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		st, err := m.client.GitHubAuth(ctx, false, false)
		cancel()
		if err != nil {
			consecutiveErrs++
			if consecutiveErrs < 3 {
				continue
			}
			m.mu.Lock()
			if m.ghAuth.gen == gen {
				m.ghAuth.actionErr = err.Error()
				m.ghAuth.pollingWeb = false
				if m.ghAuth.status.WebLogin.InProgress() {
					m.ghAuth.status.WebLogin.State = gh.WebLoginFailed
					m.ghAuth.status.WebLogin.Error = err.Error()
				}
			}
			m.mu.Unlock()
			if m.Redraw != nil {
				m.Redraw()
			}
			return
		}
		consecutiveErrs = 0
		completed := false
		m.mu.Lock()
		if m.ghAuth.gen != gen {
			m.mu.Unlock()
			return
		}
		if len(st.DefaultGH) == 0 && len(m.ghAuth.status.DefaultGH) > 0 && st.DefaultGHError == "" {
			st.DefaultGH = m.ghAuth.status.DefaultGH
		}
		prevState := m.ghAuth.lastWebState
		m.ghAuth.lastWebSession = st.WebLogin.SessionID
		m.ghAuth.lastWebState = st.WebLogin.State
		m.ghAuth.status = st
		m.ghAuth.loaded = true
		if st.WebLogin.State == gh.WebLoginSucceeded && prevState != gh.WebLoginSucceeded {
			completed = true
		}
		stillRunning := st.WebLogin.InProgress()
		if !stillRunning {
			m.ghAuth.pollingWeb = false
		}
		m.mu.Unlock()

		if completed {
			rctx, rcancel := context.WithTimeout(context.Background(), refreshTimeout)
			m.syncConfigAfterGitHubMutation(rctx)
			_, _ = m.Refresh(rctx)
			rcancel()
		}
		if m.Redraw != nil {
			m.Redraw()
		}
		if !stillRunning {
			return
		}
	}
}

func (m *Model) runGitHubAuthMutation(op func(context.Context) (api.GitHubAuthStatus, error)) {
	m.mu.Lock()
	if m.ghAuth.busy {
		m.mu.Unlock()
		return
	}
	m.ghAuth.busy = true
	m.ghAuth.loading = false
	m.ghAuth.pollingWeb = false
	m.ghAuth.actionErr = ""
	m.ghAuth.gen++
	m.mu.Unlock()

	// Cancel, sign-in and account switches all discard any typed token or
	// one-time code so a later frame or account never exposes stale secrets.
	m.clearGitHubAuthSecrets()

	m.Run(func(ctx context.Context) error {
		callCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		st, err := op(callCtx)

		startPoll := false
		var pollGen uint64
		m.mu.Lock()
		m.ghAuth.busy = false
		if err != nil {
			m.ghAuth.actionErr = err.Error()
			if m.ghAuth.status.WebLogin.InProgress() && !m.ghAuth.pollingWeb {
				m.ghAuth.pollingWeb = true
				go m.pollGitHubWebLogin(m.ghAuth.gen)
			}
			m.mu.Unlock()
			return nil
		}
		if len(st.DefaultGH) == 0 && len(m.ghAuth.status.DefaultGH) > 0 && st.DefaultGHError == "" {
			st.DefaultGH = m.ghAuth.status.DefaultGH
		}
		m.ghAuth.gen++
		m.ghAuth.status = st
		m.ghAuth.loaded = true
		m.ghAuth.loadErr = nil
		m.ghAuth.lastWebSession = st.WebLogin.SessionID
		m.ghAuth.lastWebState = st.WebLogin.State
		if st.WebLogin.InProgress() && !m.ghAuth.pollingWeb {
			m.ghAuth.pollingWeb = true
			pollGen = m.ghAuth.gen
			startPoll = true
		}
		m.mu.Unlock()

		m.syncConfigAfterGitHubMutation(callCtx)
		if startPoll {
			go m.pollGitHubWebLogin(pollGen)
		}
		return nil
	})
}

func (m *Model) gitHubSourceBadge(source, mode string) (string, tone) {
	switch {
	case source == "keyring":
		return m.Text("ghAuthBadgeDedicated"), toneSuccess
	case strings.HasPrefix(source, "env:"):
		return m.Text("ghAuthBadgeEnv"), toneNeutral
	case source == "gh" && mode == "dedicated":
		return m.Text("ghAuthBadgeGHFallback"), toneWarning
	case source == "gh":
		return m.Text("ghAuthBadgeDefault"), toneNeutral
	case source == "none":
		return m.Text("ghAuthBadgeMissing"), toneDanger
	default:
		if mode == "dedicated" {
			return m.Text("ghAuthBadgeDedicated"), toneSuccess
		}
		return m.Text("ghAuthBadgeDefault"), toneNeutral
	}
}

func (m *Model) renderGitHubAccountPanel(c *ui.Context, cfgSnap api.ConfigSnapshot) {
	pal := pal(c)
	m.ensureGitHubAuthStatus()
	auth, loaded, discovering, busy, legacy, actionErr, loadErrText := m.gitHubAuthSnapshot()

	activeUser := cfgSnap.ActiveGitHubUser
	if activeUser == "" {
		activeUser = m.Text("cfgGitHubDefault")
	}

	ui.Column(c).
		Key("github-auth-panel").
		FillWidth().
		Padding(15, 18, 15, 18).
		Gap(10).
		Draw(func(p *ui.Painter, r ui.Rect) {
			drawPanel(p, r, pal.Surface, pal.Border)
		}).
		Children(func() {
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, m.Text("ghAuthSectionTitle")).FontSize(12).Bold().TextColor(pal.TextMuted)
				if loaded && !legacy {
					badgeText, badgeTone := m.gitHubSourceBadge(auth.Source, auth.Mode)
					uiBadge(c, badgeText, badgeTone)
				}
			})

			ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, fmt.Sprintf(m.Text("cfgGitHubActive"), activeUser)).FontSize(14).Bold().TextColor(pal.Text)
				if loaded && !legacy && auth.VerifiedLogin != "" && !strings.EqualFold(cfgSnap.ActiveGitHubUser, auth.VerifiedLogin) {
					ui.Text(c, fmt.Sprintf(m.Text("ghAuthVerifiedAs"), auth.VerifiedLogin)).FontSize(12).TextColor(pal.TextMuted)
				}
			})

			if cfgSnap.RestartRequired || loaded && !legacy && auth.RestartRequired {
				ui.Text(c, m.Text("cfgRestartNeeded")).Bold().TextColor(pal.Danger)
			}
			if legacy {
				ui.Text(c, m.Text("cfgAuthLegacyHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(3)
				return
			}
			if !loaded {
				ui.Text(c, m.Text("cfgCheckingIdentity")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)
			}

			ui.Text(c, m.Text("ghAuthIsolationHint")).FontSize(12).TextColor(pal.TextMuted).MaxLines(2)

			loginPending := auth.WebLogin.InProgress()
			if loginPending {
				ui.Text(c, m.Text("ghAuthWaitToImport")).FillWidth().FontSize(12).TextColor(pal.TextMuted)
			}
			blockedByDraft := m.cfgDirty || m.configSaveInFlight()
			if blockedByDraft {
				ui.Text(c, m.Text("ghAuthApplyFirst")).FontSize(12).TextColor(pal.Warning).MaxLines(2)
			}

			if actionErr != "" {
				ui.Text(c, actionErr).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			} else if loadErrText != "" {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
					ui.Text(c, loadErrText).FontSize(12).TextColor(pal.Danger).MaxLines(3).Grow(1)
					if uiButtonSmall(c, m.Text("refresh"), btnSecondary).Disabled(busy || loginPending).Clicked() {
						m.loadGitHubAuthStatus(true, false)
					}
				})
			} else if loaded && auth.IdentityError != "" {
				ui.Text(c, auth.IdentityError).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			} else if loaded && auth.WebLogin.State == gh.WebLoginFailed && auth.WebLogin.Error != "" {
				ui.Text(c, auth.WebLogin.Error).FontSize(12).TextColor(pal.Danger).MaxLines(3)
			}

			disabled := busy || blockedByDraft || !loaded

			if loaded && (len(auth.Accounts) > 0 || auth.Mode == "dedicated") {
				ui.Column(c).
					FillWidth().
					Padding(10, 12, 10, 12).
					Gap(6).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawPanel(p, r, pal.SurfaceMuted, pal.Border)
					}).
					Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Wrap().Gap(8).Children(func() {
							ui.Text(c, m.Text("ghAuthSavedAccounts")).FontSize(12).Bold().TextColor(pal.TextMuted).Grow(1)
							if auth.Mode == "dedicated" {
								if uiButtonSmall(c, m.Text("ghAuthUseDefault"), btnSecondary).Disabled(disabled).Clicked() {
									m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
										return m.client.SelectGitHubAccount(ctx, "")
									})
								}
							}
						})
						for _, acc := range auth.Accounts {
							account := acc
							ui.Row(c).Key("gh-acc:" + account.Login).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
								ui.Text(c, "@"+account.Login).FontSize(13).Bold().TextColor(pal.Text)
								if account.Source == "missing" || auth.Source != account.Source {
									srcLabel, srcTone := m.gitHubSourceBadge(account.Source, "dedicated")
									if account.Source == "missing" {
										srcLabel, srcTone = m.Text("ghAuthBadgeMissing"), toneDanger
									}
									uiBadge(c, srcLabel, srcTone)
								}
								if account.Active {
									uiBadge(c, m.Text("ghAuthCurrentBadge"), toneSuccess)
								}
								ui.Spacer(c)
								if !account.Active {
									if uiButtonSmall(c, m.Text("ghAuthSwitchUse"), btnSecondary).Disabled(disabled || account.Source == "missing").Clicked() {
										m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
											return m.client.SelectGitHubAccount(ctx, account.Login)
										})
									}
								}
								if uiButtonSmall(c, m.Text("ghAuthRemoveAccount"), btnDanger).Disabled(disabled).Clicked() {
									m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
										return m.client.DeleteGitHubAccount(ctx, account.Login)
									})
								}
							})
							if account.KeyStoreError != "" {
								ui.Text(c, account.KeyStoreError).FontSize(12).TextColor(pal.Danger).MaxLines(2)
							}
						}
					})
			}

			if loaded && auth.WebLogin.InProgress() {
				web := auth.WebLogin
				ui.Column(c).
					Key("gh-web-flow").
					FillWidth().
					Padding(10, 12, 10, 12).
					Gap(6).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawPanel(p, r, pal.SurfaceMuted, pal.Border)
					}).
					Children(func() {
						ui.Text(c, m.Text("ghAuthDeviceWaiting")).FontSize(12).Bold().TextColor(pal.Text)
						if web.UserCode != "" {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
								ui.Text(c, fmt.Sprintf(m.Text("ghAuthDeviceCode"), web.UserCode)).FontSize(14).Bold().TextColor(pal.Accent)
								copyLabel := m.Text("ghAuthCopyCode")
								if m.ghAuth.copiedCode == web.UserCode {
									copyLabel = m.Text("ghAuthCopiedCode")
								}
								if uiButtonSmall(c, copyLabel, btnSecondary).Clicked() {
									c.WriteClipboard(web.UserCode)
									m.ghAuth.copiedCode = web.UserCode
								}
								targetURL := web.VerificationURI
								if targetURL == "" {
									targetURL = "https://github.com/login/device"
								}
								ui.Link(c, m.Text("ghAuthOpenDeviceURL"), targetURL).TextColor(pal.Accent)
							})
						}
						ui.Row(c).FillWidth().Children(func() {
							if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Disabled(busy).Clicked() {
								sessionID := web.SessionID
								m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
									return m.client.CancelGitHubWebLogin(ctx, sessionID)
								})
							}
						})
					})
			}

			ui.Row(c).FillWidth().Gap(8).Wrap().Children(func() {
				browserDis := disabled || (loaded && auth.WebLogin.InProgress())
				browserVar := btnPrimary
				if browserDis {
					browserVar = btnSecondary
				}
				if uiButtonSmall(c, m.Text("ghAuthBrowserSignIn"), browserVar).Disabled(browserDis).Clicked() {
					m.ghAuth.copiedCode = ""
					m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
						return m.client.StartGitHubWebLogin(ctx)
					})
				}
				if uiButtonSmall(c, m.Text("ghAuthImportDefault"), btnSecondary).Disabled(disabled || loginPending).Clicked() {
					m.ghAuth.importPanelOpen = !m.ghAuth.importPanelOpen
					if m.ghAuth.importPanelOpen {
						m.loadGitHubAuthStatus(true, true)
					}
				}
				if uiButtonSmall(c, m.Text("ghAuthTokenSignIn"), btnSecondary).Disabled(disabled).Clicked() {
					if m.ghAuth.tokenPanelOpen {
						m.clearGitHubAuthSecrets()
					} else {
						m.ghAuth.tokenPanelOpen = true
					}
				}
			})

			if m.ghAuth.importPanelOpen {
				ui.Column(c).
					Key("gh-default-import").
					FillWidth().
					Padding(10, 12, 10, 12).
					Gap(6).
					Draw(func(p *ui.Painter, r ui.Rect) {
						drawPanel(p, r, pal.SurfaceMuted, pal.Border)
					}).
					Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().Children(func() {
							ui.Text(c, m.Text("ghAuthDefaultAccounts")).FontSize(12).Bold().TextColor(pal.TextMuted).Grow(1)
							if uiButtonSmall(c, m.Text("refresh"), btnSecondary).Disabled(discovering || busy || loginPending).Clicked() {
								m.loadGitHubAuthStatus(true, true)
							}
						})
						switch {
						case discovering:
							ui.Text(c, m.Text("ghAuthDiscovering")).FontSize(12).TextColor(pal.TextMuted)
						case auth.DefaultGHError != "":
							ui.Text(c, auth.DefaultGHError).FontSize(12).TextColor(pal.Danger).MaxLines(2)
						case len(auth.DefaultGH) == 0:
							ui.Text(c, m.Text("ghAuthNoDefaultFound")).FontSize(12).TextColor(pal.TextMuted)
						default:
							storedSet := map[string]bool{}
							for _, existing := range auth.Accounts {
								if existing.Source == "keyring" {
									storedSet[strings.ToLower(existing.Login)] = true
								}
							}
							for _, item := range auth.DefaultGH {
								cand := item
								ui.Row(c).Key("gh-def:" + cand.Login).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
									ui.Text(c, "@"+cand.Login).FontSize(13).Bold().TextColor(pal.Text)
									if cand.Active {
										uiBadge(c, m.Text("ghAuthDefaultActiveTag"), toneNeutral)
									}
									ui.Spacer(c)
									actionKey := "ghAuthImportAction"
									if storedSet[strings.ToLower(cand.Login)] {
										actionKey = "ghAuthReimportAction"
									}
									if uiButtonSmall(c, fmt.Sprintf(m.Text(actionKey), cand.Login), btnPrimary).Disabled(disabled || loginPending).Clicked() {
										login := cand.Login
										m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
											return m.client.ImportDefaultGitHub(ctx, login)
										})
									}
								})
							}
						}
					})
			}

			if m.ghAuth.tokenPanelOpen {
				tokenVal := m.ghAuth.tokenInput
				ui.Row(c).Key(fmt.Sprintf("gh-token-input:%d", m.ghAuth.tokenGen)).FillWidth().Gap(6).AlignItems(ui.End).Wrap().Children(func() {
					field := uiField(c, m.Text("ghAuthTokenLabel"), &tokenVal, "ghp_...").Password()
					if field.Changed() {
						m.ghAuth.tokenInput = tokenVal
					}
					trimmed := strings.TrimSpace(tokenVal)
					saveDis := disabled || trimmed == ""
					saveVar := btnPrimary
					if saveDis {
						saveVar = btnSecondary
					}
					if uiButtonSmall(c, m.Text("ghAuthSaveAndUse"), saveVar).Disabled(saveDis).Clicked() {
						submitted := trimmed
						m.runGitHubAuthMutation(func(ctx context.Context) (api.GitHubAuthStatus, error) {
							return m.client.LoginGitHubToken(ctx, submitted)
						})
					}
					if uiButtonSmall(c, m.Text("cancel"), btnSecondary).Clicked() {
						m.clearGitHubAuthSecrets()
					}
				})
			}
		})
}
