package llm

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProviderCatalogRejectsInvalidSuccess(t *testing.T) {
	for _, body := range []string{`{"error":{"message":"bad catalog"}}`, `{"data":[],"error":"denied"}`, `{}`, `{"data":null}`, `null`, `{"data":[]}{"error":{"message":"gateway failure"}}`, `{"data":[]}noise`} {
		t.Run(body, func(t *testing.T) {
			ResetRemoteModelsCacheForTest()
			t.Cleanup(ResetRemoteModelsCacheForTest)
			var calls atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1, 2:
					fmt.Fprint(w, body)
				case 3:
					fmt.Fprint(w, `{"data":[{"id":"m","context_length":20000}]}`)
				default:
					fmt.Fprint(w, `{"data":[],"error":null}`)
				}
			}))
			defer s.Close()
			p := Provider{Name: "stub", BaseURL: s.URL, APIKey: "test-key"}
			if _, err := listMagpieModelsOnce(t.Context(), p); err == nil {
				t.Error("accepted invalid local catalog")
			}
			if n := LookupRemoteContextWindow(t.Context(), p, "m"); n != 0 {
				t.Errorf("unexpected window %d", n)
			}
			models, err := ListProviderModels(t.Context(), p, false)
			if err != nil || len(models) != 1 || models[0].ID != "m" || calls.Load() != 3 {
				t.Fatalf("gateway error cached as an empty catalog: %v %v calls=%d", models, err, calls.Load())
			}
			if list, err := ListProviderModels(t.Context(), p, true); err != nil || len(list) != 0 {
				t.Fatalf("valid empty catalog rejected: %v %v", list, err)
			}
			if list, err := ListProviderModels(t.Context(), p, false); err != nil || len(list) != 0 || calls.Load() != 4 {
				t.Fatal("valid empty catalog not cached")
			}
			if list, err := listMagpieModelsOnce(t.Context(), p); err != nil || len(list) != 0 {
				t.Fatal("valid empty local catalog rejected")
			}
		})
	}
}

func TestStreamQuotaExemptionSurvivesRedaction(t *testing.T) {
	data := `{"error":{"type":"rate_limit_error","message":"You exceeded your current quota. ` + strings.Repeat("x", 310) + ` Requests per minute exceeded. Please retry in 12s."}}`
	err := chatStreamError(data, "")
	if !err.Retryable() || err.status.IsQuotaExhausted() {
		t.Fatal("short rate limit misclassified as exhausted quota")
	}
}

func TestModelCatalogRejectsOversizedTrailingWhitespace(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":[]}`+strings.Repeat(" ", 8<<20))
	}))
	defer s.Close()
	_, err := listRemoteProviderModels(t.Context(), Provider{Name: "stub", BaseURL: s.URL})
	if err == nil || !strings.Contains(err.Error(), "exceeded") {
		t.Fatalf("oversized catalog: %v", err)
	}
}

func TestProviderErrorSignalsBeforeRedaction(t *testing.T) {
	until := time.Now().UTC().Add(6 * time.Minute).Truncate(time.Second)
	reset := "usage will reset at " + until.Format(time.DateTime) + " UTC"
	window := "5-hour usage limit. Your quota will reset when the current 5-hour window ends."
	for _, tc := range []struct {
		name, body, header string
		status             int
		window, billing    bool
	}{
		{"plain", reset, "", 429, false, false},
		{"long JSON", fmt.Sprintf(`{"error":{"message":"%s %s"}}`, strings.Repeat("x", 310), reset), "", 429, false, false},
		{"window", window, "", 429, true, false},
		{"header wins", window + " " + reset, "3", 429, false, false},
		{"billing", "credits exhausted", "", 402, false, true},
		{"outer billing with nested diagnostic", `{"code":"insufficient_quota","error":{"message":"Account disabled"}}`, "", 429, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			p := Provider{Name: "stub", Protocol: ProtocolOpenAIChat, BaseURL: s.URL, APIKey: "test-key"}
			c := Client{Provider: p}
			var postErr error
			for _, streamErr := range c.Stream(t.Context(), Request{Model: "m"}) {
				if streamErr != nil {
					postErr = streamErr
				}
			}
			_, remoteErr := listRemoteProviderModels(t.Context(), p)
			_, localErr := listMagpieModelsOnce(t.Context(), p)
			for name, err := range map[string]error{"post": postErr, "remote": remoteErr, "local": localErr} {
				var e *HTTPError
				if !errors.As(err, &e) {
					t.Errorf("%s did not classify HTTP status: %v", name, err)
					continue
				}
				if e.Body != SanitizeErrorBodyWithSecrets(tc.body, p.APIKey) {
					t.Errorf("%s retained unsanitized text", name)
				}
				if e.IsQuotaExhausted() != tc.billing || e.UsageWindowLimited() != tc.window {
					t.Errorf("%s billing=%t window=%t", name, e.IsQuotaExhausted(), e.UsageWindowLimited())
				}
				if tc.header != "" {
					if e.RetryAfter != 3*time.Second {
						t.Errorf("%s header lost", name)
					}
				} else if !tc.billing && !tc.window && !e.RetryAfterAt.Equal(until) {
					t.Errorf("%s lost usage deadline: %v", name, e.RetryAfterAt)
				}
			}
		})
	}
}
