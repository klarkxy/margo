package api

import (
	"runtime/debug"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/state"
)

const (
	unknownBuild = "unknown"
	// Older desktop clients round-trip the entire configuration and would
	// silently discard owner settings and repository auto-review overrides.
	APIVersion = 4
)

var buildVersion = func() string {
	info, _ := debug.ReadBuildInfo()
	return versionFromBuildInfo(info)
}()

// BuildVersion identifies the executable making the call. A running
// daemon can still report an earlier version after a binary upgrade.
func BuildVersion() string { return buildVersion }

func versionFromBuildInfo(info *debug.BuildInfo) string {
	if info == nil {
		return unknownBuild
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	var revision string
	var dirty bool
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			dirty = setting.Value == "true"
		}
	}
	if revision == "" {
		return unknownBuild
	}
	version := "git-" + revision[:min(12, len(revision))]
	if dirty {
		version += "+dirty"
	}
	return version
}

type Compatibility int

const (
	NoVersionWarning Compatibility = iota
	ServiceSchemaOlder
	ServiceSchemaNewer
	LegacyServiceBuild
	ServiceBuildUnreported
)

func (s Status) Compatibility() Compatibility {
	switch {
	case s.APIVersion > APIVersion || s.FormatVersion > state.FormatVersion:
		return ServiceSchemaNewer
	case s.APIVersion < APIVersion || (s.FormatVersion > 0 && s.FormatVersion < state.FormatVersion):
		return ServiceSchemaOlder
	case s.Version == llm.Version:
		return LegacyServiceBuild
	case s.Version == "":
		return ServiceBuildUnreported
	default:
		return NoVersionWarning
	}
}
