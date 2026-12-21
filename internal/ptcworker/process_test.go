package ptcworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestProcessReexecPeer(t *testing.T) {
	args := os.Args[1:]
	if len(args) != 4 || args[1] != "--" {
		return
	}
	mode, marker := args[2], args[3]
	start, err := readFrame(os.Stdin)
	if err != nil || start.Version != 1 || start.Kind != "run" || start.Request == 0 || start.Call != 0 || string(start.Data) != "{}" {
		os.Exit(2)
	}
	dir, err := os.Getwd()
	if err != nil || os.Getenv("MARGO_PROCESS_SENTINEL") != "" || os.WriteFile(marker, []byte(dir), 0600) != nil {
		os.Exit(3)
	}
	send := func(f frame) {
		if writeFrame(os.Stdout, f) != nil {
			os.Exit(4)
		}
	}
	call := frame{Version: 1, Request: start.Request, Call: 1, Kind: "call", Tool: "probe", Data: json.RawMessage(`{}`)}
	switch mode {
	case "memory":
		b := make([]byte, memoryLimit+32<<20)
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
		os.Stdout.Write(b[:1])
		os.Exit(8)
	case "script_error", "state":
		send(frame{Version: 1, Request: start.Request, Kind: mode, Data: json.RawMessage(`{}`)})
		os.Exit(0)
	case "cooperate":
		send(call)
		f, e := readFrame(os.Stdin)
		if e == nil && f.Kind == "cancel" && f.Request == start.Request && f.Call == 1 {
			os.WriteFile(marker+".cancel", nil, 0600)
		}
		os.Exit(0)
	case "crash":
		os.Exit(5)
	case "half":
		binary.Write(os.Stdout, binary.BigEndian, uint32(20))
		os.Stdout.WriteString(`{"version":`)
		os.Exit(0)
	case "oversized":
		binary.Write(os.Stdout, binary.BigEndian, uint32(maxFrame+1))
		time.Sleep(time.Minute)
	case "hang":
		time.Sleep(time.Minute)
	case "hang-after-done":
		send(frame{Version: 1, Request: start.Request, Kind: "done", Data: json.RawMessage(`{}`)})
		os.Stdout.Close()
		time.Sleep(time.Minute)
	case "foreign":
		call.Request = ^call.Request | 1
	case "version":
		var wire bytes.Buffer
		if writeFrame(&wire, call) != nil {
			os.Exit(4)
		}
		wire.Bytes()[4]++
		os.Stdout.Write(wire.Bytes())
		os.Exit(0)
	}
	send(call)
	if mode == "crash-in-call" {
		for {
			if _, err := os.Stat(marker + ".calling"); err == nil {
				os.Exit(6)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	receive := func(id uint64) {
		result, err := readFrame(os.Stdin)
		if err != nil || result.Kind != "result" || result.Call != id || result.Request != start.Request || string(result.Data) != "{}" {
			os.Exit(7)
		}
	}
	receive(1)
	if mode == "stale" {
		second := call
		second.Call = 2
		send(second)
		receive(2)
	}
	if mode == "duplicate" || mode == "stale" {
		send(call)
	}
	send(frame{Version: 1, Request: start.Request, Kind: "done", Data: json.RawMessage(`{}`)})
	if mode == "late" {
		os.Stdin.Read(make([]byte, 1))
		os.WriteFile(marker+".done", nil, 0600)
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

func TestProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARGO_PROCESS_SENTINEL", "parent-only")
	for _, mode := range []string{"crash", "duplicate", "stale", "foreign", "half", "oversized", "version", "invalid", "hang", "hang-after-done", "cancel", "crash-in-call", "success"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			marker := filepath.Join(t.TempDir(), "cwd")
			var calls, validations atomic.Int32
			stopped := make(chan struct{})
			host := Host{
				Validate: func(_ context.Context, tool string, data json.RawMessage) error {
					validations.Add(1)
					if mode == "invalid" || tool != "probe" || string(data) != "{}" {
						return errors.New("invalid probe")
					}
					return nil
				},
				Call: func(callCtx context.Context, tool string, data json.RawMessage) (json.RawMessage, error) {
					calls.Add(1)
					if tool != "probe" || string(data) != "{}" {
						t.Errorf("unexpected call %s %s", tool, data)
					}
					switch mode {
					case "cancel":
						cancel()
					case "crash-in-call":
						if err := os.WriteFile(marker+".calling", nil, 0600); err != nil {
							t.Error(err)
						}
					default:
						return json.RawMessage(`{}`), nil
					}
					<-callCtx.Done()
					close(stopped)
					return nil, callCtx.Err()
				},
			}
			cmd := []string{exe, "-test.run=^TestProcessReexecPeer$", "--", mode, marker}
			out, err := new(Review).run(ctx, cmd, json.RawMessage(`{}`), host, defaults)
			requireIsolation(t, err)
			if mode == "success" {
				if err != nil || string(out) != "{}" {
					t.Fatalf("got %s, %v", out, err)
				}
			} else if err == nil {
				t.Fatalf("unexpected success %s", out)
			}
			if (errors.Is(err, context.DeadlineExceeded)) != (mode == "hang" || mode == "hang-after-done") {
				t.Errorf("unexpected context state %v, run error %v", ctx.Err(), err)
			}
			var want int32
			switch mode {
			case "success", "duplicate", "cancel", "crash-in-call":
				want = 1
			case "stale":
				want = 2
			case "invalid":
				if validations.Load() == 0 {
					t.Error("validation skipped")
				}
			}
			if calls.Load() != want {
				t.Errorf("got %d calls, want %d", calls.Load(), want)
			}
			if mode == "cancel" || mode == "crash-in-call" {
				select {
				case <-stopped:
				case <-time.After(5 * time.Second):
					t.Error("host call still running")
				}
			}
			dir, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(string(dir)); !os.IsNotExist(err) {
				t.Errorf("worker directory %q after run: %v", dir, err)
			}
		})
	}
}
