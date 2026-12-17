package serve

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestServeLogMirrorsEveryLineToTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	var terminal bytes.Buffer
	sink, closeSink := openServeLog(&terminal, path, maxServeLogBytes)
	defer closeSink()
	for _, line := range []string{"first\n", "second\n"} {
		if _, err := sink.Write([]byte(line)); err != nil {
			t.Fatalf("write %q: %v", line, err)
		}
	}
	if got := terminal.String(); got != "first\nsecond\n" {
		t.Fatalf("terminal output = %q", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log: %v", err)
	}
	if string(data) != "first\nsecond\n" {
		t.Fatalf("serve.log = %q, want the same lines once", data)
	}
}

func TestServeLogDoesNotDuplicateWhenLogWriterIsTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sink, closeSink := openServeLog(f, path, maxServeLogBytes)
	defer closeSink()
	if _, err := sink.Write([]byte("only once\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log: %v", err)
	}
	if string(data) != "only once\n" {
		t.Fatalf("serve.log = %q, want the line exactly once", data)
	}
}

func TestServeLogRotatesOnceAndKeepsWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.log")
	var terminal bytes.Buffer
	sink, closeSink := openServeLog(&terminal, path, 16)
	defer closeSink()
	const line = "0123456789\n"
	for range 5 {
		if _, err := sink.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(terminal.String(), line); got != 5 {
		t.Fatalf("terminal kept %d lines, want 5", got)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log: %v", err)
	}
	if string(current) != line {
		t.Fatalf("serve.log after rotation = %q, want one fresh line", current)
	}
	previous, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("read serve.log.1: %v", err)
	}
	if string(previous) != line {
		t.Fatalf("serve.log.1 = %q, want the last rotated line", previous)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if len(names) != 2 {
		t.Fatalf("state dir holds %v, want only serve.log and serve.log.1", names)
	}
}

func TestServeLogAppendsToAnExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	if err := os.WriteFile(path, []byte("earlier run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sink, closeSink := openServeLog(&bytes.Buffer{}, path, maxServeLogBytes)
	defer closeSink()
	if _, err := sink.Write([]byte("this run\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "earlier run\nthis run\n" {
		t.Fatalf("serve.log = %q, want the earlier run kept", data)
	}
}

func TestServeLogKeepsRunningWhenTheFileCannotBeOpened(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing", "serve.log")
	var terminal bytes.Buffer
	sink, closeSink := openServeLog(&terminal, path, maxServeLogBytes)
	defer closeSink()
	if _, err := sink.Write([]byte("still logging\n")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(terminal.String(), "cannot open") || !strings.Contains(terminal.String(), "still logging") {
		t.Fatalf("terminal output = %q", terminal.String())
	}
}

// Every rotation replaces serve.log.1. On Windows that only works when the
// writer closed the rotated file first, so the second and third rotation
// prove the rotated handle was released.
func TestServeLogRotatesRepeatedlyAndReplacesThePreviousRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.log")
	var terminal bytes.Buffer
	sink, closeSink := openServeLog(&terminal, path, 16)
	defer closeSink()
	const line = "0123456789\n"
	for round := range 3 {
		if _, err := sink.Write([]byte("round " + string(rune('a'+round)) + "\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := sink.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log: %v", err)
	}
	if string(current) != line {
		t.Fatalf("serve.log = %q, want only the line written after the last rotation", current)
	}
	previous, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("read serve.log.1: %v", err)
	}
	if string(previous) != "round c\n" {
		t.Fatalf("serve.log.1 = %q, want the content of the last rotation", previous)
	}
	if strings.Contains(string(previous), "round a") || strings.Contains(string(previous), "round b") {
		t.Fatalf("serve.log.1 kept an older rotation: %q", previous)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("state dir holds %d files, want serve.log and serve.log.1", len(entries))
	}
	if got := strings.Count(terminal.String(), line); got != 3 {
		t.Fatalf("terminal kept %d lines, want 3", got)
	}
	// The rotated file must be removable while the writer is still open,
	// which fails on Windows when a handle is leaked.
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatalf("remove serve.log.1 while the writer is open: %v", err)
	}
	closeSink()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove serve.log after close: %v", err)
	}
}

