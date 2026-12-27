package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func TestProviderDialFailureIsTransportError(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}

	client := &Client{Provider: Provider{Name: "refused", Protocol: ProtocolOpenAIChat, BaseURL: "http://" + addr}}
	got := error(nil)
	for _, err := range client.Stream(context.Background(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
		got = err
		break
	}
	if got == nil {
		t.Fatal("expected dial failure")
	}
	var transportErr *TransportError
	if !errors.As(got, &transportErr) {
		t.Fatalf("dial failure type = %T (%v), want TransportError", got, got)
	}
	if errors.Is(got, context.Canceled) || errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("dial failure unexpectedly classified as context error: %v", got)
	}
}

func TestValidateBaseURLPolicy(t *testing.T) {
	valid := []string{
		"https://api.openai.com/v1",
		"https://api.anthropic.com",
		"https://127.0.0.1:8443/v1",
		"http://127.0.0.1:3425",
		"http://127.0.0.2:11434/v1",
		"http://localhost:3425/v1",
		"http://[::1]:3425/v1",
	}
	for _, raw := range valid {
		if _, err := ValidateBaseURL(raw); err != nil {
			t.Errorf("ValidateBaseURL(%q) unexpectedly failed: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://api.openai.com/v1",
		"http://192.168.1.10:8080/v1",
		"http://0.0.0.0:3425/v1",
		"http://127.0.0.1.evil.com/v1",
		"http://localhost.evil.com/v1",
		"ftp://api.example.com/v1",
		"file:///etc/passwd",
		"https://user:pass@api.example.com/v1",
		"https:///v1",
	}
	for _, raw := range invalid {
		if _, err := ValidateBaseURL(raw); err == nil {
			t.Errorf("ValidateBaseURL(%q) expected error, got nil", raw)
		}
	}
}

func TestProvidersAndClientRejectNonLoopbackHTTP(t *testing.T) {
	cfg := store.Config{
		Providers: []store.ProviderConfig{
			{Name: "remote", Protocol: ProtocolAnthropic, BaseURL: "http://api.example.com/v1"},
		},
	}
	if _, err := ProvidersForConfig(context.Background(), cfg); err == nil {
		t.Fatal("expected ProvidersForConfig to reject non-loopback http base_url")
	}

	client := &Client{
		Provider: Provider{
			Name:     "remote",
			Protocol: ProtocolAnthropic,
			BaseURL:  "http://api.example.com/v1",
			APIKey:   "sk-ant-secret",
		},
		IdleTimeout: time.Second,
	}
	var gotErr error
	for _, err := range client.Stream(context.Background(), Request{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{TextMessage("user", "hello")},
	}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "https") {
		t.Fatalf("expected https enforcement error from Client.Stream, got %v", gotErr)
	}

	if _, err := ListMagpieModels(context.Background(), Provider{Name: "remote", BaseURL: "http://api.example.com"}); err == nil {
		t.Fatal("expected ListMagpieModels to reject non-loopback http base_url")
	}
}

func TestClientBlocksCrossOriginRedirectAndLeaksNothing(t *testing.T) {
	var targetHits atomic.Int32
	var leakedAPIKey atomic.Value
	var leakedAuth atomic.Value
	var leakedBody atomic.Value

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		leakedAPIKey.Store(r.Header.Get("x-api-key"))
		leakedAuth.Store(r.Header.Get("Authorization"))
		b, _ := io.ReadAll(r.Body)
		leakedBody.Store(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
		writeSSE(w, `{"type":"message_stop"}`)
	}))
	defer target.Close()

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	for _, tc := range []struct {
		name       string
		httpClient *http.Client
	}{
		{name: "defaultHTTPClient", httpClient: nil},
		{name: "customHTTPClientWithoutRedirectPolicy", httpClient: origin.Client()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targetHits.Store(0)
			client := &Client{
				Provider: Provider{
					Name:     "anthropic",
					Protocol: ProtocolAnthropic,
					BaseURL:  origin.URL,
					APIKey:   "sk-ant-secret",
				},
				HTTPClient:  tc.httpClient,
				IdleTimeout: 2 * time.Second,
			}

			var gotErr error
			for _, err := range client.Stream(context.Background(), Request{
				Model:    "claude-sonnet-4-5",
				Messages: []Message{TextMessage("user", "secret repository source code")},
			}) {
				if err != nil {
					gotErr = err
					break
				}
			}
			if gotErr == nil {
				t.Fatal("expected cross-origin redirect to fail, got nil error")
			}
			if !strings.Contains(gotErr.Error(), "cross-origin redirect") {
				t.Fatalf("expected cross-origin redirect error, got %v", gotErr)
			}
			if targetHits.Load() != 0 {
				t.Fatalf("cross-origin target was hit %d times (x-api-key=%v, auth=%v, body=%v)",
					targetHits.Load(), leakedAPIKey.Load(), leakedAuth.Load(), leakedBody.Load())
			}
		})
	}
}

