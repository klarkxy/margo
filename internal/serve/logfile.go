package serve

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/klarkxy/margo/internal/api"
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

// logFile is an append-only log file that rotates once when it grows past max.
type logFile struct {
	path string
	max  int64
	f    *os.File
	size int64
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
	if l.size+int64(len(p)) > l.max {
		if err := l.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// rotate moves the current log to serve.log.1 and starts a fresh file. The
// previous rotation is replaced, so at most one rotation is kept.
func (l *logFile) rotate() error {
	if err := l.f.Close(); err != nil {
		return err
	}
	if err := os.Rename(l.path, l.path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.f = f
	l.size = 0
	return nil
}

func (l *logFile) close() {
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
