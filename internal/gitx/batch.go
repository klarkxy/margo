package gitx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/proc"
)

// DefaultBatchStderrLimit bounds captured stderr from a git cat-file --batch subprocess.
const DefaultBatchStderrLimit = 64 * 1024

var (
	// ErrBatchHeader indicates a malformed git cat-file --batch header line.
	ErrBatchHeader = errors.New("unexpected cat-file header")
	// ErrBatchSize indicates an invalid or negative size in a git cat-file --batch header.
	ErrBatchSize = errors.New("invalid cat-file size")
	// ErrBatchDelimiter indicates a missing or invalid trailing newline after a batch payload.
	ErrBatchDelimiter = errors.New("missing cat-file trailing newline")
)

// BatchStatus classifies a single entry header from git cat-file --batch.
type BatchStatus int

const (
	BatchFound BatchStatus = iota
	BatchMissing
	BatchAmbiguous
)

// BatchEntry describes one object returned by BatchReader.Next.
type BatchEntry struct {
	Status BatchStatus
	Header string
	OID    string
	Type   string
	Size   int64
	Body   *io.LimitedReader
}

// BatchOptions configures OpenBatch subprocess behavior.
type BatchOptions struct {
	// WaitDelay overrides proc.DefaultWaitDelay when positive.
	WaitDelay time.Duration
	// StderrLimit overrides DefaultBatchStderrLimit when positive.
	StderrLimit int
	// Command optionally overrides gitx.Command(ctx, dir, "cat-file", "--batch").
	Command func(ctx context.Context, dir string) (*exec.Cmd, error)
}

type batchStderrBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *batchStderrBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem <= 0 {
			w.truncated = true
			return n, nil
		}
		if len(p) > rem {
			p = p[:rem]
			w.truncated = true
		}
	}
	_, _ = w.buf.Write(p)
	return n, nil
}

func (w *batchStderrBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := strings.TrimSpace(w.buf.String())
	if w.truncated && s != "" {
		return s + "\n[stderr truncated]"
	}
	return s
}

// BatchReader streams framed objects from git cat-file --batch (or an in-memory reader).
type BatchReader struct {
	ctx    context.Context
	mp     *proc.ManagedProcess
	stdout io.ReadCloser
	br     *bufio.Reader
	stderr batchStderrBuffer
	done   func()
	cur    *io.LimitedReader
	closed bool
}

// OpenBatch launches git cat-file --batch for specs in dir and returns a streaming BatchReader.
func OpenBatch(ctx context.Context, dir string, specs []string, opts BatchOptions) (*BatchReader, error) {
	reader, _, err := openBatch(ctx, dir, specs, false, opts)
	return reader, err
}

// OpenBatchInteractive launches git cat-file --batch in dir with a writable stdin pipe,
// allowing callers to stream object specs incrementally and reuse the subprocess across reads.
func OpenBatchInteractive(ctx context.Context, dir string, opts BatchOptions) (*BatchReader, io.WriteCloser, error) {
	return openBatch(ctx, dir, nil, true, opts)
}

func openBatch(ctx context.Context, dir string, specs []string, interactive bool, opts BatchOptions) (*BatchReader, io.WriteCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cmd *exec.Cmd
	var err error
	if opts.Command != nil {
		cmd, err = opts.Command(ctx, dir)
	} else {
		cmd, err = Command(ctx, dir, "cat-file", "--batch")
	}
	if err != nil {
		return nil, nil, err
	}
	if opts.WaitDelay > 0 {
		cmd.WaitDelay = opts.WaitDelay
	} else if cmd.WaitDelay <= 0 {
		cmd.WaitDelay = proc.DefaultWaitDelay
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C")

	var stdin io.WriteCloser
	if interactive {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return nil, nil, err
		}
	} else {
		var stdinBuf strings.Builder
		for _, spec := range specs {
			stdinBuf.WriteString(spec)
			stdinBuf.WriteByte('\n')
		}
		cmd.Stdin = strings.NewReader(stdinBuf.String())
	}

	stderrLimit := opts.StderrLimit
	if stderrLimit <= 0 {
		stderrLimit = DefaultBatchStderrLimit
	}
	reader := &BatchReader{
		ctx:    ctx,
		stderr: batchStderrBuffer{limit: stderrLimit},
	}
	cmd.Stderr = &reader.stderr

	mp, stdout, done, err := perf.StartStdoutPipe(ctx, cmd)
	if err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		return nil, nil, err
	}
	reader.mp = mp
	reader.stdout = stdout
	reader.br = bufio.NewReader(stdout)
	reader.done = done
	return reader, stdin, nil
}

