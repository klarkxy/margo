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

	"charm.land/fantasy"
)

// fantasyAPIKeySentinel is passed to Fantasy providers when a Margo Provider
// has no configured API key. It prevents the underlying OpenAI/Anthropic SDKs
// from reading ambient environment variables (OPENAI_API_KEY, ANTHROPIC_API_KEY)
// or aborting with NoCredentialsError before fantasyHTTPClient runs.
// fantasyHTTPClient always rewrites auth headers from the Provider's real key.
const fantasyAPIKeySentinel = "margo-no-api-key"

// fantasyBaseURL validates rawURL via ValidateBaseURL and normalizes its /v1
// suffix with a trailing slash so each Fantasy provider appends its endpoint
// path exactly once without duplicating custom API prefixes or mutating
// URL.Path and discarding percent-encoded segments in URL.RawPath.
func fantasyBaseURL(rawURL, protocol string) (string, error) {
	if _, err := ValidateBaseURL(rawURL); err != nil {
		return "", err
	}
	base := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	switch protocol {
	case ProtocolOpenAIChat, ProtocolOpenAIResponses:
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		return base + "/", nil
	case ProtocolAnthropic:
		return strings.TrimSuffix(base, "/v1") + "/", nil
	default:
		return "", fmt.Errorf("unknown protocol %q", protocol)
	}
}

func fantasySDKKey(key string) string {
	if key != "" {
		return key
	}
	return fantasyAPIKeySentinel
}

// fantasyBodyWrapFunc optionally wraps a 2xx streaming response body at the
// protocol boundary (for minimal SDK compatibility adaptations).
type fantasyBodyWrapFunc func(io.ReadCloser) io.ReadCloser

// fantasyHTTPState tracks the active streaming request so timeouts, caller
// cancellation, early iteration breaks, and terminal stream events can
// immediately release the underlying request context and unblock body reads.
type fantasyHTTPState struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	body   io.Closer
	closed bool
}

func (s *fantasyHTTPState) register(cancel context.CancelFunc, body io.Closer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.cancel = cancel
	s.body = body
	return true
}

func (s *fantasyHTTPState) abort() {
	s.mu.Lock()
	s.closed = true
	cancel := s.cancel
	body := s.body
	s.cancel = nil
	s.body = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if body != nil {
		_ = body.Close()
	}
}

// fantasyHTTPClient implements the option.HTTPClient interface accepted by
// Fantasy's openai, openaicompat, and anthropic providers. It enforces Margo's
// per-client header and credential isolation, redirect policy, pre-header idle
// timeout, bounded error-body reads, 401 auth callbacks, and error typing.
type fantasyHTTPClient struct {
	client         *Client
	protocol       string
	apiKey         string
	userAgent      string
	sessionID      string
	anthropicBetas []string
	idle           time.Duration
	state          *fantasyHTTPState
	wrapBody       fantasyBodyWrapFunc
	lastErr        error
}

func (d *fantasyHTTPClient) Do(req *http.Request) (*http.Response, error) {
	d.lastErr = nil
	parentCtx := req.Context()
	out := req.Clone(parentCtx)
	// Rebuild headers from an explicit allowlist so ambient SDK environment
	// variables (OPENAI_ORG_ID, OPENAI_PROJECT_ID, OPENAI_CUSTOM_HEADERS,
	// ANTHROPIC_AUTH_TOKEN, ANTHROPIC_CUSTOM_HEADERS) never leak across clients
	// or override Content-Type / Content-Encoding on JSON requests.
	headers := make(http.Header, 8)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	if d.userAgent != "" {
		headers.Set("User-Agent", d.userAgent)
	}
	if d.apiKey != "" {
		headers.Set("Authorization", "Bearer "+d.apiKey)
		if d.protocol == ProtocolAnthropic {
			headers.Set("x-api-key", d.apiKey)
		}
	}
	if d.sessionID != "" {
		headers.Set("session_id", d.sessionID)
		headers.Set("X-Session-Id", d.sessionID)
	}
	if d.protocol == ProtocolAnthropic {
		headers.Set("anthropic-version", "2023-06-01")
		for _, beta := range d.anthropicBetas {
			if trimmed := strings.TrimSpace(beta); trimmed != "" {
				headers.Add("anthropic-beta", trimmed)
			}
		}
	}
	out.Header = headers

	if wireFingerprintObserverFrom(parentCtx) != nil && out.Body != nil {
		rawBody, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		if err != nil {
			reqErr := &RequestError{Err: fmt.Errorf("read model request body: %w", err)}
			d.lastErr = reqErr
			return nil, reqErr
		}
		observeWireFingerprint(parentCtx, d.protocol, rawBody)
		out.Body = io.NopCloser(bytes.NewReader(rawBody))
		out.ContentLength = int64(len(rawBody))
		out.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(rawBody)), nil
		}
	}

	resp, cancel, err := d.client.doModelRequest(parentCtx, d.protocol, out, d.idle)
	if err != nil {
		d.lastErr = err
		return nil, err
	}
	if d.wrapBody != nil {
		resp.Body = d.wrapBody(resp.Body)
	}
	if d.state != nil && !d.state.register(cancel, resp.Body) {
		cancel()
		_ = resp.Body.Close()
		if parentCtx.Err() != nil {
			d.lastErr = parentCtx.Err()
			return nil, d.lastErr
		}
		d.lastErr = context.Canceled
		return nil, d.lastErr
	}
	return resp, nil
}

