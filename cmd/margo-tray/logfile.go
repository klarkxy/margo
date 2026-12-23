package main

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

const (
	trayLogName     = "tray.log"
	maxTrayLogBytes = 2 << 20
)

type trayLogWriter struct {
	mu       sync.Mutex
	file     *os.File
	fallback io.Writer
}

func (w *trayLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var n int
	var err error
	hasFile := w.file != nil
	if hasFile {
		n, err = w.file.Write(p)
	}
	if w.fallback != nil {
		fn, ferr := w.fallback.Write(p)
		if !hasFile {
			return fn, ferr
		}
		// On Windows GUI builds (-H=windowsgui), os.Stderr can be an invalid
		// handle. Never let fallback errors hide a successful file write.
		if err != nil && ferr == nil {
			return fn, nil
		}
	}
	if !hasFile && w.fallback == nil {
		return 0, os.ErrClosed
	}
	return n, err
}

func (w *trayLogWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

func sameOutputFile(w io.Writer, f *os.File) bool {
	other, ok := w.(*os.File)
	if !ok || other == nil || f == nil {
		return false
	}
	a, err := other.Stat()
	if err != nil {
		return false
	}
	b, err := f.Stat()
	if err != nil {
		return false
	}
	return os.SameFile(a, b)
}

func openTrayLog(path string, fallback io.Writer, maxBytes int64) (*os.File, *trayLogWriter, error) {
	f, w, _, err := openTrayLogWithWarning(path, fallback, maxBytes)
	return f, w, err
}

func openTrayLogWithWarning(path string, fallback io.Writer, maxBytes int64) (*os.File, *trayLogWriter, string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, nil, "", err
	}
	var rotateWarning string
	if maxBytes > 0 {
		if info, err := os.Stat(path); err == nil && info.Size() >= maxBytes {
			// Best-effort startup rotation; if the rename fails (e.g. shared
			// read handle on Windows), proceed to open the existing path.
			if err := state.RenameFile(path, path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
				rotateWarning = "rotating " + path + " failed (" + err.Error() + "); keeping existing file"
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, "", err
	}
	if sameOutputFile(fallback, f) {
		fallback = nil
	}
	return f, &trayLogWriter{file: f, fallback: fallback}, rotateWarning, nil
}

func initTrayLog() func() {
	stateDir, err := store.StateDir()
	if err != nil {
		return func() {}
	}
	return initTrayLogIn(stateDir, os.Stderr)
}

func initTrayLogIn(stateDir string, fallback io.Writer) func() {
	path := filepath.Join(stateDir, trayLogName)
	f, w, rotateWarning, err := openTrayLogWithWarning(path, fallback, maxTrayLogBytes)
	if err != nil {
		log.Printf("tray log unavailable (%s): %v", path, err)
		return func() {}
	}
	log.SetOutput(w)
	if rotateWarning != "" {
		log.Printf("warning: %s", rotateWarning)
	}
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		log.Printf("tray crash output unavailable (%s): %v", path, err)
	}
	log.Printf("margo-tray started (pid %d)", os.Getpid())
	// Do not call debug.SetCrashOutput(nil, ...) here: main registers this
	// cleanup with defer, which runs during panic unwinding before the runtime
	// writes the crash traceback. SetCrashOutput duplicates f, so closing w
	// still preserves crash capture on main-goroutine panics.
	return w.close
}