// NewBatchStream wraps an existing io.Reader carrying git cat-file --batch framing.
func NewBatchStream(r io.Reader) *BatchReader {
	return &BatchReader{
		ctx: context.Background(),
		br:  bufio.NewReader(r),
	}
}

// Next advances to the next entry in the batch stream. If the previous entry's
// payload was not finished via FinishEntry, Next drains it and verifies its
// trailing newline delimiter before reading the next header.
func (b *BatchReader) Next() (*BatchEntry, error) {
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			_ = b.Abort()
			return nil, err
		}
	}
	if b.cur != nil {
		if err := b.FinishEntry(); err != nil {
			return nil, err
		}
	}
	line, err := b.br.ReadString('\n')
	if err != nil {
		if b.ctx != nil {
			if ctxErr := b.ctx.Err(); ctxErr != nil {
				_ = b.Abort()
				return nil, ctxErr
			}
		}
		return nil, err
	}
	header := strings.TrimRight(line, "\r\n")
	if strings.HasSuffix(header, " missing") {
		return &BatchEntry{Status: BatchMissing, Header: header}, nil
	}
	if strings.HasSuffix(header, " ambiguous") {
		return &BatchEntry{Status: BatchAmbiguous, Header: header}, nil
	}
	fields := strings.Fields(header)
	if len(fields) != 3 {
		return nil, fmt.Errorf("%w %q", ErrBatchHeader, header)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return nil, fmt.Errorf("%w %q", ErrBatchSize, fields[2])
	}
	b.cur = &io.LimitedReader{R: b.br, N: size}
	return &BatchEntry{
		Status: BatchFound,
		Header: header,
		OID:    fields[0],
		Type:   fields[1],
		Size:   size,
		Body:   b.cur,
	}, nil
}

// FinishEntry drains any unread bytes of the current entry's payload and
// verifies the trailing '\n' delimiter.
func (b *BatchReader) FinishEntry() error {
	if b.cur == nil {
		return nil
	}
	cur := b.cur
	b.cur = nil
	if b.ctx != nil {
		if err := b.ctx.Err(); err != nil {
			_ = b.Abort()
			return err
		}
	}
	if cur.N > 0 {
		if _, err := io.Copy(io.Discard, cur); err != nil {
			if b.ctx != nil {
				if ctxErr := b.ctx.Err(); ctxErr != nil {
					_ = b.Abort()
					return ctxErr
				}
			}
			return err
		}
		if cur.N > 0 {
			if b.ctx != nil {
				if ctxErr := b.ctx.Err(); ctxErr != nil {
					_ = b.Abort()
					return ctxErr
				}
			}
			return io.ErrUnexpectedEOF
		}
	}
	delim, err := b.br.ReadByte()
	if err != nil {
		if b.ctx != nil {
			if ctxErr := b.ctx.Err(); ctxErr != nil {
				_ = b.Abort()
				return ctxErr
			}
		}
		return err
	}
	if delim != '\n' {
		return fmt.Errorf("%w: got %q", ErrBatchDelimiter, delim)
	}
	return nil
}

// Close waits for the subprocess to exit normally, releases stdout, and
// invokes the perf telemetry callback. Close is idempotent.
func (b *BatchReader) Close() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	b.cur = nil
	var err error
	if b.mp != nil {
		err = b.mp.Wait()
	}
	if b.stdout != nil {
		_ = b.stdout.Close()
	}
	if b.done != nil {
		b.done()
	}
	return err
}

// Abort terminates the subprocess, releases stdout, waits cleanly, and
// invokes the perf telemetry callback. Abort is idempotent.
func (b *BatchReader) Abort() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	b.cur = nil
	if b.mp != nil {
		_ = b.mp.Terminate()
	}
	if b.stdout != nil {
		_ = b.stdout.Close()
	}
	var err error
	if b.mp != nil {
		err = b.mp.Wait()
	}
	if b.done != nil {
		b.done()
	}
	return err
}

// Stderr returns the bounded stderr captured from the subprocess.
func (b *BatchReader) Stderr() string {
	if b == nil {
		return ""
	}
	return b.stderr.String()
}
