package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
	"sync"
	"time"
)

// protocolEndpointURL validates rawURL via ValidateBaseURL and builds the full
// protocol endpoint URL without mutating URL.Path, preserving percent-encoded
// path segments such as /tenant/a%2Fb/v1.
func protocolEndpointURL(rawURL, protocol string) (string, error) {
	if _, err := ValidateBaseURL(rawURL); err != nil {
		return "", err
	}
	base := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	switch protocol {
	case ProtocolOpenAIChat:
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return base + "/chat/completions", nil
	case ProtocolOpenAIResponses:
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return base + "/responses", nil
	case ProtocolAnthropic:
		return strings.TrimSuffix(base, "/v1") + "/v1/messages", nil
	default:
		return "", fmt.Errorf("unknown protocol %q", protocol)
	}
}

// marshalJSONNoEscapeHTML encodes JSON without HTML-escaping `<`, `>`, `&`,
// keeping L0/L1/L2 prompt cache prefixes byte-identical across turns and roles.
func marshalJSONNoEscapeHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// validateToolSchemas ensures every tool schema is a valid JSON object so
// malformed schemas fail locally as RequestError before sending any network call.
func validateToolSchemas(tools []ToolDef) error {
	for _, t := range tools {
		var schemaMap map[string]any
		if err := json.Unmarshal(rawSchema(t.Schema), &schemaMap); err != nil {
			return fmt.Errorf("tool %q schema: %w", t.Name, err)
		}
		if schemaMap == nil {
			return fmt.Errorf("tool %q schema must be a JSON object", t.Name)
		}
	}
	return nil
}

// sendStreamRequest builds an isolated HTTP POST request from an explicit header
// allowlist (never reading ambient provider environment variables), records any
// attached wire fingerprint observer, and executes the request with pre-header
// idle timeout enforcement.
func (c *Client) sendStreamRequest(ctx context.Context, protocol, endpointURL, sessionID string, body []byte, idle time.Duration, anthropicBetas []string) (*http.Response, context.CancelFunc, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, "", &RequestError{Err: err}
	}
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}

	key := apiKey(c.Provider)
	headers := make(http.Header, 8)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	if c.UserAgent != "" {
		headers.Set("User-Agent", c.UserAgent)
	}
	if key != "" {
		headers.Set("Authorization", "Bearer "+key)
		if protocol == ProtocolAnthropic {
			headers.Set("x-api-key", key)
		}
	}
	if sessionID != "" {
		headers.Set("session_id", sessionID)
		headers.Set("X-Session-Id", sessionID)
	}
	if protocol == ProtocolAnthropic {
		headers.Set("anthropic-version", "2023-06-01")
		for _, beta := range anthropicBetas {
			if trimmed := strings.TrimSpace(beta); trimmed != "" {
				headers.Add("anthropic-beta", trimmed)
			}
		}
	}
	req.Header = headers

	observeWireFingerprint(ctx, protocol, body)

	resp, cancel, err := c.doModelRequest(ctx, protocol, req, idle)
	if err != nil {
		return nil, nil, key, err
	}
	return resp, cancel, key, nil
}

type sseFrame struct {
	event string
	data  []byte
	err   error
}

// sseHandler translates protocol-specific SSE frames into Margo Events.
// Returning false from HandleFrame ends the stream cleanly without waiting for EOF.
type sseHandler interface {
	HandleFrame(event string, data []byte, emit func(Event, error) bool) bool
	Finish(emit func(Event, error) bool)
}

// sseUsageFlusher is optionally implemented by handlers so billed usage already
// read into the SSE buffer is still emitted before idle timeouts or cancellation.
// ObserveBufferedUsage returns false once a protocol terminal boundary is reached.
type sseUsageFlusher interface {
	ObserveBufferedUsage(event string, data []byte) bool
	FlushUsage(emit func(Event, error) bool) bool
}

func readSSEFrames(rc io.ReadCloser, stop <-chan struct{}, out chan<- sseFrame, dropped *sseFrame) {
	sc := bufio.NewScanner(rc)
	sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
	var event string
	var data [][]byte
	send := func(f sseFrame) bool {
		select {
		case out <- f:
			return true
		case <-stop:
			if dropped != nil && f.err == nil {
				*dropped = f
			}
			return false
		}
	}
	flush := func() bool {
		if len(data) == 0 && event == "" {
			return true
		}
		joined := bytes.Join(data, []byte("\n"))
		ev := event
		event = ""
		clear(data)
		data = data[:0]
		return send(sseFrame{event: ev, data: joined})
	}
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			if !flush() {
				return
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			event = strings.TrimSpace(string(line[len("event:"):]))
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			d := line[len("data:"):]
			if len(d) > 0 && d[0] == ' ' {
				d = d[1:]
			}
			data = append(data, bytes.Clone(d))
		}
	}
	if err := sc.Err(); err != nil {
		send(sseFrame{err: err})
		return
	}
	flush()
}

