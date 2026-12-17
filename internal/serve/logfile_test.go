package serve

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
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
