package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func isolateConfigTest(t *testing.T) {
	t.Helper()
	restoreConfig := store.SetConfigDirForTest(t.TempDir())
	t.Cleanup(restoreConfig)
}

func writeTestConfig(t *testing.T, content string) {
	t.Helper()
	path, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestConfigPathCommand(t *testing.T) {
	isolateConfigTest(t)
	out := captureStdout(t, func() {
		if code := runConfig([]string{"path"}); code != 0 {
			t.Errorf("exit %d", code)
		}
	})
	want, err := store.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != want {
		t.Errorf("path output %q, want %q", out, want)
	}
}

func TestConfigValidateValid(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"m","watch":{"interval":"2m"}}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate"}) })
	if code != 0 {
		t.Errorf("exit %d: %s", code, out)
	}
}

func TestConfigValidateUnknownKeys(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"m","watch":{"max_job":2},"repos":[{"name":"o/r","modle":"x"}]}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate", "--json"}) })
	if code != 1 {
		t.Fatalf("exit %d, want 1: %s", code, out)
	}
	var got struct {
		Valid    bool `json:"valid"`
		Problems []struct {
			Path       string `json:"path"`
			Suggestion string `json:"suggestion"`
		} `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	if got.Valid {
		t.Error("valid should be false")
	}
	paths := map[string]string{}
	for _, p := range got.Problems {
		paths[p.Path] = p.Suggestion
	}
	if paths["watch.max_job"] != "max_jobs" || paths["repos[0].modle"] != "model" {
		t.Errorf("problems %#v", got.Problems)
	}
	code = 0
	out = captureStdout(t, func() { code = runConfig([]string{"validate"}) })
	if code != 1 || !strings.Contains(out, "watch.max_job") || !strings.Contains(out, "did you mean max_jobs") {
		t.Errorf("text output %q (exit %d)", out, code)
	}
}

func TestConfigValidateInvalidConfig(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"m","watch":{"who":"bogus"}}`)
	var code int
	captureStdout(t, func() { code = runConfig([]string{"validate"}) })
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}

func TestConfigExplain(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"m","concurrency":5,"repos":[{"name":"o/r","model":"repo-model"}],"people":[{"login":"me","model":"person-model"}]}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"explain"}) })
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if !strings.Contains(out, "watch.max_jobs") || !strings.Contains(out, "deprecated") {
		t.Errorf("explain output missing deprecation: %q", out)
	}
	if !strings.Contains(out, "idle_timeout = max silence") {
		t.Errorf("missing time-limit footer: %q", out)
	}

	out = captureStdout(t, func() { code = runConfig([]string{"explain", "--repo", "o/r", "--author", "me", "--json"}) })
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var got struct {
		Settings []store.EffectiveSetting `json:"settings"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	byKey := map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["model"].Value != "repo-model" || !strings.HasPrefix(byKey["model"].Source, "repos[0]") {
		t.Errorf("model %#v", byKey["model"])
	}
	out = captureStdout(t, func() { code = runConfig([]string{"explain", "--repo", "o/r", "--model", "flag-model", "--json"}) })
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	byKey = map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["model"].Value != "flag-model" || byKey["model"].Source != "flag" {
		t.Errorf("flag model %#v", byKey["model"])
	}
}

func TestConfigValidateReportsDanglingPoolProvider(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"@daily","model_selections_migrated":true,"pools":{"daily":{"models":["missing/model"]}}}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate"}) })
	if code != 1 || !strings.Contains(out, "unknown model provider") {
		t.Fatalf("config validation = %d, %q", code, out)
	}
}

func TestDiscovery_T06ValidateAndExplain(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"watch":{"owners":["acme"]},"repos":[{"name":" Acme/R ","watch":true},{"path":"local"},{"name":"acme/r","watch_mode":"exclude"}]}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate", "--json"}) })
	var result struct {
		Valid    bool
		Problems []struct{ Path string }
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || code != 1 || result.Valid || len(result.Problems) != 2 || result.Problems[0].Path != "repos[0].name" || result.Problems[1].Path != "repos[1].name" {
		t.Fatal(code, out)
	}
	out = captureStdout(t, func() { code = runConfig([]string{"explain", "--repo", "acme/R"}) })
	if code != 0 || !strings.Contains(out, "[0 1]") || !strings.Contains(out, "config_conflict") {
		t.Fatal(code, out)
	}
	writeTestConfig(t, `{"watch":{"owners":["acme"]},"repos":[{"name":" Acme/R ","watch":false,"effort":"high"}]}`)
	out = captureStdout(t, func() { code = runConfig([]string{"explain", "--repo", "acme/R"}) })
	for _, want := range []string{"watch.owners", "repo.indices", "[0]", "inherit", "repos[0].watch", "watch.who", "watch.authors", "须由服务确认发现结果", "high"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
}

func TestConfigValidateLegacyNotices(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"repos":[{"path":"D:/x"}],"routes":[{"repos":["D:\\code\\x"]}]}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate", "--json"}) })
	var got struct {
		Valid    bool                 `json:"valid"`
		Problems []any                `json:"problems"`
		Notices  []store.ConfigNotice `json:"notices"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || !got.Valid || len(got.Notices) != 2 {
		t.Fatalf("validate json code=%d out=%s err=%v", code, out, err)
	}
	if got.Notices[0].Code != store.NoticeLegacyPathOnlyRepo || got.Notices[1].Code != store.NoticeRoutePathPattern {
		t.Fatalf("notices = %#v", got.Notices)
	}
	code = 1
	out = captureStdout(t, func() { code = runConfig([]string{"validate"}) })
	if code != 0 || !strings.Contains(out, "note: repos[0]: repository entry identified only by local path \"D:/x\"") || !strings.Contains(out, `note: routes[0].repos[0]: "D:\\code\\x" is a local path`) {
		t.Fatalf("validate text code=%d out=%q", code, out)
	}
}