// streamSSE reads SSE frames directly from resp.Body into handler with
// progress-only mid-stream idle timeout enforcement and clean cancellation on exit.
func streamSSE(ctx context.Context, resp *http.Response, cancel context.CancelFunc, idle time.Duration, handler sseHandler) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		stop := make(chan struct{})
		frames := make(chan sseFrame, 8)
		readerDone := make(chan struct{})
		var dropped sseFrame
		go func() {
			defer close(readerDone)
			defer close(frames)
			readSSEFrames(resp.Body, stop, frames, &dropped)
		}()
		cleanup := sync.OnceFunc(func() {
			close(stop)
			if cancel != nil {
				cancel()
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			<-readerDone
		})
		defer cleanup()

		timer := time.NewTimer(idle)
		defer timer.Stop()

		snapshots := make(map[int]reasoningSnapshot)
		afterOutput := false
		terminated := false
		flushing := false
		emit := func(ev Event, err error) bool {
			if err != nil {
				terminated = true
				ObserveStreamResult(ctx, err)
				yield(Event{}, err)
				return false
			}
			if !flushing && ev.Kind != EventUsage && ev.Kind != eventBufferedOutput {
				if err := ctx.Err(); err != nil {
					terminated = true
					yield(Event{}, err)
					return false
				}
			}
			if ev.Kind == eventBufferedOutput || streamProgress(ev, snapshots) {
				afterOutput = true
				timer.Reset(idle)
			}
			if ev.Kind == eventBufferedOutput {
				return true
			}
			if ev.Kind == eventReasoningSummaryDelta {
				ev.Kind = EventReasoningDelta
			}
			if ev.Kind == EventDone {
				if err := ctx.Err(); err != nil {
					terminated = true
					yield(Event{}, err)
					return false
				}
				terminated = true
			}
			return yield(ev, nil)
		}

		flushBeforeAbort := func(extra ...sseFrame) bool {
			cleanup()
			if flusher, ok := handler.(sseUsageFlusher); ok {
				cont := true
				for _, frame := range extra {
					if frame.err == nil && !flusher.ObserveBufferedUsage(frame.event, frame.data) {
						cont = false
						break
					}
				}
				for frame := range frames {
					if cont && frame.err == nil && !flusher.ObserveBufferedUsage(frame.event, frame.data) {
						cont = false
					}
				}
				if cont && (len(dropped.data) > 0 || dropped.event != "") {
					flusher.ObserveBufferedUsage(dropped.event, dropped.data)
				}
				flushing = true
				ok := flusher.FlushUsage(emit)
				flushing = false
				return ok
			}
			return true
		}

		for {
			select {
			case <-ctx.Done():
				if !flushBeforeAbort() {
					return
				}
				yield(Event{}, ctx.Err())
				return
			case <-timer.C:
				if !flushBeforeAbort() {
					return
				}
				if err := ctx.Err(); err != nil {
					yield(Event{}, err)
					return
				}
				yield(Event{}, &StreamIdleError{Idle: idle, AfterOutput: afterOutput})
				return
			case frame, ok := <-frames:
				if err := ctx.Err(); err != nil {
					var pending []sseFrame
					if ok && frame.err == nil {
						pending = append(pending, frame)
					}
					if !flushBeforeAbort(pending...) {
						return
					}
					yield(Event{}, err)
					return
				}
				if !ok {
					if !terminated {
						handler.Finish(emit)
					}
					return
				}
				if frame.err != nil {
					if !flushBeforeAbort() {
						return
					}
					emit(Event{}, mapStreamReadError(ctx, frame.err))
					return
				}
				if !handler.HandleFrame(frame.event, frame.data, emit) || terminated {
					return
				}
			}
		}
	}
}

func mapStreamReadError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return httpErr
	}
	var idleErr *StreamIdleError
	if errors.As(err, &idleErr) {
		return idleErr
	}
	var reqErr *RequestError
	if errors.As(err, &reqErr) {
		return reqErr
	}
	var transportErr *TransportError
	if errors.As(err, &transportErr) {
		return transportErr
	}
	var streamErr *StreamError
	if errors.As(err, &streamErr) {
		return streamErr
	}
	var closedErr *StreamClosedError
	if errors.As(err, &closedErr) {
		return closedErr
	}
	var protocolErr *StreamProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &StreamClosedError{Err: err, Truncated: true}
}

func errorStreamSeq(err error) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		yield(Event{}, err)
	}
}
