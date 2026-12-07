package api

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestDiscoverDuringConcurrentServeWrites hammers atomic serve.json
// replacement while discovery reads it; discovery must treat sharing
// violations and partially written files as not-running rather than hard
// errors.
func TestDiscoverDuringConcurrentServeWrites(t *testing.T) {
	state := t.TempDir()
	infoPath := filepath.Join(state, "serve.json")
	write := func() error {
		data, _ := json.Marshal(serveInfo{Addr: "127.0.0.1:1", PID: 1, Token: "t"})
		tmp, err := os.CreateTemp(state, "serve-*.json")
		if err != nil {
			return err
		}
		if _, err := tmp.Write(data); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
			return err
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
		if err := os.Rename(tmp.Name(), infoPath); err != nil {
			_ = os.Remove(tmp.Name())
			return err
		}
		return nil
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = write()
				}
			}
		}()
	}
	for range 200 {
		client, err := DiscoverIn(state)
		if err != nil && !errors.Is(err, ErrNotRunning) {
			t.Fatalf("discovery returned hard error: %v", err)
		}
		if client != nil {
			t.Fatalf("unexpected live client for unreachable addr")
		}
	}
	close(stop)
	wg.Wait()
}

func TestDiscoverTreatsPartialServeJSONAsNotRunning(t *testing.T) {
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "serve.json"), []byte(`{"addr":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DiscoverIn(state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("partial serve.json: err %v, want ErrNotRunning", err)
	}
}
