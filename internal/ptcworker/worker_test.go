package ptcworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

func TestWorkerRejectsInvalidReplies(t *testing.T) {
	for _, tc := range []struct {
		kind          string
		request, call uint64
		data          string
		want          error
	}{
		{"result", 2, 1, "{}", errProtocol}, {"result", 1, 2, "{}", errProtocol}, {"done", 1, 0, "{}", errProtocol}, {"cancel", 1, 1, "", context.Canceled},
	} {
		var in, out bytes.Buffer
		for _, f := range []frame{{Version: 1, Request: 1, Kind: "run", Data: json.RawMessage(`{}`)}, {Version: 1, Request: tc.request, Call: tc.call, Kind: tc.kind, Data: json.RawMessage(tc.data)}} {
			if err := writeFrame(&in, f); err != nil {
				t.Fatal(err)
			}
		}
		if err := serve(&in, &out); !errors.Is(err, tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestDuplicateResult(t *testing.T) {
	var in, out bytes.Buffer
	for _, kind := range []string{"run", "result", "result"} {
		f := frame{Version: 1, Request: 1, Kind: kind, Data: json.RawMessage(`{}`)}
		if kind == "result" {
			f.Call = 1
		}
		if err := writeFrame(&in, f); err != nil {
			t.Fatal(err)
		}
	}
	if err := serve(&in, &out); !errors.Is(err, errProtocol) {
		t.Fatal(err)
	}
}

func TestStartFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := new(Review).run(ctx, []string{filepath.Join(t.TempDir(), "missing")}, json.RawMessage(`{}`), probeHost(), defaults); !errors.Is(err, os.ErrNotExist) && !errors.Is(err, exec.ErrNotFound) {
		t.Fatal(err)
	}
}

func probeHost() Host {
	return Host{Validate: func(_ context.Context, name string, data json.RawMessage) error {
		if name != "probe" || string(data) != `{"input":1}` {
			return errProtocol
		}
		return nil
	}, Call: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"output":2}`), nil
	}}
}

// Set MARGO_PTC_BINARY to the freshly built cmd/margo on the target OS.
func TestReleaseWorker(t *testing.T) {
	path := os.Getenv("MARGO_PTC_BINARY")
	if path == "" {
		t.Skip("requires built margo")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, Entry)
	cmd.Env = []string{}
	cmd.Dir = t.TempDir()
	if runtime.GOOS == "linux" {
		sentinel, err := os.CreateTemp(t.TempDir(), "unrelated")
		if err != nil {
			t.Fatal(err)
		}
		defer sentinel.Close()
		cmd.ExtraFiles = []*os.File{sentinel}
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	input := json.RawMessage(`{"input":1}`)
	if err := writeFrame(in, frame{Version: 1, Request: 1, Kind: "run", Data: input}); err != nil {
		t.Error(err)
	}
	if f, err := readFrame(out); err != nil || f.Kind != "call" {
		t.Errorf("probe: %+v %v", f, err)
	}
	if runtime.GOOS == "linux" {
		target, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "fd", "3"))
		if err == nil && target == cmd.ExtraFiles[0].Name() {
			t.Error("worker retained unrelated descriptor")
		} else if err != nil && !os.IsNotExist(err) {
			t.Error(err)
		}
	}
	in.Close()
	if err := cmd.Wait(); err == nil || ctx.Err() != nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("parent close: %v %v", err, ctx.Err())
	}
	data, err := new(Review).run(ctx, []string{path, Entry}, input, probeHost(), defaults)
	requireIsolation(t, err)
	if err != nil || string(data) != `{"output":2}` {
		t.Fatalf("round trip: %s %v", data, err)
	}
}
