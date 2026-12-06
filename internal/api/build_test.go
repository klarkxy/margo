package api

import (
	"runtime/debug"
	"testing"

	"github.com/klarkxy/margo/internal/store"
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
	for _, tc := range []struct {
		name   string
		status Status
		local  string
		want   Compatibility
	}{
		{"same", Status{Version: "v1.2.3", SchemaVersion: store.SchemaVersion}, "v1.2.3", NoVersionWarning},
		{"unknown", Status{Version: "unknown", SchemaVersion: store.SchemaVersion}, "v1.2.3", NoVersionWarning},
		{"older schema", Status{Version: "0.1.0", SchemaVersion: 4}, "v1.2.3", ServiceSchemaOlder},
		{"newer schema", Status{Version: "v1.2.3", SchemaVersion: store.SchemaVersion + 1}, "v1.2.3", ServiceSchemaNewer},
		{"different build", Status{Version: "0.1.0", SchemaVersion: store.SchemaVersion}, "v1.2.3", ServiceBuildMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.status.compatibility(tc.local); got != tc.want {
				t.Fatalf("compatibility = %v, want %v", got, tc.want)
			}
		})
	}
}