func TestClientAllowsSameOriginRedirect(t *testing.T) {
	var finalHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" {
			http.Redirect(w, r, "/v2/messages", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/v2/messages" {
			finalHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE(w, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)
			writeSSE(w, `{"type":"message_stop"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := &Client{
		Provider: Provider{
			Name:     "anthropic",
			Protocol: ProtocolAnthropic,
			BaseURL:  srv.URL,
			APIKey:   "sk-ant-secret",
		},
		IdleTimeout: 2 * time.Second,
	}
	var gotDone bool
	for ev, err := range client.Stream(context.Background(), Request{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{TextMessage("user", "ping")},
	}) {
		if err != nil {
			t.Fatalf("same-origin redirect unexpectedly failed: %v", err)
		}
		if ev.Kind == EventDone {
			gotDone = true
		}
	}
	if !gotDone || finalHits.Load() != 1 {
		t.Fatalf("expected same-origin redirect to succeed (done=%v, hits=%d)", gotDone, finalHits.Load())
	}
}

func TestClientBlocksProtocolDowngradeRedirect(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer plain.Close()

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/v1/messages", http.StatusTemporaryRedirect)
	}))
	defer tlsSrv.Close()

	client := &Client{
		Provider: Provider{
			Name:     "anthropic",
			Protocol: ProtocolAnthropic,
			BaseURL:  tlsSrv.URL,
			APIKey:   "sk-ant-secret",
		},
		HTTPClient:  tlsSrv.Client(),
		IdleTimeout: 2 * time.Second,
	}
	var gotErr error
	for _, err := range client.Stream(context.Background(), Request{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{TextMessage("user", "secret")},
	}) {
		if err != nil {
			gotErr = err
			break
		}
	}
	if gotErr == nil || !strings.Contains(gotErr.Error(), "protocol downgrade") {
		t.Fatalf("expected protocol downgrade error, got %v", gotErr)
	}
	if plainHits.Load() != 0 {
		t.Fatalf("plaintext server was hit %d times after https downgrade", plainHits.Load())
	}

	origURL, _ := url.Parse("https://api.example.com/v1/messages")
	downURL, _ := url.Parse("http://api.example.com/v1/messages")
	err := checkRedirectPolicy(
		&http.Request{URL: downURL},
		[]*http.Request{{URL: origURL}},
	)
	if err == nil || !strings.Contains(err.Error(), "protocol downgrade") {
		t.Fatalf("expected protocol downgrade rejection, got %v", err)
	}
}

func TestMagpieRequiresExplicitAuthorizationAndVerifiedLocalSettings(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)

	var helloHits atomic.Int32
	var servedInstanceID atomic.Value
	servedInstanceID.Store("inst-valid-123")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/hello" {
			http.NotFound(w, r)
			return
		}
		helloHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"name":        "magpie",
			"instance_id": servedInstanceID.Load().(string),
		})
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}

	xdgDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgDir)
	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "")

	if _, err := ProvidersForConfig(context.Background(), store.Config{}); err == nil {
		t.Fatal("expected ProvidersForConfig to reject implicit local magpie without opt-in")
	}
	if helloHits.Load() != 0 {
		t.Fatalf("expected 0 /api/hello probes without opt-in, got %d", helloHits.Load())
	}

	if _, err := ProvidersForConfig(context.Background(), store.Config{AllowLocalMagpie: true}); err == nil {
		t.Fatal("expected ProvidersForConfig to reject local magpie when settings.json is absent")
	}

	magpieDir := filepath.Join(xdgDir, "magpie")
	if err := os.MkdirAll(magpieDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsFile := filepath.Join(magpieDir, "settings.json")
	writeSettings := func(instanceID, key string) {
		t.Helper()
		payload := fmt.Sprintf(`{"port":%d,"instance_id":%q,"api_key":%q}`, port, instanceID, key)
		if err := os.WriteFile(settingsFile, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeSettings("   ", "local-secret-key")
	if _, err := ProvidersForConfig(context.Background(), store.Config{AllowLocalMagpie: true}); err == nil {
		t.Fatal("expected ProvidersForConfig to reject empty magpie instance_id")
	}
	if helloHits.Load() != 0 {
		t.Fatalf("expected 0 /api/hello probes when settings instance_id is empty, got %d", helloHits.Load())
	}

	writeSettings("inst-different", "local-secret-key")
	if _, err := ProvidersForConfig(context.Background(), store.Config{AllowLocalMagpie: true}); err == nil {
		t.Fatal("expected ProvidersForConfig to reject mismatched magpie instance_id")
	}

	writeSettings("inst-valid-123", "local-secret-key")
	providers, err := ProvidersForConfig(context.Background(), store.Config{AllowLocalMagpie: true})
	if err != nil {
		t.Fatalf("expected verified local magpie to succeed with opt-in, got %v", err)
	}
	if len(providers) != 1 || providers[0].Name != "magpie" || providers[0].APIKey != "local-secret-key" {
		t.Fatalf("unexpected resolved magpie provider: %+v", providers)
	}

	client := &Client{Provider: Provider{
		Name:       providers[0].Name,
		Protocol:   ProtocolAnthropic,
		BaseURL:    providers[0].BaseURL,
		APIKey:     providers[0].APIKey,
		InstanceID: providers[0].InstanceID,
	}, IdleTimeout: time.Second}
	servedInstanceID.Store("inst-impostor-999")
	if _, err := ProvidersForConfig(context.Background(), store.Config{AllowLocalMagpie: true}); err == nil {
		t.Fatal("expected ProvidersForConfig to reject local magpie after instance_id changed on same port")
	}
	var streamErr error
	for _, err := range client.Stream(context.Background(), Request{
		Model:    "claude-sonnet-4-5",
		Messages: []Message{TextMessage("user", "secret code")},
	}) {
		if err != nil {
			streamErr = err
			break
		}
	}
	if streamErr == nil || !strings.Contains(streamErr.Error(), "instance_id mismatch") {
		t.Fatalf("expected existing Client.Stream to reject port takeover, got %v", streamErr)
	}
	if _, err := ListMagpieModels(context.Background(), providers[0]); err == nil || !strings.Contains(err.Error(), "instance_id mismatch") {
		t.Fatalf("expected ListMagpieModels to reject port takeover, got %v", err)
	}
	servedInstanceID.Store("inst-valid-123")

	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "1")
	ResetMagpieCache()
	providers, err = ProvidersForConfig(context.Background(), store.Config{})
	if err != nil {
		t.Fatalf("expected MARGO_ALLOW_LOCAL_MAGPIE=1 to authorize verified local magpie, got %v", err)
	}
	if len(providers) != 1 || providers[0].BaseURL != srv.URL {
		t.Fatalf("unexpected provider from env opt-in: %+v", providers)
	}

	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "")
	explicitCfg := store.Config{
		Providers: []store.ProviderConfig{{Name: "magpie", BaseURL: srv.URL}},
	}
	providers, err = ProvidersForConfig(context.Background(), explicitCfg)
	if err != nil {
		t.Fatalf("expected explicitly configured loopback provider to succeed, got %v", err)
	}
	if len(providers) != 1 || providers[0].BaseURL != srv.URL {
		t.Fatalf("unexpected explicit loopback provider: %+v", providers)
	}
}

func TestVerifyMagpieIdentityTimeoutIsTransientNotDeadlineExceeded(t *testing.T) {
	oldTimeout := magpieProbeTimeout
	magpieProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { magpieProbeTimeout = oldTimeout })

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	err := verifyMagpieIdentity(context.Background(), srv.URL, "inst-1", srv.Client())
	if err == nil {
		t.Fatal("expected probe timeout error")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("probe timeout must not unwrap to context.DeadlineExceeded: %v", err)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected transient net.Error timeout, got %T: %v", err, err)
	}

	magpieProbeTimeout = 2 * time.Second
	parentCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err = verifyMagpieIdentity(parentCtx, srv.URL, "inst-1", srv.Client())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected parent context.DeadlineExceeded, got %v", err)
	}
}

func TestRedirectPolicyAndCertErrorsAreNotTransportErrors(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer origin.Close()

	client := &Client{Provider: Provider{Name: "p", Protocol: ProtocolOpenAIChat, BaseURL: origin.URL}}
	var redirectErr error
	for _, err := range client.Stream(context.Background(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
		redirectErr = err
		break
	}
	if redirectErr == nil {
		t.Fatal("expected redirect error")
	}
	var te *TransportError
	if errors.As(redirectErr, &te) {
		t.Fatalf("redirect policy error wrapped in TransportError: %v", redirectErr)
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()
	tlsClient := &Client{Provider: Provider{Name: "tls", Protocol: ProtocolOpenAIChat, BaseURL: tlsSrv.URL}}
	var certErr error
	for _, err := range tlsClient.Stream(context.Background(), Request{Model: "m", Messages: []Message{TextMessage("user", "hi")}}) {
		certErr = err
		break
	}
	if certErr == nil {
		t.Fatal("expected TLS certificate error")
	}
	if errors.As(certErr, &te) {
		t.Fatalf("x509 cert error wrapped in TransportError: %v", certErr)
	}
	for _, err := range []error{redirectErr, certErr} {
		if !errors.As(err, new(*RequestError)) || IsTransientError(err) || IsFailoverEligibleError(err) {
			t.Errorf("wrong permanent request failure: %T %v", err, err)
		}
	}
	if !errors.Is(redirectErr, errRedirectBlocked) {
		t.Fatal("lost redirect policy cause")
	}
}

func TestMagpieDialAndProbeErrorsAreTransportErrors(t *testing.T) {
	ResetMagpieCache()
	t.Cleanup(ResetMagpieCache)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()

	probeErr := verifyMagpieIdentity(context.Background(), "http://"+addr, "inst-1", nil)
	var te *TransportError
	if !errors.As(probeErr, &te) {
		t.Fatalf("verifyMagpieIdentity dial error = %T (%v), want TransportError", probeErr, probeErr)
	}

	origBackoff := listModelsRetryBackoff
	listModelsRetryBackoff = time.Millisecond
	t.Cleanup(func() { listModelsRetryBackoff = origBackoff })

	_, listErr := ListMagpieModels(context.Background(), Provider{Name: "magpie", BaseURL: "http://" + addr})
	if !errors.As(listErr, &te) {
		t.Fatalf("ListMagpieModels dial error = %T (%v), want TransportError", listErr, listErr)
	}
}

func TestMagpieCatalogRejectsUnverifiedGatewayWithoutRetry(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.URL.Path != "/api/hello" || r.Header.Get("Authorization") != "" {
					t.Error("unverified catalog request")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"name":"magpie","instance_id":"other","error":"insufficient_quota"}`)
			}))
			defer srv.Close()
			_, err := ListMagpieModels(t.Context(), Provider{Name: "magpie", BaseURL: srv.URL, InstanceID: "expected", APIKey: "test-key"})
			if err == nil || requests.Load() != 1 || strings.Contains(err.Error(), "insufficient_quota") {
				t.Fatalf("requests=%d, err=%v", requests.Load(), err)
			}
			if status == http.StatusOK {
				if !errors.As(err, new(*MagpieIdentityError)) || IsTransientError(err) || IsFailoverEligibleError(err) {
					t.Fatalf("untrusted instance: %v", err)
				}
				return
			}
			var rejection *HTTPError
			if !errors.As(err, &rejection) || rejection.StatusCode != status || rejection.IsQuotaExhausted() || IsTransientError(err) != (status == http.StatusTooManyRequests) {
				t.Fatalf("unexpected gateway rejection: %v", err)
			}
		})
	}
}

