package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestConfigMigratePreviewAndApply(t *testing.T) {
	isolateConfigTest(t)
	in := `{"model":"vendor/x","watch":{"who":"requested","auto_post":true},"repos":[{"name":"acme/app","watch_mode":"inherit"}]}`
	writeTestConfig(t, in)
	run := func(args ...string) store.ConfigMigration {
		t.Helper()
		var text, detail bytes.Buffer
		if code := runConfigMigrate(append(args, "--json"), &text, &detail); code != 0 {
			t.Fatal(code, detail.String())
		}
		var p store.ConfigMigration
		if err := json.Unmarshal(text.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	preview := run()
	if preview.Applied || preview.From != 0 || preview.To != 1 || !preview.AutoPost || preview.AddedRules != 1 || len(preview.Excluded) != 1 || preview.Model != "//vendor/x" || len(preview.Rules) != 1 {
		t.Fatalf("%+v", preview)
	}
	if data, err := store.ReadConfigFile(); err != nil || string(data) != in {
		t.Fatal("preview changed input")
	}
	if _, err := os.Stat(preview.Backup); !os.IsNotExist(err) {
		t.Fatal("preview made a backup")
	}
	var stdout, stderr bytes.Buffer
	if runConfigMigrate([]string{"--apply", "--revision", "other"}, &stdout, &stderr) != 1 || !strings.Contains(stderr.String(), "changed") {
		t.Fatal("expected revision conflict")
	}
	done := run("--apply", "--revision", preview.Revision)
	if !done.Applied || done.Backup != preview.Backup {
		t.Fatal("conversion missing")
	}
	if b, err := os.ReadFile(done.Backup); err != nil || string(b) != in {
		t.Fatal("original not preserved")
	}
	after := run("--apply")
	if after.From != 1 || after.Applied || after.Backup != "" || len(after.Rules) != 1 || after.Model != preview.Model {
		t.Fatal("migration was not idempotent")
	}
}
func TestConfigMigrateNoUnsafeWrites(t *testing.T) {
	isolateConfigTest(t)
	var out bytes.Buffer
	if runConfigMigrate([]string{"--apply"}, &out, &out) != 0 {
		t.Fatal(out.String())
	}
	if _, err := store.ReadConfigFile(); !os.IsNotExist(err) {
		t.Fatal("new config created without a source")
	}
	for _, raw := range []string{
		`{"config_version":42}`,
		`{"future_option":"unused"}`,
		`{"watch":{"authors":[" MEMBER "]}}`,
		`{"watch":{"authors":[],"future_option":true},"watch":{"auto_post":true}}`,
	} {
		writeTestConfig(t, raw)
		if runConfigMigrate([]string{"--apply"}, &out, &out) != 1 {
			t.Fatalf("accepted unsupported source %s", raw)
		}
		if got, _ := store.ReadConfigFile(); string(got) != raw {
			t.Fatalf("input overwritten for %s", raw)
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestConfigMigrateRejectsExplicitEmptyRevision(t *testing.T) {
	isolateConfigTest(t)
	in := `{"model":"vendor/x"}`
	writeTestConfig(t, in)
	var stdout, stderr bytes.Buffer
	if code := runConfigMigrate([]string{"--apply", "--revision="}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, stderr=%q, want 2", code, stderr.String())
	}
	if got, err := store.ReadConfigFile(); err != nil || string(got) != in {
		t.Fatalf("empty --revision modified file: %v", err)
	}
}

func TestConfigMigrateReportsTextOutputWriteError(t *testing.T) {
	isolateConfigTest(t)
	writeTestConfig(t, `{"model":"vendor/x"}`)
	var stderr bytes.Buffer
	if code := runConfigMigrate(nil, failingWriter{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "disk full") {
		t.Fatalf("preview write failure: code=%d stderr=%q", code, stderr.String())
	}
	stderr.Reset()
	if code := runConfigMigrate([]string{"--apply"}, failingWriter{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "already applied") {
		t.Fatalf("apply write failure: code=%d stderr=%q", code, stderr.String())
	}
}

func TestConfigMigrateReportsScopedModelChangesFallbackReplacementAndActiveExclusions(t *testing.T) {
	t.Run("scoped model changes", func(t *testing.T) {
		isolateConfigTest(t)
		writeTestConfig(t, `{"repos":[{"name":"acme/app","model":"vendor/x"}],"people":[{"login":"alice","model":"vendor/y"}],"models":{"vendor/x":{"effort":"high"}}}`)
		var stdout, stderr bytes.Buffer
		if code := runConfigMigrate([]string{"--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		var plan store.ConfigMigration
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.ModelChanges) != 3 {
			t.Fatalf("model_changes = %+v, want 3 changes", plan.ModelChanges)
		}
		wantScopes := map[string]string{
			"repos[0].model":     "//vendor/x",
			"people[0].model":    "//vendor/y",
			`models["vendor/x"]`: "//vendor/x",
		}
		for _, ch := range plan.ModelChanges {
			if wantScopes[ch.Scope] != ch.To {
				t.Fatalf("unexpected model change: %+v", ch)
			}
			delete(wantScopes, ch.Scope)
		}
		if len(wantScopes) != 0 {
			t.Fatalf("missing model changes: %+v", wantScopes)
		}
		stdout.Reset()
		if code := runConfigMigrate(nil, &stdout, &stderr); code != 0 {
			t.Fatalf("text preview exit %d: %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), `repos[0].model: "vendor/x" -> "//vendor/x"`) || !strings.Contains(stdout.String(), `models["vendor/x"]: "vendor/x" -> "//vendor/x"`) {
			t.Fatalf("text preview missing model changes:\n%s", stdout.String())
		}
	})

	t.Run("replaced legacy fallback rule counted", func(t *testing.T) {
		isolateConfigTest(t)
		writeTestConfig(t, `{"rules_migrated":true,"watch":{"who":"requested"},"routes":[{"name":"default","who":["me"],"authors":["OWNER"],"action":"review"}]}`)
		var stdout, stderr bytes.Buffer
		if code := runConfigMigrate([]string{"--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		var plan store.ConfigMigration
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if plan.AddedRules != 1 || len(plan.Rules) != 1 || len(plan.Rules[0].Who) != 1 || plan.Rules[0].Who[0] != "requested" {
			t.Fatalf("unexpected replaced fallback preview: %+v", plan)
		}
	})

	t.Run("empty authors removes fallback rule without counting one", func(t *testing.T) {
		isolateConfigTest(t)
		writeTestConfig(t, `{"rules_migrated":true,"watch":{"authors":[]},"routes":[{"name":"default","who":["me"],"authors":["OWNER"],"action":"review"}]}`)
		var stdout, stderr bytes.Buffer
		if code := runConfigMigrate([]string{"--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		var plan store.ConfigMigration
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if plan.AddedRules != 0 || len(plan.Rules) != 0 {
			t.Fatalf("expected 0 fallbacks and 0 rules, got %+v", plan)
		}
	})

	t.Run("stale historical exclusion omitted when repo is now included", func(t *testing.T) {
		isolateConfigTest(t)
		writeTestConfig(t, `{"rules_migrated":true,"rules_migration_excluded_repos":["acme/app"],"repos":[{"name":"acme/app","watch_mode":"include"}]}`)
		var stdout, stderr bytes.Buffer
		if code := runConfigMigrate([]string{"--json"}, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr.String())
		}
		var plan store.ConfigMigration
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			t.Fatal(err)
		}
		if len(plan.Excluded) != 0 {
			t.Fatalf("expected no active exclusions for included repo, got %+v", plan.Excluded)
		}
	})
}
