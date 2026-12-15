package secret

import (
	"errors"
	"testing"
)

func TestMemoryBackendRoundTrip(t *testing.T) {
	UseMemoryForTest(t)
	if _, err := Get("gateway"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing key error = %v", err)
	}
	if err := Set("gateway", "test-key"); err != nil {
		t.Fatal(err)
	}
	key, err := Get("gateway")
	if err != nil || key != "test-key" {
		t.Fatalf("Get = %q, %v", key, err)
	}
	if err := Delete("gateway"); err != nil {
		t.Fatal(err)
	}
	if err := Delete("gateway"); err != nil {
		t.Fatalf("deleting a missing key must be idempotent: %v", err)
	}
	if _, err := Get("gateway"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key error = %v", err)
	}
}

func TestGitHubNamespaceIsolatedFromProvidersAndCaseInsensitive(t *testing.T) {
	UseMemoryForTest(t)
	if err := Set("octocat", "provider-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := GetGitHub("octocat"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("provider secret leaked into GitHub namespace: %v", err)
	}
	if err := SetGitHub("OctoCat", "gho_dedicated_token"); err != nil {
		t.Fatal(err)
	}
	got, err := GetGitHub("octocat")
	if err != nil || got != "gho_dedicated_token" {
		t.Fatalf("GetGitHub(octocat) = %q, %v", got, err)
	}
	if provKey, err := Get("octocat"); err != nil || provKey != "provider-secret" {
		t.Fatalf("provider key overwritten: %q, %v", provKey, err)
	}
	if err := DeleteGitHub("OCTOCAT"); err != nil {
		t.Fatal(err)
	}
	if _, err := GetGitHub("octocat"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected deleted GitHub token, got %v", err)
	}
	if provKey, err := Get("octocat"); err != nil || provKey != "provider-secret" {
		t.Fatalf("DeleteGitHub touched provider key: %q, %v", provKey, err)
	}
}

func TestRealBackendPanicsInTests(t *testing.T) {
	UseMemoryForTest(t)
	currentBackend.Lock()
	currentBackend.backend = keyringBackend{}
	currentBackend.Unlock()
	defer UseMemoryForTest(t)
	defer func() {
		if recover() == nil {
			t.Fatal("real backend did not panic under testing.Testing")
		}
	}()
	_, _ = Get("gateway")
}