// prepareFantasyCall validates the provider BaseURL and constructs an isolated
// per-call HTTP doer and lifecycle state for Fantasy providers.
func (c *Client) prepareFantasyCall(ctx context.Context, protocol, sessionID string, idle time.Duration, wrap fantasyBodyWrapFunc) (baseURL, key string, doer *fantasyHTTPClient, state *fantasyHTTPState, err error) {
	baseURL, err = fantasyBaseURL(c.Provider.BaseURL, protocol)
	if err != nil {
		return "", "", nil, nil, &RequestError{Err: fmt.Errorf("provider %q: %w", c.Provider.Name, err)}
	}
	key = apiKey(c.Provider)
	state = &fantasyHTTPState{}
	doer = &fantasyHTTPClient{
		client:    c,
		protocol:  protocol,
		apiKey:    key,
		userAgent: c.UserAgent,
		sessionID: sessionID,
		idle:      idle,
		state:     state,
		wrapBody:  wrap,
	}
	return baseURL, key, doer, state, nil
}

// toFantasyTools converts Margo tool definitions to Fantasy function tools.
// Top-level JSON Schema "required" arrays are normalized from []any to []string
// because Fantasy's Anthropic provider asserts ft.InputSchema["required"].([]string).
// Malformed or non-object non-empty schemas fail instead of being silently
// replaced with an unconstrained object.
func toFantasyTools(tools []ToolDef) ([]fantasy.Tool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]fantasy.Tool, 0, len(tools))
	for _, t := range tools {
		var schemaMap map[string]any
		if err := json.Unmarshal(rawSchema(t.Schema), &schemaMap); err != nil {
			return nil, fmt.Errorf("tool %q schema: %w", t.Name, err)
		}
		if schemaMap == nil {
			return nil, fmt.Errorf("tool %q schema must be a JSON object", t.Name)
		}
		normalizeSchemaRequired(schemaMap)
		out = append(out, fantasy.FunctionTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schemaMap,
		})
	}
	return out, nil
}

func normalizeSchemaRequired(schemaMap map[string]any) {
	raw, ok := schemaMap["required"]
	if !ok {
		return
	}
	switch v := raw.(type) {
	case []string:
		return
	case []any:
		req := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				req = append(req, s)
			}
		}
		schemaMap["required"] = req
	}
}

func toFantasyToolChoice(tools []ToolDef, choice string) *fantasy.ToolChoice {
	if len(tools) == 0 || choice != ToolChoiceNone {
		return nil
	}
	tc := fantasy.ToolChoiceNone
	return &tc
}

// fantasyStreamConsumer translates Fantasy StreamParts into Margo Events for a
// specific wire protocol while sharing idle tracking, cancellation, and error
// observation via runFantasyStream.
type fantasyStreamConsumer interface {
	HandlePart(part fantasy.StreamPart, emit func(Event, error) bool) bool
	Finish(emit func(Event, error) bool)
	MapError(err error, emit func(Event, error) bool) error
}

// fantasyUsageFlusher is optionally implemented by a fantasyStreamConsumer
// that buffers incremental usage deltas across chunks without content (such as
// usage-only frames) so billed usage is still emitted before idle timeouts or
// context cancellation.
type fantasyUsageFlusher interface {
	FlushUsage(emit func(Event, error) bool) bool
}

