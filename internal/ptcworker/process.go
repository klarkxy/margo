package ptcworker

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/klarkxy/margo/internal/proc"
	"github.com/klarkxy/margo/internal/ptc"
)

const Entry = "__ptc-worker"

// Host owns the allowlist and schema validation. Both callbacks must honor
// cancellation. Run may return before an unresponsive callback exits.
type Host struct {
	Validate func(context.Context, string, json.RawMessage) error
	Call     func(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

// Run starts a disposable worker. All agents must use the same Review.
func (r *Review) Run(ctx context.Context, input json.RawMessage, host Host) (json.RawMessage, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return r.run(ctx, []string{exe, Entry}, input, host, defaults)
}

func (r *Review) run(parent context.Context, command []string, input json.RawMessage, host Host, l limits) (out json.RawMessage, err error) {
	defer func() { r.record(err, parent.Err() == context.Canceled && errors.Is(err, context.Canceled)) }()
	if parent.Err() == context.DeadlineExceeded {
		return nil, fmt.Errorf("%w: parent: %w", ErrBudget, parent.Err())
	}
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	if host.Validate == nil || host.Call == nil {
		return nil, hostError{errors.New("PTC requires validated host")}
	}
	select {
	case workers <- struct{}{}:
		defer func() { <-workers }()
	default:
		return nil, ErrBusy
	}
	total, finish := context.WithTimeout(parent, l.total)
	defer finish()
	ctx, cancel := context.WithCancelCause(total)
	defer cancel(nil)
	m := &meter{review: r, limits: l}
	var id [8]byte
	rand.Read(id[:])
	request := frame{Version: version, Request: binary.BigEndian.Uint64(id[:]) | 1, Kind: "run", Data: input}
	if err = m.frame(request); err != nil {
		return nil, err
	}
	if _, err = os.Stat(command[0]); err != nil {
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
	childIn, in, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer in.Close()
	defer childIn.Close()
	stdout, childOut, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	defer childOut.Close()
	cmd.Stdin, cmd.Stdout = childIn, childOut
	box, err := startLimited(cmd)
	if err != nil {
		return nil, err
	}
	childIn.Close()
	childOut.Close()
	defer func() {
		err = errors.Join(err, box.Close())
		if err != nil {
			out = nil
		}
	}()
	// A full pipe can block even a cancel frame. Bound the grace period and
	// keep the watchdog armed through Wait (the child can close stdout early).
	exited := make(chan struct{})
	watchDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(watchDone)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-exited:
		case <-timer.C:
			if box.Kill() != nil {
				cmd.Process.Kill()
			}
		}
	})
	defer func() {
		close(exited)
		if !stop() {
			<-watchDone
		}
	}()
	clock := &phaseClock{cancel: cancel, script: l.script, io: l.io}
	clock.start(false)
	defer func() { clock.timer.Stop() }()
	out, err = exchange(ctx, in, stdout, request, host, m, clock)

	in.Close()
	waitErr := cmd.Wait()
	if total.Err() == context.Canceled {
		return nil, context.Canceled
	}
	if total.Err() != nil {
		return nil, fmt.Errorf("%w: total: %w", ErrBudget, total.Err())
	}
	if box.Exhausted() {
		return nil, fmt.Errorf("%w: memory", ErrBudget)
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if err != nil {
		return nil, err
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return out, nil
}

// Only the exchange loop switches phases. Each timer captures immutable data.
type phaseClock struct {
	cancel     context.CancelCauseFunc
	script, io time.Duration
	since      time.Time
	timer      *time.Timer
}

func (c *phaseClock) start(host bool) {
	name, d := "script", c.script
	if host {
		name, d = "host I/O", c.io
	}
	c.since = time.Now()
	c.timer = time.AfterFunc(d, func() { c.cancel(fmt.Errorf("%w: %s: %w", ErrBudget, name, context.DeadlineExceeded)) })
}

func (c *phaseClock) switchTo(ctx context.Context, host bool) error {
	if !c.timer.Stop() {
		<-ctx.Done()
		return context.Cause(ctx)
	}
	if host {
		c.script -= time.Since(c.since)
	} else {
		c.io -= time.Since(c.since)
	}
	c.start(host)
	return ctx.Err()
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
	return withCallback(ctx, func() (json.RawMessage, error) { return h.read(ctx, f) })
}
func withCallback(ctx context.Context, run func() (json.RawMessage, error)) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case callbacks <- struct{}{}:
		defer func() { <-callbacks }()
	default:
		return nil, ErrBusy
	}
	return run()
}

