package tray

import (
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

func TestAttemptErrorTextLocalizesTooLarge(t *testing.T) {
	m := &Model{status: api.Status{Language: "zh"}}
	tooLarge := engine.AttemptView{
		ErrorClass: policy.ErrClassTooLarge,
		Error:      "too_large: 13000 lines, over the 5000 line limit",
	}
	if got := m.attemptErrorText(tooLarge); got != "13000 行，超过 5000 行上限" {
		t.Fatalf("zh detail = %q", got)
	}
	other := engine.AttemptView{ErrorClass: policy.ErrClassInternal, Error: "boom"}
	if got := m.attemptErrorText(other); got != "boom" {
		t.Fatalf("other detail = %q", got)
	}
}

func TestConfigFormMaxLines(t *testing.T) {
	base := store.DefaultConfig()
	base.Model = "m"
	base.Repos = []store.RepoConfig{{Name: "o/r"}}

	f := newConfigForm(base)
	f.MaxLines = "5000"
	cfg, err := f.toConfig(base)
	if err != nil || cfg.MaxLines != 5000 {
		t.Fatalf("global max_lines = %d, err %v", cfg.MaxLines, err)
	}

	f.MaxLines = "-1"
	if _, err := f.toConfig(base); err == nil {
		t.Fatal("a negative global max_lines must be rejected")
	}

	f = newConfigForm(base)
	f.RepoMaxLinesInputs = map[string]string{"o/r": "800"}
	cfg, err = f.toConfig(base)
	if err != nil || len(cfg.Repos) != 1 || cfg.Repos[0].MaxLines != 800 {
		t.Fatalf("repo max_lines = %#v, err %v", cfg.Repos, err)
	}
	fields, err := f.changedFields(base)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, field := range fields {
		if field == "repos.o/r.max_lines" {
			found = true
		}
	}
	if !found {
		t.Fatalf("changed fields = %v, want repos.o/r.max_lines", fields)
	}

	f.RepoMaxLinesInputs = map[string]string{"o/r": "-5"}
	if _, err := f.toConfig(base); err == nil {
		t.Fatal("a negative repo max_lines must be rejected")
	}
}
