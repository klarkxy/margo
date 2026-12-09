package api

import (
	"runtime/debug"
	"testing"

	"github.com/klarkxy/margo/internal/state"
)

func TestVersionFromBuildInfo(t *testing.T) {
	for _, tc := range []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"unstamped", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, "unknown"},
		{"module release", &debug.BuildInfo{Main: debug.Module{Version: "v1.2.3"}}, "v1.2.3"},
		{"VCS fallback", &debug.BuildInfo{
			Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: "0123456789abcdef"},
				{Key: "vcs.modified", Value: "true"},
			},
		}, "git-0123456789ab+dirty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := versionFromBuildInfo(tc.info); got != tc.want {
				t.Fatalf("build version = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServiceBuildAndSchemaCompatibility(t *testing.T) {
	originalBuild := buildVersion
	t.Cleanup(func() { buildVersion = originalBuild })
	for _, tc := range []struct {
		name   string
		status Status
		local  string
		want   Compatibility
	}{
		{"same", Status{Version: "v1.2.3", APIVersion: APIVersion, FormatVersion: state.FormatVersion}, "v1.2.3", NoVersionWarning},
		{"different build formats", Status{Version: "v1.2.3", APIVersion: APIVersion, FormatVersion: state.FormatVersion}, "git-0123456789ab", NoVersionWarning},
		{"unknown", Status{Version: "unknown", APIVersion: APIVersion, FormatVersion: state.FormatVersion}, "v1.2.3", NoVersionWarning},
		{"pre-v2 master sqlite service", Status{Version: "git-0123456789ab"}, "v2.0.0", ServiceSchemaOlder},
		{"older api version", Status{Version: "v1.2.3", APIVersion: 1}, "v2.0.0", ServiceSchemaOlder},
		{"newer api version", Status{Version: "v3.0.0", APIVersion: APIVersion + 1}, "v2.0.0", ServiceSchemaNewer},
		{"newer format version", Status{Version: "v2.1.0", APIVersion: APIVersion, FormatVersion: state.FormatVersion + 1}, "v2.0.0", ServiceSchemaNewer},
		{"legacy service build on v2", Status{Version: "0.1.0", APIVersion: APIVersion}, "v2.0.0", LegacyServiceBuild},
		{"legacy service with unknown local build", Status{Version: "0.1.0", APIVersion: APIVersion}, "unknown", LegacyServiceBuild},
		{"missing service build on v2", Status{APIVersion: APIVersion}, "v2.0.0", ServiceBuildUnreported},
		{"empty status treated as pre-v2", Status{}, "v2.0.0", ServiceSchemaOlder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buildVersion = tc.local
			if got := tc.status.Compatibility(); got != tc.want {
				t.Fatalf("compatibility = %v, want %v", got, tc.want)
			}
		})
	}
}
