package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestOpenTrayLogWritesWhenFallbackFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", trayLogName)
	_, w, err := openTrayLog(path, failingWriter{err: errors.New("invalid handle")}, maxTrayLogBytes)
	if err != nil {
		t.Fatalf("openTrayLog: %v", err)
	}
	defer w.close()

	const msg = "tray: icon init failed\n"
	n, err := w.Write([]byte(msg))
	if err != nil || n != len(msg) {
		t.Fatalf("Write = (%d, %v), want (%d, nil)", n, err, len(msg))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != msg {
		t.Fatalf("tray.log = %q, want %q", data, msg)
	}
}

func TestOpenTrayLogMirrorsAndDeduplicatesSameFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, trayLogName)
	var mirror bytes.Buffer
	_, w, err := openTrayLog(path, &mirror, maxTrayLogBytes)
	if err != nil {
		t.Fatalf("openTrayLog: %v", err)
	}
	const line = "hello tray\n"
	if _, err := w.Write([]byte(line)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.close()
	if mirror.String() != line {
		t.Fatalf("mirror = %q, want %q", mirror.String(), line)
	}

	// Passing a handle to the same file must not duplicate lines.
	same, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open same: %v", err)
	}
	defer same.Close()
	_, w2, err := openTrayLog(path, same, maxTrayLogBytes)
	if err != nil {
		t.Fatalf("openTrayLog same file: %v", err)
	}
	const second = "once only\n"
	if _, err := w2.Write([]byte(second)); err != nil {
		t.Fatalf("Write second: %v", err)
	}
	w2.close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := line + second; string(data) != want {
		t.Fatalf("tray.log = %q, want %q", data, want)
	}
}

func TestOpenTrayLogRotatesWhenOversized(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, trayLogName)
	oldContent := strings.Repeat("old-line\n", 16)
	if err := os.WriteFile(path, []byte(oldContent), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, w, err := openTrayLog(path, nil, 64)
	if err != nil {
		t.Fatalf("openTrayLog: %v", err)
	}
	const fresh = "fresh-line\n"
	if _, err := w.Write([]byte(fresh)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	w.close()

	cur, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read current: %v", err)
	}
	if string(cur) != fresh {
		t.Fatalf("current tray.log = %q, want %q", cur, fresh)
	}
	prev, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("read rotated: %v", err)
	}
	if string(prev) != oldContent {
		t.Fatalf("rotated tray.log.1 = %q, want %q", prev, oldContent)
	}
}

func TestTrayLogWriterClosedReturnsErrClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), trayLogName)
	_, w, err := openTrayLog(path, nil, maxTrayLogBytes)
	if err != nil {
		t.Fatalf("openTrayLog: %v", err)
	}
	w.close()
	if _, err := w.Write([]byte("after close\n")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after close err = %v, want os.ErrClosed", err)
	}
}

func TestTrayLogCrashOutputHelper(t *testing.T) {
	dir := os.Getenv("MARGO_TEST_TRAY_CRASH_DIR")
	if dir == "" {
		return
	}
	// Mirror main()'s defer closeTrayLog() to verify that unwinding the main
	// goroutine still writes the panic traceback to tray.log.
	closeTrayLog := initTrayLogIn(dir, nil)
	defer closeTrayLog()
	panic("synthetic tray panic")
}

func TestTrayLogCrashOutputCapturesPanic(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestTrayLogCrashOutputHelper$")
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(kv), "GOTRACEBACK=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "GOTRACEBACK=single", "MARGO_TEST_TRAY_CRASH_DIR="+dir)
	err := cmd.Run()
	if err == nil {
		t.Fatal("helper unexpectedly exited 0")
	}
	data, readErr := os.ReadFile(filepath.Join(dir, trayLogName))
	if readErr != nil {
		t.Fatalf("read crash log: %v", readErr)
	}
	text := string(data)
	if !strings.Contains(text, "panic: synthetic tray panic") || !strings.Contains(text, "TestTrayLogCrashOutputHelper") {
		t.Fatalf("crash log missing panic trace:\n%s", text)
	}
}
