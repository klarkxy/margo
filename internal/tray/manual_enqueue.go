package tray

import (
	"context"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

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
		m.enqueuePR = ""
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
	effort := effortValues[max(0, min(form.effort, len(effortValues)-1))]
	params := state.ReviewParams{
		Effort: effort, Full: form.full, Intensity: intensityChoice(form.intensity),
	}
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
