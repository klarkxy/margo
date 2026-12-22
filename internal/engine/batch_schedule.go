package engine

import "time"

const batchStartInterval = 5 * time.Second

func (e *Engine) batchSlotAvailable() bool {
	for _, read := range e.preparing {
		if read.batch {
			return false
		}
	}
	return true
}

// Pace both detail requests and reviews. A slow detail response moves the
// next slot forward, so releasing a backlog cannot burst either operation.
func (e *Engine) markBatchStart(now time.Time) {
	if e.lastBatchStart.Equal(now) {
		return
	}
	e.lastBatchStart = now
	e.wakeBatchSlot(now)
}

func (e *Engine) wakeBatchSlot(now time.Time) {
	delay := now.Add(batchStartInterval).Sub(e.clock.Now())
	if delay <= 0 {
		return
	}
	e.clock.AfterFunc(delay, func() {
		e.send(func() {
			if !e.shutdown && e.lastBatchStart.Equal(now) {
				e.decideAndDispatch(nil)
			}
		})
	})
}
