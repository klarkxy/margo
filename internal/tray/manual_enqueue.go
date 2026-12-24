package tray

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

// manualInput belongs to the view. A review started from a list row can
// temporarily use the same editor without consuming a pasted-link draft.
type manualInput struct {
	enqueuePR, selectedEnqRepo            string
	enqueueEffortIdx, enqueueIntensityIdx int
	enqueueFull, enqueueOverridesOpen     bool
	autoRepo, requireRepoChoice           bool
	manualRepoLogin, manualRepoQuery      string
	pendingAutoRepo                       string
}

func (m *Model) openManualOverrides(item PRItem) {
	if m.manualEnqueueBusy() {
		return
	}
	// Keep the user's own draft aside while a row editor temporarily uses the
	// same panel, even when the link editor was already open.
	if m.suspendedInput == nil {
		draft := m.manualInput
		m.suspendedInput = &draft
	}
	m.enqueueAdvOpen = true
	m.enqueueFormSession++
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
	m.enqueueRepeatAllowed = false
	m.enqueueOverridesOpen = true
	m.manualInput = manualInput{enqueuePR: prRef(item.Repo, item.Number), enqueueOverridesOpen: true}
	m.mu.Lock()
	m.activePage = PageRuns
	m.notification = nil
	m.compactDetail = false
	m.mu.Unlock()
}

type manualEnqueueForm struct {
	input, repo       string
	effort, intensity int
	full              bool
}

type manualEnqueueResult struct {
	form         manualEnqueueForm
	requestedKey state.PRKey
	key          state.PRKey
	revision     uint64
	session      uint64
	fromRow      bool
	err          error
}

// The form itself is owned by the view. Never update its input controls from
// the goroutine that submits the request.
func (m *Model) manualEnqueueForm() manualEnqueueForm {
	return manualEnqueueForm{
		input: m.enqueuePR, repo: m.selectedEnqRepo,
		effort: m.enqueueEffortIdx, intensity: m.enqueueIntensityIdx,
		full: m.enqueueFull,
	}
}

// Opening the link editor from a row is also a session change. Cancel or
// navigation can still leave a busy session; its result is settled later.
func (m *Model) setManualReviewOpen(open bool) {
	if m.enqueueAdvOpen == open && (!open || m.suspendedInput == nil || m.manualEnqueueBusy()) {
		return
	}
	m.enqueueAdvOpen = open
	if m.suspendedInput != nil {
		m.manualInput = *m.suspendedInput
		m.suspendedInput = nil
	}
	m.enqueueFormSession++
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
	m.enqueueRepeatAllowed = false
	if open {
		m.mu.Lock()
		m.activePage = PageRuns
		m.notification = nil
		m.compactDetail = false
		m.mu.Unlock()
	}
}

func (m *Model) manualEnqueueEdited() {
	m.enqueueFormRevision++
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
	m.enqueueRepeatAllowed = false
}

func (m *Model) manualEnqueueBusy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enqueueInFlight
}

func (m *Model) applyManualEnqueueResult() (inFlight bool, err error) {
	m.mu.Lock()
	inFlight, result := m.enqueueInFlight, m.enqueueResult
	m.enqueueResult = nil
	m.mu.Unlock()
	if result == nil {
		return inFlight, m.enqueueFormError
	}
	if !m.enqueueAdvOpen || result.session != m.enqueueFormSession ||
		result.revision != m.enqueueFormRevision || result.form != m.manualEnqueueForm() {
		// An earlier success must not clear the current draft. Remember its
		// PR so pressing Submit again cannot replace the accepted request.
		if result.err == nil {
			if result.fromRow {
				m.enqueueRowAccepted = result.requestedKey
			} else {
				m.enqueueEarlierAccepted = result.requestedKey
			}
		}
		return inFlight, m.enqueueFormError
	}
	m.enqueueFormError = result.err
	if result.err == nil {
		m.manualInput = manualInput{}
		m.enqueueSuccess = result.key.String()
		if !result.fromRow {
			m.enqueueEarlierAccepted = state.PRKey{}
			m.enqueueRowAccepted = state.PRKey{}
		}
	}
	return inFlight, m.enqueueFormError
}

// A row receipt can arrive after navigation, when a different, already
// accepted link is back in the editor. Guard both canonical targets until
// the pasted draft is consumed; switching editors never grants a repeat.
func (m *Model) manualAlreadyAccepted(key state.PRKey) bool {
	return key == m.enqueueEarlierAccepted || key == m.enqueueRowAccepted
}

func (m *Model) prepareManualEnqueue() func(context.Context) error {
	form := m.manualEnqueueForm()
	raw := strings.TrimSpace(form.input)
	if raw == "" {
		return nil
	}
	ref := normalizePRRef(raw, form.repo)
	owner, repo, number, err := gh.ParseRef(ref)
	if err != nil {
		m.enqueueFormError = err
		return nil
	}
	key := state.NewPRKey(owner, repo, number)
	if m.manualAlreadyAccepted(key) && !m.enqueueRepeatAllowed {
		return nil
	}
	params := form.params()
	result := manualEnqueueResult{
		form: form, requestedKey: key, revision: m.enqueueFormRevision, session: m.enqueueFormSession,
		fromRow: m.suspendedInput != nil,
	}
	m.mu.Lock()
	// A finished response still owns its submission slot until the view
	// consumes it and decides whether this draft has already been accepted.
	if m.enqueueInFlight || m.enqueueResult != nil {
		m.mu.Unlock()
		return nil
	}
	m.enqueueInFlight = true
	m.mu.Unlock()
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
	m.enqueueRepeatAllowed = false
	return func(ctx context.Context) error {
		result.key, _, result.err = m.client.RequestReview(ctx, ref, params, "tray")
		if result.err == nil && state.ValidatePRKey(result.key) != nil {
			result.key = result.requestedKey
		}
		m.mu.Lock()
		m.enqueueInFlight = false
		m.enqueueResult = &result
		m.mu.Unlock()
		return result.err
	}
}

