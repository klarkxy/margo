package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func serveStatusFixture(t *testing.T, version string, schema int) string {
	t.Helper()
	cache := t.TempDir()
	t.Cleanup(store.SetCacheDirForTest(cache))
	state := filepath.Join(cache, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/status" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected service request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"version":%q,"schema_version":%d}`, version, schema)
	}))
	t.Cleanup(server.Close)
	data := fmt.Appendf(nil, `{"addr":%q,"token":"test-token"}`, strings.TrimPrefix(server.URL, "http://"))
	if err := os.WriteFile(filepath.Join(state, "serve.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestServeStatusReportsRunningBuildWithoutOpeningDatabase(t *testing.T) {
	state := serveStatusFixture(t, "0.1.0", 4)
	var stdout, stderr bytes.Buffer
	if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
		t.Fatalf("serve status exit = %d: %s", code, stderr.String())
	}
	if got := stdout.String(); got != "Service build: 0.1.0\nDatabase schema: 4\n" {
		t.Fatalf("serve status output = %q", got)
	}
	if got := stderr.String(); !strings.Contains(got, "Back up the database before restarting") {
		t.Fatalf("serve status warning = %q", got)
	}
	if _, err := os.Stat(filepath.Join(state, "margo.db")); !os.IsNotExist(err) {
		t.Fatalf("serve status should not open the database; stat err = %v", err)
	}
}

func TestServeStatusDistinguishesLegacyAndUnreportedBuilds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		want    string
	}{
		{"legacy", "0.1.0", "The running service build (0.1.0) predates this release."},
		{"unreported", "", "The running service does not report its build."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveStatusFixture(t, tc.version, store.SchemaVersion)
			var stdout, stderr bytes.Buffer
			if code := runServeStatus(context.Background(), &stdout, &stderr); code != 0 {
				t.Fatalf("serve status exit = %d: %s", code, stderr.String())
			}
			if got, want := stderr.String(), tc.want+" Restart the service with the updated binary.\n"; got != want {
				t.Fatalf("serve status warning = %q, want %q", got, want)
			}
		})
	}
}