func TestMagpieHelloReadFailureClassification(t *testing.T) {
	reset := &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
	for _, tc := range []struct {
		name    string
		body    string
		readErr error
	}{
		{"reset", `{"name":"magpie","instance_id":"sensitive`, reset},
		{"short HTTP body", `{"name":"magpie","instance_id":"sensitive`, io.ErrUnexpectedEOF},
		{"invalid JSON in a complete body", `{"name":"magpie","instance_id":"sensitive`, nil},
		{"oversize", `{"name":"magpie","instance_id":"` + strings.Repeat("a", 64<<10), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				var body io.Reader = strings.NewReader(tc.body)
				if tc.readErr != nil {
					body = io.MultiReader(body, iotest.ErrReader(tc.readErr))
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
			})}
			err := verifyMagpieIdentity(t.Context(), "http://127.0.0.1", "expected", client)
			if err == nil || strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("unsafe result: %v", err)
			}
			if tc.readErr == nil {
				if !errors.As(err, new(*MagpieIdentityError)) || IsTransientError(err) {
					t.Fatalf("identity error: %T %v", err, err)
				}
			} else if !errors.As(err, new(*TransportError)) || !errors.Is(err, tc.readErr) || !IsTransientError(err) {
				t.Fatalf("lost transport cause: %T %v", err, err)
			}
		})
	}
}