// Never send a resolved value as an override. An empty request is resolved
// by the engine at execution time, using the then-current configuration.
func (f manualEnqueueForm) params() state.ReviewParams {
	return state.ReviewParams{
		Effort: effortValues[max(0, min(f.effort, len(effortValues)-1))],
		Full:   f.full, Intensity: intensityChoice(f.intensity),
	}
}

// Only bare numbers depend on the selected repository. Keep this selection
// with the draft, not the temporary row editor or the last visible account.
func (m *Model) manualRepoChoices(cfg store.Config, raw string) ([]api.WatchRepo, discoveryRead) {
	if !isPositiveDigits(strings.TrimPrefix(raw, "#")) {
		m.selectedEnqRepo, m.autoRepo, m.requireRepoChoice = "", false, false
		m.manualRepoLogin, m.manualRepoQuery, m.pendingAutoRepo = "", "", ""
		return nil, discoveryRead{}
	}
	repos, d := m.manualChoices(cfg)
	login := d.inventory.Login
	changed := login != "" && m.manualRepoLogin != "" && !strings.EqualFold(login, m.manualRepoLogin)
	if changed || discoveryDenied(d.err) {
		m.selectedEnqRepo, m.autoRepo, m.manualRepoQuery = "", false, ""
		m.requireRepoChoice, m.pendingAutoRepo = true, ""
	}
	if login != "" {
		m.manualRepoLogin = login
	}
	// An unavailable shortcut must not be submittable. Retain the old name
	// only as a guard: a new unique repository is not the same target.
	authoritative := d.err == nil && d.inventory.State == "complete" && (login != "" || m.manualRepoLogin == "") ||
		missingWatchRoute(d.err) && m.manualRepoLogin == ""
	if m.pendingAutoRepo != "" && m.selectedEnqRepo == "" {
		if !authoritative {
			return repos, d
		}
		m.selectedEnqRepo, m.autoRepo = m.pendingAutoRepo, true
	}
	m.pendingAutoRepo = ""
	if m.selectedEnqRepo != "" && !m.autoRepo {
		for _, r := range repos {
			if strings.EqualFold(r.Name, m.selectedEnqRepo) {
				m.selectedEnqRepo = r.Name
				return repos, d
			}
		}
		// Never resurrect inventory rows from a previous account. Only keep
		// the user's explicit draft during a transient inventory failure.
		if d.err != nil || d.inventory.State != "complete" {
			return append(repos, api.WatchRepo{Name: m.selectedEnqRepo, Scan: "unknown"}), d
		}
	}
	// A previously unique default becoming ambiguous or being replaced
	// must not silently retarget the same PR number on the next frame.
	if len(repos) == 1 && !m.requireRepoChoice {
		r := repos[0]
		if (m.selectedEnqRepo == "" || strings.EqualFold(r.Name, m.selectedEnqRepo)) &&
			(r.InScope || r.Scan == "legacy") && r.Scan != "blocked" && r.Scan != "unknown" &&
			r.ReadPulls != "no_access" && r.ReadPulls != "pending_invitation" {
			m.selectedEnqRepo, m.autoRepo = r.Name, true
			return repos, d
		}
	}
	if m.selectedEnqRepo != "" {
		if m.autoRepo && !authoritative {
			m.pendingAutoRepo = m.selectedEnqRepo
		} else {
			m.requireRepoChoice = true
		}
		m.selectedEnqRepo, m.autoRepo = "", false
	}
	return repos, d
}

// Use only the applied snapshot, never staged settings or another selected
// PR. A missing author, role or model is not a reason to block submission.
func (m *Model) manualSummary(raw string) string {
	key, err := state.ParsePRKey(normalizePRRef(raw, m.selectedEnqRepo))
	m.mu.Lock()
	cfg := m.configSnap.Config
	ready := m.configReady && m.configLoadErrorLocked() == nil
	scope := store.RunScope{}
	if err == nil {
		scope.RepoName = key.FullName()
		if m.refresh.prs.err == nil {
			for _, pr := range m.prs {
				if pr.Key == key {
					scope.Author = pr.Author
					break
				}
			}
		}
	}
	m.mu.Unlock()
	params := m.manualEnqueueForm().params()
	scope.Flags = store.RunFlags{Effort: params.Effort, Intensity: params.Intensity}
	var parts []string
	if ready && err == nil {
		if p, err := resolveRunPreview(cfg, scope); err == nil {
			if p.Model.Unknown == "" && p.Model.Value != "" {
				model := p.Model.Value
				if store.IsPoolSyntax(model) {
					model = fmt.Sprintf(m.Text("previewPool"), model)
				}
				parts = append(parts, model)
			} else if p.Model.Unknown != "" {
				parts = append(parts, m.Text(p.Model.Unknown))
			}
			params.Effort, params.Intensity = p.Effort.Value, p.Intensity.Value
		}
	}
	if params.Effort != "" {
		parts = append(parts, m.Text("runPreviewEffort")+" "+m.effortValueLabel(params.Effort))
	}
	if params.Intensity != "" {
		groups := m.Text("previewUncapped")
		if n := store.IntensityMaxGroups(params.Intensity); n > 0 {
			groups = strconv.Itoa(n)
		}
		parts = append(parts, m.Text("previewGroups")+" "+groups)
	}
	if params.Full {
		parts = append(parts, m.Text("fullReviewCheckbox"))
	}
	if len(parts) == 0 {
		return m.Text("manualInherit")
	}
	return strings.Join(parts, " · ")
}
