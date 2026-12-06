package api

import (
	"runtime/debug"

	"github.com/klarkxy/margo/internal/store"
)

const unknownBuild = "unknown"

var buildVersion = func() string {
	info, _ := debug.ReadBuildInfo()
	return versionFromBuildInfo(info)
}()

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
	ServiceBuildMismatch
)

func (s Status) Compatibility() Compatibility {
	return s.compatibility(buildVersion)
}

func (s Status) compatibility(localBuild string) Compatibility {
	switch {
	case s.SchemaVersion > 0 && s.SchemaVersion < store.SchemaVersion:
		return ServiceSchemaOlder
	case s.SchemaVersion > store.SchemaVersion:
		return ServiceSchemaNewer
	case localBuild != unknownBuild && s.Version != "" && s.Version != unknownBuild && s.Version != localBuild:
		return ServiceBuildMismatch
	default:
		return NoVersionWarning
	}
}