func (h Host) read(ctx context.Context, f frame) (data json.RawMessage, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	defer func() {
		if recover() != nil {
			data, err = nil, ErrHostPanic
		}
	}()
	if err := h.Validate(ctx, f.Tool, f.Data); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return h.Call(ctx, f.Tool, f.Data)
}

func exchange(parent context.Context, w io.WriteCloser, r io.Reader, request frame, host Host, m *meter, clock *phaseClock) (data json.RawMessage, err error) {
	ctx, cancel := context.WithCancel(parent)
	var pending chan message
	var last, cancelCall uint64
	defer func() {
		cancel()
		if err != nil {
			// Arm escalation before writing to a potentially full pipe.
			clock.cancel(err)
			f := frame{Version: version, Request: request.Request, Kind: "cancel", Call: cancelCall}
			// Each admitted exchange reserves one payload-free cancel (4 + header
			// bytes) outside both IPC quotas. Preserve the original failure.
			_ = writeFrame(w, f)
		}
		if pending != nil {
			// A stuck callback cannot hold the process or directory indefinitely.
			select {
			case <-pending:
			case <-time.After(grace):
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := writeFrame(w, request); err != nil {
		return nil, err
	}
	incoming := receive(ctx, r)
	var done json.RawMessage
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case reply := <-pending:
			pending = nil
			if err := clock.switchTo(ctx, false); err != nil {
				return nil, err
			}
			if reply.err != nil {
				return nil, hostError{reply.err}
			}
			if len(reply.f.Data) > maxFrame-header {
				return nil, ErrBudget
			}
			if !reply.f.valid() {
				return nil, hostError{errProtocol}
			}
			if err := m.frame(reply.f); err != nil {
				return nil, err
			}
			if err := writeFrame(w, reply.f); err != nil {
				return nil, err
			}
			cancelCall = 0
		case msg := <-incoming:
			if msg.err == io.EOF && done != nil {
				return done, nil
			}
			if msg.err != nil {
				return nil, msg.err
			}
			f := msg.f
			if done != nil || f.Request != request.Request || pending != nil {
				return nil, errProtocol
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if f.Kind == "call" {
				if f.Call != last+1 {
					return nil, errProtocol
				}
				// The peer is waiting for this ID even if admission fails.
				cancelCall = f.Call
			}
			if err := m.frame(f); err != nil {
				return nil, err
			}
			switch f.Kind {
			case "done":
				if err := w.Close(); err != nil {
					return nil, err
				}
				done = f.Data
			case "state": // Charge each serialized snapshot before any later commit.
			case "budget":
				return nil, ErrBudget
			case "script_error":
				var failure struct {
					Missing bool
					Kind    string
				}
				if json.Unmarshal(f.Data, &failure) != nil {
					return nil, errProtocol
				}
				if failure.Kind == "no_output" {
					return nil, ErrNoEmit
				}
				if failure.Missing {
					return nil, errors.Join(ErrScript, &ptc.Error{Kind: "runtime", Missing: true})
				}
				return nil, ErrScript
			case "call":
				if err := clock.switchTo(ctx, true); err != nil {
					return nil, err
				}
				last = f.Call
				results := make(chan message, 1)
				pending = results
				go func() {
					data, err := m.review.dispatch(ctx, host, f)
					reply := frame{Version: version, Request: f.Request, Kind: "result", Call: f.Call, Data: data}
					if err == errReadFailed {
						reply.Kind = "read_error"
						err = nil
					}
					results <- message{reply, err}
				}()
			default:
				return nil, errProtocol
			}
		}
	}
}
