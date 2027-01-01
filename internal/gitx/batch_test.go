package gitx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

func TestBatchStreamParsing(t *testing.T) {
	t.Run("normal blobs and CRLF headers", func(t *testing.T) {
		var buf bytes.Buffer
		buf.WriteString("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 5\r\nhello\n")
		buf.WriteString("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb blob 0\n\n")
		buf.WriteString("HEAD:missing.txt missing\r\n")
		buf.WriteString("deadbeef ambiguous\n")
		buf.WriteString("cccccccccccccccccccccccccccccccccccccccc blob 6\nworld!\n")

		br := NewBatchStream(&buf)
		defer br.Close()

		e1, err := br.Next()
		if err != nil {
			t.Fatalf("Next(1): %v", err)
		}
		if e1.Status != BatchFound || e1.OID != strings.Repeat("a", 40) || e1.Type != "blob" || e1.Size != 5 {
			t.Fatalf("entry 1 = %+v", e1)
		}
		b1, err := io.ReadAll(e1.Body)
		if err != nil || string(b1) != "hello" {
			t.Fatalf("body 1 = %q, err=%v", b1, err)
		}
		if err := br.FinishEntry(); err != nil {
			t.Fatalf("FinishEntry(1): %v", err)
		}

		// Empty blob, rely on auto-finish in Next(3)
		e2, err := br.Next()
		if err != nil {
			t.Fatalf("Next(2): %v", err)
		}
		if e2.Status != BatchFound || e2.Size != 0 {
			t.Fatalf("entry 2 = %+v", e2)
		}

		e3, err := br.Next()
		if err != nil {
			t.Fatalf("Next(3): %v", err)
		}
		if e3.Status != BatchMissing || e3.Body != nil || e3.Header != "HEAD:missing.txt missing" {
			t.Fatalf("entry 3 = %+v", e3)
		}

		e4, err := br.Next()
		if err != nil {
			t.Fatalf("Next(4): %v", err)
		}
		if e4.Status != BatchAmbiguous || e4.Body != nil || e4.Header != "deadbeef ambiguous" {
			t.Fatalf("entry 4 = %+v", e4)
		}

		// Partial read followed by automatic drain on EOF check
		e5, err := br.Next()
		if err != nil {
			t.Fatalf("Next(5): %v", err)
		}
		prefix := make([]byte, 2)
		if _, err := io.ReadFull(e5.Body, prefix); err != nil || string(prefix) != "wo" {
			t.Fatalf("prefix = %q, err=%v", prefix, err)
		}
		if _, err := br.Next(); !errors.Is(err, io.EOF) {
			t.Fatalf("Next(6) = %v, want io.EOF", err)
		}
	})

	t.Run("malformed header", func(t *testing.T) {
		br := NewBatchStream(strings.NewReader("bad-header\n"))
		_, err := br.Next()
		if !errors.Is(err, ErrBatchHeader) {
			t.Fatalf("Next() err = %v, want ErrBatchHeader", err)
		}
	})

	t.Run("invalid size", func(t *testing.T) {
		br := NewBatchStream(strings.NewReader("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob -5\n"))
		_, err := br.Next()
		if !errors.Is(err, ErrBatchSize) {
			t.Fatalf("Next() err = %v, want ErrBatchSize", err)
		}
	})

	t.Run("truncated payload", func(t *testing.T) {
		br := NewBatchStream(strings.NewReader("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 10\nshort"))
		entry, err := br.Next()
		if err != nil {
			t.Fatalf("Next(): %v", err)
		}
		buf := make([]byte, 2)
		if _, err := io.ReadFull(entry.Body, buf); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if err := br.FinishEntry(); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("FinishEntry() err = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("invalid trailing delimiter", func(t *testing.T) {
		br := NewBatchStream(strings.NewReader("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa blob 5\nhelloX"))
		entry, err := br.Next()
		if err != nil {
			t.Fatalf("Next(): %v", err)
		}
		if _, err := io.ReadAll(entry.Body); err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if err := br.FinishEntry(); !errors.Is(err, ErrBatchDelimiter) {
			t.Fatalf("FinishEntry() err = %v, want ErrBatchDelimiter", err)
		}
	})
}

func TestBatchStderrBuffer(t *testing.T) {
	b := batchStderrBuffer{limit: 16}
	if n, err := b.Write([]byte("0123456789")); err != nil || n != 10 {
		t.Fatalf("first write: n=%d err=%v", n, err)
	}
	if n, err := b.Write([]byte("abcdefghij")); err != nil || n != 10 {
		t.Fatalf("second write: n=%d err=%v", n, err)
	}
	if n, err := b.Write([]byte("extra")); err != nil || n != 5 {
		t.Fatalf("third write: n=%d err=%v", n, err)
	}
	want := "0123456789abcdef\n[stderr truncated]"
	if got := b.String(); got != want {
		t.Fatalf("Stderr() = %q, want %q", got, want)
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)

	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=tester",
			"GIT_AUTHOR_EMAIL=tester@example.com",
			"GIT_COMMITTER_NAME=tester",
			"GIT_COMMITTER_EMAIL=tester@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), bytes.Repeat([]byte("line\n"), 2000), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "initial")
	return dir
}

func TestOpenBatchLifecycle(t *testing.T) {
	dir := initTestRepo(t)

	t.Run("reads blobs and records perf telemetry", func(t *testing.T) {
		job := &perf.Job{}
		ctx := perf.WithJob(t.Context(), job)

		batch, err := OpenBatch(ctx, dir, []string{"HEAD:a.txt", "HEAD:missing.txt", "HEAD:big.txt"}, BatchOptions{
			WaitDelay:   2 * time.Second,
			StderrLimit: 1024,
		})
		if err != nil {
			t.Fatalf("OpenBatch: %v", err)
		}
		defer func() { _ = batch.Abort() }()

		e1, err := batch.Next()
		if err != nil {
			t.Fatalf("Next(a.txt): %v", err)
		}
		if e1.Status != BatchFound || e1.Type != "blob" {
			t.Fatalf("e1 = %+v", e1)
		}
		data, err := io.ReadAll(e1.Body)
		if err != nil || string(data) != "hello world\n" {
			t.Fatalf("a.txt body = %q, err=%v", data, err)
		}

		// Rely on Next() to auto-finish e1.
		e2, err := batch.Next()
		if err != nil {
			t.Fatalf("Next(missing.txt): %v", err)
		}
		if e2.Status != BatchMissing {
			t.Fatalf("e2.Status = %v, want BatchMissing", e2.Status)
		}

		// Partial read of big.txt, then FinishEntry drains the rest.
		e3, err := batch.Next()
		if err != nil {
			t.Fatalf("Next(big.txt): %v", err)
		}
		head := make([]byte, 5)
		if _, err := io.ReadFull(e3.Body, head); err != nil || string(head) != "line\n" {
			t.Fatalf("big.txt head = %q, err=%v", head, err)
		}
		if err := batch.FinishEntry(); err != nil {
			t.Fatalf("FinishEntry(big.txt): %v", err)
		}

		if err := batch.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		// Idempotent second Close and Abort after Close.
		if err := batch.Close(); err != nil {
			t.Fatalf("second Close(): %v", err)
		}
		if err := batch.Abort(); err != nil {
			t.Fatalf("Abort() after Close(): %v", err)
		}
		if got := job.Summary().Subprocs; got != 1 {
			t.Fatalf("perf Subprocs = %d, want 1", got)
		}
	})

	t.Run("early abort is idempotent", func(t *testing.T) {
		batch, err := OpenBatch(t.Context(), dir, []string{"HEAD:big.txt", "HEAD:a.txt"}, BatchOptions{})
		if err != nil {
			t.Fatalf("OpenBatch: %v", err)
		}
		e, err := batch.Next()
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		buf := make([]byte, 4)
		if _, err := io.ReadFull(e.Body, buf); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		_ = batch.Abort()
		if err := batch.Abort(); err != nil {
			t.Fatalf("second Abort: %v", err)
		}
		if err := batch.Close(); err != nil {
			t.Fatalf("Close after Abort: %v", err)
		}
	})

	t.Run("context cancellation aborts cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		specs := make([]string, 32)
		for i := range specs {
			specs[i] = "HEAD:big.txt"
		}
		batch, err := OpenBatch(ctx, dir, specs, BatchOptions{})
		if err != nil {
			t.Fatalf("OpenBatch: %v", err)
		}
		defer func() { _ = batch.Abort() }()

		e, err := batch.Next()
		if err != nil {
			t.Fatalf("Next(0): %v", err)
		}
		if _, err := e.Body.Read(make([]byte, 8)); err != nil {
			t.Fatalf("Read: %v", err)
		}
		cancel()

		if err := batch.FinishEntry(); !errors.Is(err, context.Canceled) {
			t.Fatalf("FinishEntry after cancel = %v, want context.Canceled", err)
		}
	})

	t.Run("non-repo stderr is captured and bounded", func(t *testing.T) {
		nonRepo := t.TempDir()
		batch, err := OpenBatch(t.Context(), nonRepo, []string{"HEAD:a.txt"}, BatchOptions{StderrLimit: 24})
		if err != nil {
			t.Fatalf("OpenBatch: %v", err)
		}
		defer func() { _ = batch.Abort() }()
		_, _ = batch.Next()
		_ = batch.Close()
		stderr := batch.Stderr()
		if stderr == "" {
			t.Fatalf("expected non-empty stderr from non-git directory")
		}
		if !strings.Contains(stderr, "[stderr truncated]") {
			t.Fatalf("expected truncated stderr with 24-byte limit, got %q", stderr)
		}
	})

	t.Run("interactive stdin pipe", func(t *testing.T) {
		batch, stdin, err := OpenBatchInteractive(t.Context(), dir, BatchOptions{})
		if err != nil {
			t.Fatalf("OpenBatchInteractive: %v", err)
		}
		defer func() { _ = batch.Abort() }()

		for _, tc := range []struct {
			spec string
			want string
		}{
			{spec: "HEAD:a.txt", want: "hello world\n"},
			{spec: "HEAD:a.txt", want: "hello world\n"},
		} {
			if _, err := io.WriteString(stdin, tc.spec+"\n"); err != nil {
				t.Fatalf("write spec %s: %v", tc.spec, err)
			}
			e, err := batch.Next()
			if err != nil {
				t.Fatalf("Next(%s): %v", tc.spec, err)
			}
			if e.Status != BatchFound || e.Type != "blob" {
				t.Fatalf("entry(%s) = %+v, want found blob", tc.spec, e)
			}
			got, err := io.ReadAll(e.Body)
			if err != nil {
				t.Fatalf("ReadAll(%s): %v", tc.spec, err)
			}
			if string(got) != tc.want {
				t.Fatalf("body(%s) = %q, want %q", tc.spec, string(got), tc.want)
			}
			if err := batch.FinishEntry(); err != nil {
				t.Fatalf("FinishEntry(%s): %v", tc.spec, err)
			}
		}
		if err := stdin.Close(); err != nil {
			t.Fatalf("stdin.Close: %v", err)
		}
		if err := batch.Close(); err != nil {
			t.Fatalf("batch.Close: %v", err)
		}
	})
}
