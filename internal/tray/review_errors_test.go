package tray

import (
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
)

func TestReviewFailureExplanations(t *testing.T) {
	for _, class := range []policy.ErrorClass{
		policy.ErrClassProviderStreamBreaker, policy.ErrClassProviderQuota, policy.ErrClassProviderTransient, policy.ErrClassProviderRejected,
		policy.ErrClassGitHubTransient, policy.ErrClassIncompleteRetry, policy.ErrClassUnverified, policy.ErrClassTimeout,
		policy.ErrClassInternal, policy.ErrClassCanceled, policy.ErrClassRefused, policy.ErrClassTooLarge,
	} {
		for _, lang := range []string{"zh", "en", "ja"} {
			a := NewApp(sampleClient())
			a.lang = lang
			at := &engine.AttemptView{ErrorClass: class, Error: "raw service diagnostic"}
			text := a.failureText(at)
			if text == "" || text == at.Error || strings.HasPrefix(text, "failure.") {
				t.Errorf("missing %s text for %s", lang, class)
			}
		}
	}
	f := sampleClient()
	f.prs[1].Current.LastFailure.ErrorClass = policy.ErrClassProviderStreamBreaker
	a, tt := newWindow(t, f)
	if !tt.HasText("模型流连续返回空响应或中断") || !tt.HasText(a.T("failure.models")) {
		t.Fatalf("missing model action: %q", tt.Texts())
	}
	click(t, tt, a.T("failure.models"))
	if a.page != string(PageSettings) || !tt.HasText(a.T("model.new")) || f.called("review fei-craft/ds-bot#4616") {
		t.Fatal("model remediation did not navigate safely")
	}
}
