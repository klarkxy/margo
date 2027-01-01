package proc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"
)

// DefaultWaitDelay bounds how long a finished or canceled command can wait on
// lingering I/O pipes before pipes are forcefully closed.
const DefaultWaitDelay = 2 * time.Second

// Run runs cmd under platform process-tree containment and waits for completion.
func Run(ctx context.Context, cmd *exec.Cmd) error {
	mp, err := Start(ctx, cmd)
	if err != nil {
		return err
	}
	return mp.Wait()
}

// Output runs cmd under platform process-tree containment and returns its
// standard output, matching os/exec.Cmd.Output semantics.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("exec: nil command")
	}
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	captureErr := cmd.Stderr == nil
	var stderr prefixSuffixSaver
	if captureErr {
		stderr.N = 32 << 10
		cmd.Stderr = &stderr
	}

	err := Run(ctx, cmd)
	if err != nil && captureErr {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ee.Stderr = stderr.Bytes()
		}
	}
	return stdout.Bytes(), err
}

// CombinedOutput runs cmd under platform process-tree containment and returns
// its combined standard output and standard error.
func CombinedOutput(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, errors.New("exec: nil command")
	}
	if cmd.Stdout != nil {
		return nil, errors.New("exec: Stdout already set")
	}
	if cmd.Stderr != nil {
		return nil, errors.New("exec: Stderr already set")
	}
	var b bytes.Buffer
	cmd.Stdout = &b
	cmd.Stderr = &b
	err := Run(ctx, cmd)
	return b.Bytes(), err
}

func effectiveWaitDelay(cmd *exec.Cmd) time.Duration {
	if cmd != nil && cmd.WaitDelay > 0 {
		return cmd.WaitDelay
	}
	return DefaultWaitDelay
}

func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	defer func() { _ = recover() }()
	return a == b
}

// onceReadCloser makes concurrent or repeated Close calls idempotent.
type onceReadCloser struct {
	rc       io.ReadCloser
	once     sync.Once
	closeErr error
}

func newOnceReadCloser(rc io.ReadCloser) *onceReadCloser {
	return &onceReadCloser{rc: rc}
}

func (o *onceReadCloser) Read(p []byte) (int, error) {
	return o.rc.Read(p)
}

func (o *onceReadCloser) Close() error {
	o.once.Do(func() {
		o.closeErr = o.rc.Close()
	})
	return o.closeErr
}

// prefixSuffixSaver keeps up to N leading and N trailing bytes of stderr,
// matching os/exec.Cmd.Output's ExitError.Stderr behavior.
type prefixSuffixSaver struct {
	N         int
	prefix    []byte
	suffix    []byte
	suffixOff int
	skipped   int64
}

func (w *prefixSuffixSaver) Write(p []byte) (int, error) {
	origLen := len(p)
	p = w.fill(&w.prefix, p)
	if overage := len(p) - w.N; overage > 0 {
		p = p[overage:]
		w.skipped += int64(overage)
	}
	p = w.fill(&w.suffix, p)
	for len(p) > 0 {
		n := copy(w.suffix[w.suffixOff:], p)
		p = p[n:]
		w.skipped += int64(n)
		w.suffixOff += n
		if w.suffixOff == len(w.suffix) {
			w.suffixOff = 0
		}
	}
	return origLen, nil
}

func (w *prefixSuffixSaver) fill(dst *[]byte, p []byte) []byte {
	remain := w.N - len(*dst)
	if remain <= 0 {
		return p
	}
	n := min(len(p), remain)
	*dst = append(*dst, p[:n]...)
	return p[n:]
}

func (w *prefixSuffixSaver) Bytes() []byte {
	if w.suffix == nil {
		return w.prefix
	}
	if w.skipped == 0 {
		out := make([]byte, 0, len(w.prefix)+len(w.suffix))
		out = append(out, w.prefix...)
		out = append(out, w.suffix...)
		return out
	}
	const omit = "\n... omitting bytes ...\n"
	out := make([]byte, 0, len(w.prefix)+len(omit)+len(w.suffix))
	out = append(out, w.prefix...)
	out = append(out, omit...)
	out = append(out, w.suffix[w.suffixOff:]...)
	out = append(out, w.suffix[:w.suffixOff]...)
	return out
}
