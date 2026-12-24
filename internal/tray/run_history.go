package tray

import (
	"context"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/engine"
)

// Older pages never enter the live attempt feed used by notifications.
type runHistoryPage struct {
	gen          uint64
	rows         []engine.AttemptView
	cursor       string
	loading, end bool
}

func (m *Model) resetHistoryPage() {
	m.mu.Lock()
	m.runPage = runHistoryPage{gen: m.runPage.gen + 1}
	m.notification = nil
	m.mu.Unlock()
}

func (m *Model) historySnapshot() runHistoryPage {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runPage
}

func (m *Model) olderRuns(ctx context.Context, before string) error {
	m.mu.Lock()
	gen := m.runPage.gen
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	rows, err := m.client.Attempts(ctx, 200, before)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runPage.gen != gen {
		return nil
	}
	m.runPage.loading = false
	if err != nil {
		m.actionErr = err
		return err
	}
	if len(rows) == 0 {
		m.runPage.end = true
		return nil
	}
	m.runPage = runHistoryPage{gen: gen, rows: rows, cursor: before, end: len(rows) < 200}
	return nil
}

func (m *Model) historyNavigation(c *ui.Context, p runHistoryPage, rows []engine.AttemptView) {
	if p.cursor == "" && len(rows) < 200 {
		return
	}
	ui.Row(c).FillWidth().Gap(6).Children(func() {
		if p.cursor != "" && uiButtonSmall(c, m.runText("recent"), btnQuiet).Disabled(p.loading).Clicked() {
			m.resetHistoryPage()
			return
		}
		if p.end {
			ui.Text(c, m.runText("end")).FontSize(12).TextColor(pal(c).TextMuted)
			return
		}
		if len(rows) > 0 && uiButtonSmall(c, m.runText("older"), btnSecondary).Disabled(p.loading).Clicked() {
			before := rows[len(rows)-1].ID
			m.mu.Lock()
			m.runPage.loading = true
			m.mu.Unlock()
			m.Run(func(ctx context.Context) error { return m.olderRuns(ctx, before) })
		}
	})
}
