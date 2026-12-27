package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/review"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/store"
)

func TestRunnerContextWindowPrecedenceColdCache(t *testing.T) {
	store.IsolateUserDirsForTest(t)

	for _, tc := range []struct {
		name           string
		providerName   string
		officialID     string
		modelSel       string
		modelsConfig   map[string]store.ModelSettings
		modelsResponse string
		modelsStatus   int
		wantWindow     int
		wantModelCalls int32
	}{
		{
			name:           "valid remote provider info beats snapshot on cold cache",
			providerName:   "openai",
			officialID:     "openai",
			modelSel:       "openai/gpt-4.1",
			modelsResponse: `{"data":[{"id":"gpt-4.1","context_window":64000}]}`,
			modelsStatus:   http.StatusOK,
			wantWindow:     64000,
			wantModelCalls: 1,
		},
		{
			name:           "snapshot fills missing remote context window",
			providerName:   "openai",
			officialID:     "openai",
			modelSel:       "openai/gpt-4.1",
			modelsResponse: `{"data":[{"id":"gpt-4.1"}]}`,
			modelsStatus:   http.StatusOK,
			wantWindow:     1047576,
			wantModelCalls: 1,
		},
		{
			name:           "snapshot fills context window when remote catalog fails",
			providerName:   "openai",
			officialID:     "openai",
			modelSel:       "openai/gpt-4.1",
			modelsResponse: `upstream error`,
			modelsStatus:   http.StatusServiceUnavailable,
			wantWindow:     1047576,
			wantModelCalls: 1,
		},
		{
			name:         "explicit user config beats provider and snapshot without remote lookup",
			providerName: "openai",
			officialID:   "openai",
			modelSel:     "openai/gpt-4.1",
			modelsConfig: map[string]store.ModelSettings{
				"openai/gpt-4.1": {ContextWindow: 256000},
			},
			modelsResponse: `{"data":[{"id":"gpt-4.1","context_window":64000}]}`,
			modelsStatus:   http.StatusOK,
			wantWindow:     256000,
			wantModelCalls: 0,
		},
		{
			name:           "custom gateway named openai does not match official snapshot",
			providerName:   "openai",
			officialID:     "",
			modelSel:       "openai/gpt-4.1",
			modelsResponse: `{"data":[{"id":"gpt-4.1"}]}`,
			modelsStatus:   http.StatusOK,
			wantWindow:     0,
			wantModelCalls: 1,
		},
		{
			name:           "unknown model on custom provider keeps zero default",
			providerName:   "gateway",
			officialID:     "",
			modelSel:       "gateway/gpt-4.1",
			modelsResponse: `{"data":[{"id":"gpt-4.1"}]}`,
			modelsStatus:   http.StatusOK,
			wantWindow:     0,
			wantModelCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			llm.ResetRemoteModelsCacheForTest()
			t.Cleanup(llm.ResetRemoteModelsCacheForTest)

			var modelCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					modelCalls.Add(1)
					if tc.modelsStatus != http.StatusOK {
						http.Error(w, tc.modelsResponse, tc.modelsStatus)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.modelsResponse))
					return
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			if tc.officialID != "" {
				llm.SetOfficialProviderHostForTest(t, srv.URL, tc.officialID)
			}

			cfg := store.Config{
				Providers: []store.ProviderConfig{{
					Name:     tc.providerName,
					Protocol: store.ProtocolOpenAIChat,
					BaseURL:  srv.URL + "/v1",
				}},
				Models: tc.modelsConfig,
			}

			var gotWindow int
			_, err := executeReviewPasses(context.Background(), cfg, ReviewOptions{
				Model:      tc.modelSel,
				TargetOnly: true,
			}, &source.ReviewInput{}, func(_ context.Context, opts review.Options) (review.Result, error) {
				gotWindow = opts.ContextWindow
				return review.Result{}, nil
			})
			if err != nil {
				t.Fatalf("executeReviewPasses: %v", err)
			}
			if gotWindow != tc.wantWindow {
				t.Fatalf("ContextWindow = %d, want %d", gotWindow, tc.wantWindow)
			}
			if got := modelCalls.Load(); got != tc.wantModelCalls {
				t.Fatalf("/v1/models calls = %d, want %d", got, tc.wantModelCalls)
			}
		})
	}
}
