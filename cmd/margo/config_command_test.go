package main

import (
	"bytes"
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

func TestConfigExplainIgnoresLegacyPTC(t *testing.T) {
	isolateConfigTest(t)
	for _, raw := range []string{`{}`, `{"ptc":true}`, `{"ptc":false}`} {
		writeTestConfig(t, raw)
		var code int
		out := captureStdout(t, func() { code = runConfig([]string{"explain", "--json"}) })
		if code != 0 {
			t.Fatalf("%s: explain exit %d", raw, code)
		}
		var got struct{ Settings []store.EffectiveSetting }
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		for _, s := range got.Settings {
			if s.Key == "ptc" {
				t.Errorf("%s: unexpected ptc setting %+v", raw, s)
			}
		}

		var validateCode int
		validateOut := captureStdout(t, func() { validateCode = runConfig([]string{"validate", "--json"}) })
		if validateCode != 0 {
			t.Fatalf("%s: validate exit %d: %s", raw, validateCode, validateOut)
		}
		var report struct {
			Valid  bool                `json:"valid"`
			Issues []store.ConfigIssue `json:"issues"`
		}
		if err := json.Unmarshal([]byte(validateOut), &report); err != nil {
			t.Fatalf("%s: unmarshal validate output %q: %v", raw, validateOut, err)
		}
		if !report.Valid || len(report.Issues) != 0 {
			t.Fatalf("%s: expected valid config with 0 issues, got %+v", raw, report)
		}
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

func TestConfigExplainOrderedRules(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{
  "rules_migrated": true,
  "model": "gpt-5",
  "github": { "user": "reviewer" },
  "routes": [
    { "name": "skip-bots", "authors": ["@*bot*"], "action": "skip" },
    { "name": "requested", "who": ["requested"], "action": "review" },
    { "name": "bot-ext", "repos": ["acme/bot"], "authors": ["CONTRIBUTOR", "NONE"], "action": "review", "auto_post": false, "model": "cheap" }
  ]
}`)

	// Bot matches #1 skip-bots.
	var code int
	out := captureStdout(t, func() {
		code = runConfig([]string{"explain", "--repo", "acme/bot", "--author", "dependabot[bot]", "--role", "NONE", "--json"})
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var got struct{ Settings []store.EffectiveSetting }
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["review.decision"].Value != "skip" || byKey["review.decision"].Note != "rule_skip" {
		t.Fatalf("bot decision = %+v", byKey["review.decision"])
	}
	if byKey["review.rule"].Value != "#1 skip-bots" {
		t.Fatalf("bot rule = %+v", byKey["review.rule"])
	}

	// Omitting --requested with an earlier who:requested rule reports unknown (reviewers_unknown).
	out = captureStdout(t, func() {
		code = runConfig([]string{"explain", "--repo", "acme/bot", "--author", "alice", "--role", "CONTRIBUTOR", "--json"})
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	got.Settings = nil
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	byKey = map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["review.decision"].Value != "unknown" || byKey["review.decision"].Source != "reviewers_unknown" {
		t.Fatalf("omitted --requested = decision=%+v, want unknown/reviewers_unknown", byKey["review.decision"])
	}

	// Passing --requested=false lets contributor on acme/bot match #3 bot-ext with model=cheap and auto_post=false.
	out = captureStdout(t, func() {
		code = runConfig([]string{"explain", "--repo", "acme/bot", "--author", "alice", "--role", "CONTRIBUTOR", "--requested=false", "--json"})
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	got.Settings = nil
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	byKey = map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["review.decision"].Value != "review" || byKey["review.decision"].Note != "rule_review" || byKey["review.rule"].Value != "#3 bot-ext" {
		t.Fatalf("bot contributor = decision=%+v rule=%+v", byKey["review.decision"], byKey["review.rule"])
	}
	if byKey["model"].Value != "cheap" || byKey["review.auto_post"].Value != "false" {
		t.Fatalf("model=%+v auto_post=%+v", byKey["model"], byKey["review.auto_post"])
	}

	// Requested review matches #2 requested.
	out = captureStdout(t, func() {
		code = runConfig([]string{"explain", "--repo", "other/repo", "--author", "alice", "--role", "CONTRIBUTOR", "--requested", "--json"})
	})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	got.Settings = nil
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	byKey = map[string]store.EffectiveSetting{}
	for _, s := range got.Settings {
		byKey[s.Key] = s
	}
	if byKey["review.decision"].Value != "review" || byKey["review.rule"].Value != "#2 requested" {
		t.Fatalf("requested = decision=%+v rule=%+v", byKey["review.decision"], byKey["review.rule"])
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
	for _, want := range []string{"watch.owners", "repo.indices", "[0]", "owner", "review.decision", "review.rule", "high"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
	out = captureStdout(t, func() { code = runConfig([]string{"explain", "--repo", "acme/discovered"}) })
	for _, want := range []string{"repo.watch_mode", "owner", "须由服务确认发现结果"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Fatalf("owner repo missing %s: %s", want, out)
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

func TestConfigLimitsViewSetAndRejectInvalid(t *testing.T) {
	isolateConfigTest(t)

	var stdout, stderr bytes.Buffer
	if code := runConfigLimitsIO(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("config limits exit %d: %s", code, stderr.String())
	}
	for _, want := range []string{"per_hour:", "3", "per_day:", "20", "tokens_per_day:", "unlimited"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("limits output %q missing %q", stdout.String(), want)
		}
	}

	stdout.Reset()
	stderr.Reset()
	if code := runConfigLimitsIO([]string{"--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("config limits --json exit %d: %s", code, stderr.String())
	}
	var got struct {
		PerHour      int   `json:"per_hour"`
		PerDay       int   `json:"per_day"`
		TokensPerDay int64 `json:"tokens_per_day"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal limits json: %v (%s)", err, stdout.String())
	}
	if got.PerHour != 3 || got.PerDay != 20 || got.TokensPerDay != 0 {
		t.Fatalf("default limits = %#v", got)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runConfigLimitsIO([]string{"--per-hour", "5", "--per-day", "40", "--tokens-per-day", "5M"}, &stdout, &stderr); code != 0 {
		t.Fatalf("config limits set exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "5M") || !strings.Contains(stdout.String(), "5000000") {
		t.Errorf("updated limits output = %q", stdout.String())
	}
	cfg, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watch.Limits.PerHour != 5 || cfg.Watch.Limits.PerDay != 40 || cfg.Watch.Limits.TokensPerDay != 5_000_000 {
		t.Fatalf("saved limits = %#v", cfg.Watch.Limits)
	}

	stdout.Reset()
	stderr.Reset()
	if code := runConfigLimitsIO([]string{"--tokens-per-day", "unlimited", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("config limits unlimited exit %d: %s", code, stderr.String())
	}
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PerHour != 5 || got.PerDay != 40 || got.TokensPerDay != 0 {
		t.Fatalf("limits after unlimited = %#v", got)
	}

	for _, bad := range [][]string{
		{"--per-hour", "-1"},
		{"--per-day", "-5"},
		{"--tokens-per-day", "-100"},
		{"--tokens-per-day", "not-a-number"},
		{"extra"},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := runConfigLimitsIO(bad, &stdout, &stderr); code != 2 {
			t.Errorf("config limits %v exit %d, want 2", bad, code)
		}
	}
	cfg, err = store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Watch.Limits.PerHour != 5 || cfg.Watch.Limits.PerDay != 40 || cfg.Watch.Limits.TokensPerDay != 0 {
		t.Fatalf("invalid calls mutated limits: %#v", cfg.Watch.Limits)
	}
}

func TestConfigExplainShowsRepoSettingsAndTokenBudgets(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{
		"model": "global-model",
		"watch": {
			"limits": {
				"tokens_per_day": 10000000
			}
		},
		"repos": [{
			"name": "o/r",
			"model": "repo-model",
			"effort": "high",
			"intensity": "heavy",
			"plan": "groups",
			"timeout": "20m",
			"idle_timeout": "3m",
			"language": "en",
			"tokens_per_day": 2000000
		}]
	}`)
	var code int
	out := captureStdout(t, func() {
		code = runConfig([]string{"explain", "--repo", "o/r", "--json"})
	})
	if code != 0 {
		t.Fatalf("explain exit %d: %s", code, out)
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
	wants := map[string]struct {
		value  string
		source string
	}{
		"intensity":                   {value: "heavy", source: "repos[0] (o/r)"},
		"plan":                        {value: "groups", source: "repos[0] (o/r)"},
		"timeout":                     {value: "20m0s", source: "repos[0] (o/r)"},
		"idle_timeout":                {value: "3m0s", source: "repos[0] (o/r)"},
		"language":                    {value: "en", source: "repos[0] (o/r)"},
		"repo.tokens_per_day":         {value: "2000000", source: "repos[0].tokens_per_day"},
		"watch.limits.tokens_per_day": {value: "10000000", source: "config"},
	}
	for key, want := range wants {
		gotSetting, ok := byKey[key]
		if !ok {
			t.Errorf("missing setting %q in %#v", key, byKey)
			continue
		}
		if gotSetting.Value != want.value || gotSetting.Source != want.source {
			t.Errorf("%s = {value:%q source:%q}, want {value:%q source:%q}", key, gotSetting.Value, gotSetting.Source, want.value, want.source)
		}
	}
}

func TestConfigValidateReportsInheritMigrationNoticeOnFirstRun(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"watch":{"owners":["acme"]},"repos":[{"name":"other/legacy","watch_mode":"inherit"}]}`)
	before, err := store.ReadConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate", "--json"}) })
	if code != 0 {
		t.Fatalf("validate exit %d: %s", code, out)
	}
	var got struct {
		Valid   bool                 `json:"valid"`
		Notices []store.ConfigNotice `json:"notices"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	if !got.Valid || len(got.Notices) != 1 || got.Notices[0].Code != store.NoticeLegacyInheritExcluded || got.Notices[0].Value != "other/legacy" {
		t.Fatalf("first config validate missed migration notice: %+v", got)
	}
	if after, err := store.ReadConfigFile(); err != nil || string(after) != string(before) {
		t.Fatalf("validation rewrote the file: %v", err)
	}
}

func TestConfigValidateReportsDuplicateKeyOnceWithPath(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"gateway/a","MODEL":"gateway/b"}`)
	var code int
	out := captureStdout(t, func() { code = runConfig([]string{"validate", "--json"}) })
	if code == 0 {
		t.Fatalf("expected non-zero exit for duplicate key, got %s", out)
	}
	var got struct {
		Valid    bool `json:"valid"`
		Problems []struct {
			Path    string `json:"path"`
			Message string `json:"message"`
		} `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	if got.Valid || len(got.Problems) != 1 {
		t.Fatalf("expected single duplicate-key problem, got %+v", got)
	}
	if got.Problems[0].Path != "model" || got.Problems[0].Message != "duplicate config key at model" {
		t.Fatalf("unexpected problem: %+v", got.Problems[0])
	}
}
