package main

import (
	"bytes"
	"encoding/json"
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
	for _, raw := range []string{`{"config_version":42}`, `{"future_option":"unused"}`, `{"watch":{"authors":[" MEMBER "]}}`} {
		writeTestConfig(t, raw)
		if runConfigMigrate([]string{"--apply"}, &out, &out) != 1 {
			t.Fatal("accepted unsupported source")
		}
		if got, _ := store.ReadConfigFile(); string(got) != raw {
			t.Fatal("input overwritten")
		}
	}
}