func TestMagpieCatalogRetriesTruncatedHelloBeforeSendingKey(t *testing.T) {
	previous := listModelsRetryBackoff
	listModelsRetryBackoff = 0
	t.Cleanup(func() { listModelsRetryBackoff = previous })
	var probes, catalogs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			if r.Header.Get("Authorization") != "" {
				t.Error("credential sent before verification")
			}
			if probes.Add(1) == 1 {
				w.Header().Set("Content-Length", "200")
				_, _ = io.WriteString(w, `{"name":"magpie","instance_id":"par`)
				return
			}
			_, _ = io.WriteString(w, `{"name":"magpie","instance_id":"home"}`)
		case "/v1/models":
			catalogs.Add(1)
			if probes.Load() != 2 || r.Header.Get("Authorization") != "Bearer test-key" {
				t.Error("unexpected catalog request")
			}
			_, _ = io.WriteString(w, `{"data":[{"id":"m","tool_call":true}]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	models, err := ListMagpieModels(t.Context(), Provider{Name: "magpie", BaseURL: srv.URL, InstanceID: "home", APIKey: "test-key"})
	if err != nil || probes.Load() != 2 || catalogs.Load() != 1 || len(models) != 1 || models[0].ID != "m" {
		t.Fatalf("probes=%d catalogs=%d models=%v err=%v", probes.Load(), catalogs.Load(), models, err)
	}
}