func TestServeLogKeepsWritingWhenRotationIsBlocked(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "serve.log")
	// A directory in place of serve.log.1 makes the rename fail on every
	// platform, the way a viewer holding the file open does on Windows.
	if err := os.Mkdir(path+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	var terminal bytes.Buffer
	sink, closeSink := openServeLog(&terminal, path, 16)
	defer closeSink()
	const line = "0123456789\n"
	// The second line crosses the limit, so this is exactly one blocked rotation.
	for range 2 {
		if _, err := sink.Write([]byte(line)); err != nil {
			t.Fatalf("write while rotation is blocked: %v", err)
		}
	}
	if !strings.Contains(terminal.String(), "rotating") || !strings.Contains(terminal.String(), "keeping the current file") {
		t.Fatalf("terminal did not report the blocked rotation: %q", terminal.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log: %v", err)
	}
	if string(data) != line+line {
		t.Fatalf("serve.log = %q, want both lines kept while rotation was blocked", data)
	}
	// Clearing the obstruction lets the next rotation succeed.
	if err := os.Remove(path + ".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := sink.Write([]byte(line)); err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read serve.log after the retry: %v", err)
	}
	if string(current) != line {
		t.Fatalf("serve.log = %q, want only the line written after the retry", current)
	}
	previous, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("read serve.log.1 after the retry: %v", err)
	}
	if string(previous) != line+line {
		t.Fatalf("serve.log.1 = %q, want the two lines kept while rotation was blocked", previous)
	}
}

// logLinesIn counts the lines held by serve.log and its rotation.
func logLinesIn(t *testing.T, path string) map[string]int {
	t.Helper()
	seen := map[string]int{}
	for _, name := range []string{path, path + ".1"} {
		data, err := os.ReadFile(name)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatalf("read %s: %v", name, err)
		}
		for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if line != "" {
				seen[line]++
			}
		}
	}
	return seen
}

// The whole run fits in serve.log plus one rotation, so every line is still
// there after the rotation ran under the writers.
func TestServeLogSerializesConcurrentWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	sink, closeSink := openServeLog(io.Discard, path, 4096)
	defer closeSink()
	const writers, lines = 8, 50
	var wg sync.WaitGroup
	for writer := range writers {
		id := writer
		wg.Add(1)
		go func() {
			defer wg.Done()
			for line := range lines {
				payload := fmt.Sprintf("writer %d line %d\n", id, line)
				if n, err := sink.Write([]byte(payload)); err != nil || n != len(payload) {
					t.Errorf("write %q: n=%d err=%v", payload, n, err)
				}
			}
		}()
	}
	wg.Wait()
	seen := logLinesIn(t, path)
	if len(seen) != writers*lines {
		t.Fatalf("logs hold %d distinct lines, want %d", len(seen), writers*lines)
	}
	for line, count := range seen {
		if count != 1 {
			t.Fatalf("line %q written %d times", line, count)
		}
	}
}

// Only the last rotation survives here, so the test checks that lines are
// never torn or duplicated while the close, rename and reopen run.
func TestLogFileSerializesConcurrentWritersAcrossRotations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	file, err := openLogFile(path, 2048)
	if err != nil {
		t.Fatal(err)
	}
	defer file.close()
	const writers, lines = 8, 40
	var wg sync.WaitGroup
	for writer := range writers {
		id := writer
		wg.Add(1)
		go func() {
			defer wg.Done()
			for line := range lines {
				payload := fmt.Sprintf("writer %d line %d\n", id, line)
				if n, err := file.Write([]byte(payload)); err != nil || n != len(payload) {
					t.Errorf("write %q: n=%d err=%v", payload, n, err)
				}
			}
		}()
	}
	wg.Wait()
	if warning := file.takeWarning(); warning != "" {
		t.Fatalf("unexpected rotation warning: %s", warning)
	}
	seen := logLinesIn(t, path)
	if len(seen) == 0 {
		t.Fatal("concurrent writers left no lines")
	}
	for line, count := range seen {
		if count != 1 {
			t.Fatalf("line %q written %d times", line, count)
		}
	}
}
