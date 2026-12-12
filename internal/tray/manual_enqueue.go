package tray

import (
	"context"
	"strings"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
)

type manualEnqueueForm struct {
	input, repo     string
	mode, intensity int
}

type manualEnqueueResult struct {
	form     manualEnqueueForm
	ref      string
	revision uint64
	session  uint64
	err      error
}

// The form itself is owned by the view. Never update its input controls from
// the goroutine that submits the request.
func (m *Model) manualEnqueueForm() manualEnqueueForm {
	return manualEnqueueForm{
		input: m.enqueuePR, repo: m.selectedEnqRepo,
		mode: m.enqueueModeIdx, intensity: m.enqueueIntensityIdx,
	}
}

// Changing the visible session dismisses its receipt without touching inputs
// or invalidating the result of a request already in flight.
func (m *Model) setManualReviewOpen(open bool) {
	if m.enqueueAdvOpen != open {
		m.enqueueAdvOpen = open
		m.enqueueFormSession++
		m.enqueueSuccess = ""
	}
}

func (m *Model) manualEnqueueEdited() {
	m.enqueueFormRevision++
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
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
	if result != nil && result.revision == m.enqueueFormRevision && result.form == m.manualEnqueueForm() {
		m.enqueueFormError = result.err
		if result.err == nil {
			m.enqueuePR = ""
			if m.enqueueAdvOpen && result.session == m.enqueueFormSession {
				m.enqueueSuccess = result.ref
			}
		}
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
	if _, _, _, err := gh.ParseRef(ref); err != nil {
		m.enqueueFormError = err
		return nil
	}
	effort, full := m.enqueueModeParams()
	params := state.ReviewParams{
		Effort: effort, Full: full, Intensity: intensityChoice(form.intensity),
	}
	result := manualEnqueueResult{form: form, ref: ref, revision: m.enqueueFormRevision, session: m.enqueueFormSession}
	m.mu.Lock()
	if m.enqueueInFlight {
		m.mu.Unlock()
		return nil
	}
	m.enqueueInFlight = true
	m.mu.Unlock()
	m.enqueueFormError = nil
	m.enqueueSuccess = ""
	return func(ctx context.Context) error {
		_, _, result.err = m.client.RequestReview(ctx, ref, params, "tray")
		m.mu.Lock()
		m.enqueueInFlight = false
		m.enqueueResult = &result
		m.mu.Unlock()
		return result.err
	}
}
