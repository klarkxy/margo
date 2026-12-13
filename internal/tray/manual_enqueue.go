package tray

import (
	"context"
	"fmt"
	"strconv"
	"strings"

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
	autoRepo                              bool
}

func (m *Model) openManualOverrides(item PRItem) {
	if m.enqueueAdvOpen || m.manualEnqueueBusy() {
		return
	}
	draft := m.manualInput
	m.suspendedInput = &draft
	m.manualInput = manualInput{enqueuePR: prRef(item.Repo, item.Number), enqueueOverridesOpen: true}
	m.setManualReviewOpen(true)
}

type manualEnqueueForm struct {
	input, repo       string
	effort, intensity int
	full              bool
}

type manualEnqueueResult struct {
	form     manualEnqueueForm
	key      state.PRKey
	revision uint64
	session  uint64
	err      error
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

// Changing the visible session dismisses its receipt without touching inputs
// or invalidating the result of a request already in flight.
func (m *Model) setManualReviewOpen(open bool) {
	if m.enqueueAdvOpen != open {
		m.enqueueAdvOpen = open
		if !open && m.suspendedInput != nil {
			m.manualInput = *m.suspendedInput
			m.suspendedInput = nil
		}
		m.enqueueFormSession++
		m.enqueueFormError = nil
		m.enqueueSuccess = ""
		m.enqueueRepeatAllowed = false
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
			m.enqueueEarlierAccepted = result.key
		}
		return inFlight, m.enqueueFormError
	}
	m.enqueueFormError = result.err
	if result.err == nil {
		m.manualInput = manualInput{}
		m.enqueueSuccess = result.key.String()
		m.enqueueEarlierAccepted = state.PRKey{}
	}
	return inFlight, m.enqueueFormError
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
	if key == m.enqueueEarlierAccepted && !m.enqueueRepeatAllowed {
		return nil
	}
	params := form.params()
	result := manualEnqueueResult{form: form, key: key, revision: m.enqueueFormRevision, session: m.enqueueFormSession}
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
		_, _, result.err = m.client.RequestReview(ctx, ref, params, "tray")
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

// Only a bare PR number needs a repository. A previous single-repo default
// isn't an explicit choice if the set of configured repositories expands.
func (m *Model) manualRepoChoices(repos []store.RepoConfig, raw string, busy bool) []string {
	if !isPositiveDigits(strings.TrimPrefix(raw, "#")) {
		m.selectedEnqRepo, m.autoRepo = "", false
		return nil
	}
	var choices []string
	seen := make(map[string]bool, len(repos))
	for _, repo := range repos {
		name := strings.TrimSpace(repo.Name)
		key, err := state.ParsePRKey(name + "#1")
		if err == nil && !seen[key.FullName()] {
			seen[key.FullName()] = true
			choices = append(choices, name)
		}
	}
	if busy {
		return choices
	}
	if len(choices) == 1 {
		m.selectedEnqRepo, m.autoRepo = choices[0], true
		return nil
	}
	if m.autoRepo || !seen[strings.ToLower(m.selectedEnqRepo)] {
		m.selectedEnqRepo, m.autoRepo = "", false
	}
	return choices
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
