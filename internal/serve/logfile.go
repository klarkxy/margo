package serve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/state"
)

// maxServeLogBytes caps <state>/serve.log. One rotation keeps serve.log.1.
const maxServeLogBytes = 10 << 20

// serveLog mirrors every log line into <state>/serve.log.
//
// api.StartService already redirects the child's stderr to that file, so a
// second handle would write each line twice; when logw already is that file
// the writer is returned unchanged. A service started by hand from a terminal
// only has the terminal, which is why the file has to be opened here.
type serveLog struct {
	mu      sync.Mutex
	primary io.Writer
	path    string
	file    *logFile
}

// openServeLog returns a writer that writes to logw and to path, plus a
// function that releases the file. It never fails the service: a log file that
// cannot be opened or written is reported once on logw and then dropped.
func openServeLog(logw io.Writer, path string, max int64) (io.Writer, func()) {
	if writesTo(logw, path) {
		return logw, func() {}
	}
	file, err := openLogFile(path, max)
	if err != nil {
		fmt.Fprintf(logw, "warning: cannot open %s (%v); logging to the current destination only\n", path, err)
		return logw, func() {}
	}
	sink := &serveLog{primary: logw, path: path, file: file}
	return sink, sink.close
}

func (l *serveLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.primary.Write(p)
	if l.file != nil {
		if _, fileErr := l.file.Write(p); fileErr != nil {
			l.file.close()
			l.file = nil
			fmt.Fprintf(l.primary, "warning: writing %s failed (%v); logging to the current destination only\n", l.path, fileErr)
		} else if warning := l.file.takeWarning(); warning != "" {
			fmt.Fprintf(l.primary, "warning: %s\n", warning)
		}
	}
	return n, err
}

func (l *serveLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.file.close()
		l.file = nil
	}
}

// logFile is an append-only log file that rotates when it grows past max.
// Every rotation replaces serve.log.1, so a long-running service rotates as
// often as it needs. Its mutex serializes the size bookkeeping and the close,
// rename and reopen sequence against concurrent writers.
type logFile struct {
	mu      sync.Mutex
	path    string
	max     int64
	f       *os.File
	size    int64
	retryAt int64
	warning string
}

func openLogFile(path string, max int64) (*logFile, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	l := &logFile{path: path, max: max, f: f}
	if info, err := f.Stat(); err == nil {
		l.size = info.Size()
	}
	return l, nil
}

func (l *logFile) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	if l.size+int64(len(p)) > l.limitLocked() {
		if err := l.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// limitLocked is the size that triggers the next rotation. After a rotation
// that had to keep the current file it waits for another max bytes, so a
// blocked rename is retried without stalling every write.
func (l *logFile) limitLocked() int64 {
	if l.retryAt > 0 {
		return l.retryAt
	}
	return l.max
}

// rotateLocked moves the current log to serve.log.1 and starts a fresh file.
// The previous rotation is replaced, so at most one rotation is kept. Closing
// the handle first lets Windows rename the file and lets a later rotation
// replace serve.log.1 again. A rotation that fails, for example because a
// viewer holds a file open, reopens the current log in append mode and keeps
// recording; the failure is reported once through takeWarning.
func (l *logFile) rotateLocked() error {
	// Close releases the handle either way, so the file can be renamed.
	closeErr := l.f.Close()
	l.f = nil
	if closeErr == nil {
		err := state.RenameFile(l.path, l.path+".1")
		if err == nil || errors.Is(err, os.ErrNotExist) {
			f, openErr := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if openErr != nil {
				return fmt.Errorf("reopen %s after rotation: %w", l.path, openErr)
			}
			l.f, l.size, l.retryAt = f, 0, 0
			return nil
		}
		l.warning = fmt.Sprintf("rotating %s failed (%v); keeping the current file", l.path, err)
	} else {
		l.warning = fmt.Sprintf("closing %s failed (%v); keeping the current file", l.path, closeErr)
	}
	f, reopenErr := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if reopenErr != nil {
		return fmt.Errorf("reopen %s: %w", l.path, reopenErr)
	}
	l.f = f
	if info, statErr := f.Stat(); statErr == nil {
		l.size = info.Size()
	}
	l.retryAt = l.size + l.max
	return nil
}

// takeWarning returns and clears the pending rotation warning.
func (l *logFile) takeWarning() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	warning := l.warning
	l.warning = ""
	return warning
}

func (l *logFile) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

// writesTo reports whether w already writes to path.
func writesTo(w io.Writer, path string) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	have, err := f.Stat()
	if err != nil {
		return false
	}
	want, err := os.Stat(path)
	if err != nil {
		return false
	}
	return os.SameFile(have, want)
}

// serveLogPath is <state>/serve.log for an already resolved state directory.
func serveLogPath(stateDir string) string {
	return filepath.Join(stateDir, api.ServeLogName)
}