// runFantasyStream pumps a Fantasy StreamResponse into Margo's iter.Seq2
// contract with progress-only mid-stream idle timeout enforcement and clean
// cancellation/drain on exit.
func runFantasyStream(ctx context.Context, stream fantasy.StreamResponse, idle time.Duration, state *fantasyHTTPState, consumer fantasyStreamConsumer) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		stop := make(chan struct{})
		parts := make(chan fantasy.StreamPart, 8)
		producerDone := make(chan struct{})
		go func() {
			defer close(producerDone)
			defer close(parts)
			// Invoke the iterator callback directly instead of `for range`
			// because Fantasy v0.48.6's OpenAI provider ignores a false return
			// from yield(Warnings) and calls yield(Finish) afterward, which
			// panics Go's range-over-func runtime on early exit.
			stopped := false
			stream(func(part fantasy.StreamPart) bool {
				if stopped {
					return false
				}
				select {
				case parts <- part:
					return true
				case <-stop:
					stopped = true
					return false
				}
			})
		}()
		cleanup := sync.OnceFunc(func() {
			if state != nil {
				state.abort()
			}
			close(stop)
			<-producerDone
		})
		defer cleanup()

		timer := time.NewTimer(idle)
		defer timer.Stop()

		snapshots := make(map[int]reasoningSnapshot)
		afterOutput := false
		terminated := false
		emit := func(ev Event, err error) bool {
			if err != nil {
				terminated = true
				ObserveStreamResult(ctx, err)
				yield(Event{}, err)
				return false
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

		flushBeforeAbort := func() bool {
			cleanup()
			if flusher, ok := consumer.(fantasyUsageFlusher); ok {
				return flusher.FlushUsage(emit)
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
			case part, ok := <-parts:
				if err := ctx.Err(); err != nil {
					if !flushBeforeAbort() {
						return
					}
					yield(Event{}, err)
					return
				}
				if !ok {
					if !terminated {
						consumer.Finish(emit)
					}
					return
				}
				if part.Type == fantasy.StreamPartTypeError {
					cleanup()
					if mapped := consumer.MapError(part.Error, emit); mapped != nil {
						emit(Event{}, mapped)
					}
					return
				}
				if !consumer.HandlePart(part, emit) || terminated {
					return
				}
			}
		}
	}
}

// mapFantasyStreamError maps errors returned by Fantasy providers and their
// underlying SDKs into Margo's typed error hierarchy without losing already
// classified HTTP, transport, timeout, identity, or JSON syntax errors.
func mapFantasyStreamError(ctx context.Context, protocolLabel string, err error) error {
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
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return streamProtocolErrorf("decode %s stream event: %w", protocolLabel, err)
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return streamProtocolErrorf("decode %s stream event: %w", protocolLabel, err)
	}
	var providerErr *fantasy.ProviderError
	if errors.As(err, &providerErr) {
		if errors.Is(providerErr.Cause, io.ErrUnexpectedEOF) {
			return &StreamClosedError{Err: providerErr.Cause, Truncated: true}
		}
		if providerErr.Cause != nil {
			return &StreamClosedError{Err: providerErr.Cause, Truncated: true}
		}
	}
	return &StreamClosedError{Err: err, Truncated: true}
}

func errorStreamSeq(err error) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		yield(Event{}, err)
	}
}

// sseFramePipe adapts an SSE response body frame-by-frame at the protocol
// boundary before handing it to Fantasy's SDK ssestream decoder.
type sseFramePipe struct {
	pr        *io.PipeReader
	rc        io.ReadCloser
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// newSSEFramePipe spawns a bounded SSE frame filter over rc. Returning io.EOF
// from transform closes the downstream pipe cleanly without reading further
// from rc; returning any other non-nil error surfaces that exact error from
// downstream Read/Scanner calls.
func newSSEFramePipe(rc io.ReadCloser, transform func(event string, data []byte, emit func(event string, data []byte) error) error) io.ReadCloser {
	pr, pw := io.Pipe()
	p := &sseFramePipe{
		pr:   pr,
		rc:   rc,
		done: make(chan struct{}),
	}
	emit := func(event string, data []byte) error {
		var buf bytes.Buffer
		if event != "" {
			buf.WriteString("event: ")
			buf.WriteString(event)
			buf.WriteByte('\n')
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			buf.WriteString("data: ")
			buf.Write(line)
			buf.WriteByte('\n')
		}
		buf.WriteByte('\n')
		_, err := pw.Write(buf.Bytes())
		return err
	}
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(rc)
		sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
		var event string
		var data [][]byte
		flush := func() error {
			if len(data) == 0 && event == "" {
				return nil
			}
			joined := bytes.Join(data, []byte("\n"))
			ev := event
			event = ""
			clear(data)
			data = data[:0]
			return transform(ev, joined, emit)
		}
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				if err := flush(); err != nil {
					if errors.Is(err, io.EOF) {
						_ = pw.Close()
					} else {
						_ = pw.CloseWithError(err)
					}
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
			_ = pw.CloseWithError(err)
			return
		}
		if err := flush(); err != nil {
			if errors.Is(err, io.EOF) {
				_ = pw.Close()
			} else {
				_ = pw.CloseWithError(err)
			}
			return
		}
		_ = pw.Close()
	}()
	return p
}

func (p *sseFramePipe) Read(b []byte) (int, error) {
	return p.pr.Read(b)
}

func (p *sseFramePipe) Close() error {
	p.closeOnce.Do(func() {
		_ = p.pr.Close()
		p.closeErr = p.rc.Close()
		<-p.done
	})
	return p.closeErr
}
