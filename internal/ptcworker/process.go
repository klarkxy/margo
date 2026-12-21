package ptcworker

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/klarkxy/margo/internal/proc"
)

const Entry = "__ptc-worker"

const shutdownGrace = 100 * time.Millisecond

// Host owns the allowlist and schema validation. Both callbacks must honor
// cancellation. Run may return before an unresponsive callback exits.
type Host struct {
	Validate func(context.Context, string, json.RawMessage) error
	Call     func(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

// Run starts one disposable worker. The caller supplies the service lifetime
// and execution deadline. The current worker only supports a protocol probe.
func Run(ctx context.Context, input json.RawMessage, host Host) (json.RawMessage, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return run(ctx, []string{exe, Entry}, input, host)
}

func run(ctx context.Context, command []string, input json.RawMessage, host Host) (out json.RawMessage, err error) {
	if _, ok := ctx.Deadline(); !ok || host.Validate == nil || host.Call == nil {
		return nil, errors.New("PTC worker requires a deadline and validated host")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "margo-ptc-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = dir
	cmd.Env = []string{}
	proc.HideWindow(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	// A full pipe can block even a cancel frame. Bound the grace period and
	// keep the watchdog armed through Wait (the child can close stdout early).
	exited := make(chan struct{})
	watchDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(watchDone)
		timer := time.NewTimer(shutdownGrace)
		defer timer.Stop()
		select {
		case <-exited:
		case <-timer.C:
			cmd.Process.Kill()
		}
	})
	defer func() {
		close(exited)
		if !stop() {
			<-watchDone
		}
	}()
	var id [8]byte
	rand.Read(id[:])
	request := frame{Version: version, Request: binary.BigEndian.Uint64(id[:]) | 1, Kind: "run", Data: input}
	out, err = exchange(ctx, in, stdout, request, host)
	in.Close()
	if err != nil {
		cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return out, nil
}

type message struct {
	f   frame
	err error
}

func receive(ctx context.Context, r io.Reader) <-chan message {
	ch := make(chan message)
	go func() {
		for {
			f, err := readFrame(r)
			select {
			case ch <- message{f, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func (h Host) invoke(ctx context.Context, f frame) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := h.Validate(ctx, f.Tool, f.Data); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.Call(ctx, f.Tool, f.Data)
}

func exchange(parent context.Context, w io.WriteCloser, r io.Reader, request frame, host Host) (json.RawMessage, error) {
	ctx, cancel := context.WithCancel(parent)
	var pending chan message
	defer func() {
		cancel()
		if pending != nil {
			// A stuck callback cannot hold the process or directory indefinitely.
			select {
			case <-pending:
			case <-time.After(shutdownGrace):
			}
		}
	}()
	if err := writeFrame(w, request); err != nil {
		return nil, err
	}
	incoming := receive(ctx, r)
	var last, active uint64
	var done json.RawMessage
	for {
		select {
		case <-ctx.Done():
			writeFrame(w, frame{Version: version, Request: request.Request, Kind: "cancel", Call: active})
			return nil, ctx.Err()
		case reply := <-pending:
			pending = nil
			if reply.err != nil {
				return nil, reply.err
			}
			if err := writeFrame(w, reply.f); err != nil {
				return nil, err
			}
			active = 0
		case m := <-incoming:
			if m.err == io.EOF && done != nil {
				return done, nil
			}
			if m.err != nil {
				return nil, m.err
			}
			f := m.f
			if done != nil || f.Request != request.Request || active != 0 {
				return nil, errProtocol
			}
			switch f.Kind {
			case "done":
				// Acknowledge termination with EOF, then require clean child EOF.
				if err := w.Close(); err != nil {
					return nil, err
				}
				done = f.Data
			case "call":
				if f.Call != last+1 {
					return nil, errProtocol
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				last, active = f.Call, f.Call
				results := make(chan message, 1)
				pending = results
				go func() {
					data, err := host.invoke(ctx, f)
					results <- message{frame{Version: version, Request: f.Request, Kind: "result", Call: f.Call, Data: data}, err}
				}()
			default:
				return nil, errProtocol
			}
		}
	}
}
