package main

import (
	"github.com/klarkxy/margo/internal/engine"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/policy"
	"github.com/klarkxy/margo/internal/store"
)

// attemptErrorText renders an attempt error for the terminal. A too_large
// result keeps its reason code in the attempt record and in JSON output, and
// is shown here in the configured language.
func attemptErrorText(a engine.AttemptView, lang string) string {
	message := llm.SanitizeErrorText(a.Error)
	if a.ErrorClass == policy.ErrClassTooLarge {
		if detail, ok := policy.TooLargeDetail(message, lang); ok {
			return detail
		}
	}
	return message
}

// cliLanguage reports the configured language for localized CLI messages. An
// unreadable configuration falls back to the default language.
func cliLanguage() string {
	cfg, err := store.LoadConfig()
	if err != nil {
		return ""
	}
	return cfg.Language
}
