package engine

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/watch"
)

func TestWatchRetryShortensActualJobDeadline(t *testing.T) {
	h := newHarness(t)
	h.cfg.Watch.Debounce = "1ms"
	h.cfg.Watch.JobTimeout = "8m"
	h.watcher.results = []watch.Result{pullResult("o/r", "o", "r", openPull(1, "me", "aaa111"))}
	h.start()
	defer h.stop()
	h.releasePoll()
	h.advance(2 * time.Millisecond)
	first := h.awaitStarted()
	if first.JobTimeout != 8*time.Minute {
		t.Fatal(first.JobTimeout)
	}
	h.advance(6 * time.Minute)
	h.finishAndWait(first.ID, ExecResult{Err: &llm.HTTPError{StatusCode: 503}})
	h.advance(time.Minute + time.Second)
	retry := h.awaitStarted()
	if retry.Retry != 1 || retry.JobTimeout != 6*time.Minute {
		t.Fatalf("retry: %+v", retry)
	}
	h.finishAndWait(retry.ID, ExecResult{Draft: draftFor("o", "r", 1, "aaa111")})
}
