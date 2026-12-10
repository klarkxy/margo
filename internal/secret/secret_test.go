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
