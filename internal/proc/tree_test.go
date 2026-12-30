package proc

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestProcHelper(t *testing.T) {
	role := os.Getenv("MARGO_TEST_PROC_COMMON_ROLE")
	if role == "" {
		return
	}
	switch role {
	case "echo":
		fmt.Fprint(os.Stdout, "hello-stdout")
		fmt.Fprint(os.Stderr, "hello-stderr")
		os.Exit(0)
	case "fail":
		fmt.Fprint(os.Stdout, "partial-out")
		fmt.Fprint(os.Stderr, "boom-stderr")
		os.Exit(42)
	case "stream-block":
		fmt.Fprintln(os.Stdout, "READY")
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
}

func commonHelperCmd(ctx context.Context, role string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProcHelper$")
	cmd.Env = append(os.Environ(), "MARGO_TEST_PROC_COMMON_ROLE="+role)
	return cmd
}

func TestRunOutputAndCombinedOutput(t *testing.T) {
	ctx := t.Context()

	out, err := Output(ctx, commonHelperCmd(ctx, "echo"))
	if err != nil {
		t.Fatalf("Output(echo): %v", err)
	}
	if string(out) != "hello-stdout" {
		t.Fatalf("Output(echo) = %q, want %q", string(out), "hello-stdout")
	}

	combined, err := CombinedOutput(ctx, commonHelperCmd(ctx, "echo"))
	if err != nil {
		t.Fatalf("CombinedOutput(echo): %v", err)
	}
	if !strings.Contains(string(combined), "hello-stdout") || !strings.Contains(string(combined), "hello-stderr") {
		t.Fatalf("CombinedOutput(echo) = %q, missing stdout or stderr", string(combined))
	}

	failCmd := commonHelperCmd(ctx, "fail")
	failOut, err := Output(ctx, failCmd)
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("Output(fail) err = %v, want *exec.ExitError", err)
	}
	if ee.ExitCode() != 42 {
		t.Fatalf("ExitCode = %d, want 42", ee.ExitCode())
	}
	if string(ee.Stderr) != "boom-stderr" {
		t.Fatalf("ExitError.Stderr = %q, want %q", string(ee.Stderr), "boom-stderr")
	}
	if string(failOut) != "partial-out" {
		t.Fatalf("Output(fail) stdout = %q, want %q", string(failOut), "partial-out")
	}
	if failCmd.ProcessState == nil || failCmd.ProcessState.ExitCode() != 42 {
		t.Fatalf("cmd.ProcessState = %v, want exit code 42", failCmd.ProcessState)
	}
}

func TestValidationErrors(t *testing.T) {
	ctx := t.Context()
	if _, err := Start(ctx, nil); err == nil {
		t.Fatal("Start(nil) expected error")
	}
	if _, _, err := StartStdoutPipe(ctx, nil); err == nil {
		t.Fatal("StartStdoutPipe(nil) expected error")
	}
	if _, err := Output(ctx, nil); err == nil {
		t.Fatal("Output(nil) expected error")
	}
	if _, err := CombinedOutput(ctx, nil); err == nil {
		t.Fatal("CombinedOutput(nil) expected error")
	}

	cmd := commonHelperCmd(ctx, "echo")
	cmd.Stdout = &bytes.Buffer{}
	if _, err := Output(ctx, cmd); err == nil {
		t.Fatal("Output with preset Stdout expected error")
	}
	if _, _, err := StartStdoutPipe(ctx, cmd); err == nil {
		t.Fatal("StartStdoutPipe with preset Stdout expected error")
	}
	if _, err := CombinedOutput(ctx, cmd); err == nil {
		t.Fatal("CombinedOutput with preset Stdout expected error")
	}

	cmd2 := commonHelperCmd(ctx, "echo")
	cmd2.Stderr = &bytes.Buffer{}
	if _, err := CombinedOutput(ctx, cmd2); err == nil {
		t.Fatal("CombinedOutput with preset Stderr expected error")
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := Run(canceled, commonHelperCmd(canceled, "echo")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run with canceled ctx = %v, want context.Canceled", err)
	}
}

func TestRunCancelsPlainExecCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Created with plain exec.Command (no embedded context); proc.Run must still
	// terminate the subprocess when ctx cancels on all platforms.
	cmd := exec.Command(os.Args[0], "-test.run=^TestProcHelper$")
	cmd.Env = append(os.Environ(), "MARGO_TEST_PROC_COMMON_ROLE=stream-block")
	var out bytes.Buffer
	cmd.Stdout = &out

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, cmd)
	}()

	time.Sleep(150 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("Run took %v after cancel", elapsed)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run err = %v, want context.Canceled", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Run with plain exec.Command hung after ctx cancel")
	}
}

func TestStartStdoutPipeCancellationUnblocksRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mp, stdout, err := StartStdoutPipe(ctx, commonHelperCmd(ctx, "stream-block"))
	if err != nil {
		t.Fatalf("StartStdoutPipe: %v", err)
	}
	br := bufio.NewReader(stdout)
	line, err := br.ReadString('\n')
	if err != nil {
		_ = mp.Terminate()
		_ = mp.Wait()
		t.Fatalf("ReadString(READY): %v", err)
	}
	if strings.TrimSpace(line) != "READY" {
		_ = mp.Terminate()
		_ = mp.Wait()
		t.Fatalf("got %q, want READY", line)
	}

	readErrCh := make(chan error, 1)
	go func() {
		_, rerr := br.ReadString('\n')
		readErrCh <- rerr
	}()

	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	cancel()

	select {
	case rerr := <-readErrCh:
		if rerr == nil {
			t.Fatal("expected read error after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("synchronous ReadString remained blocked after context cancellation")
	}

	waitErr := mp.Wait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Wait took %v after cancellation", elapsed)
	}
	if !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("Wait err = %v, want context.Canceled", waitErr)
	}
	if err := mp.Wait(); err == nil {
		t.Fatal("second Wait call expected error")
	}
}

func TestPrefixSuffixSaverAndSameWriter(t *testing.T) {
	var s prefixSuffixSaver
	s.N = 4
	_, _ = s.Write([]byte("abcdefghij"))
	got := string(s.Bytes())
	if !strings.HasPrefix(got, "abcd") || !strings.HasSuffix(got, "ghij") || !strings.Contains(got, "omitting") {
		t.Fatalf("prefixSuffixSaver = %q", got)
	}

	var b1, b2 bytes.Buffer
	if !sameWriter(&b1, &b1) {
		t.Fatal("sameWriter(&b1, &b1) = false, want true")
	}
	if sameWriter(&b1, &b2) {
		t.Fatal("sameWriter(&b1, &b2) = true, want false")
	}
	if sameWriter(nil, &b1) || sameWriter(&b1, nil) {
		t.Fatal("sameWriter with nil should be false")
	}
	// Non-comparable concrete writer type must not panic.
	type fnWriter struct{ fn func([]byte) (int, error) }
	w1 := funcWriter(func(p []byte) (int, error) { return len(p), nil })
	w2 := funcWriter(func(p []byte) (int, error) { return len(p), nil })
	_ = sameWriter(w1, w2)
	var _ io.Writer = w1
	_ = fnWriter{}
}

type funcWriter func([]byte) (int, error)

func (f funcWriter) Write(p []byte) (int, error) { return f(p) }
