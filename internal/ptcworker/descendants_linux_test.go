package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDescendantPeer(t *testing.T) {
	if len(os.Args) != 4 || os.Args[2] != "--" {
		return
	}
	req, err := readFrame(os.Stdin)
	if err != nil {
		os.Exit(2)
	}
	child := exec.Command("/bin/sleep", "30")
	if os.Args[3] != "success" {
		child.Stdout = os.Stdout
		child.Stdin = os.Stdin
	}
	if child.Start() != nil {
		os.Exit(3)
	}
	call := frame{Version: version, Kind: "call", Request: req.Request, Call: 1, Tool: "probe", Data: json.RawMessage(strconv.Itoa(child.Process.Pid))}
	if writeFrame(os.Stdout, call) != nil {
		os.Exit(4)
	}
	if os.Args[3] != "success" {
		time.Sleep(time.Minute)
		os.Exit(5)
	}
	reply, err := readFrame(os.Stdin)
	if err != nil || reply.Kind != "result" {
		os.Exit(6)
	}
	if writeFrame(os.Stdout, frame{Version: version, Kind: "done", Request: req.Request, Data: reply.Data}) != nil {
		os.Exit(7)
	}
	os.Exit(0)
}

func TestDescendantCleanup(t *testing.T) {
	for _, mode := range []string{"success", "cancel", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			type probe struct {
				fd   int
				leaf string
			}
			seen := make(chan probe, 1)
			h := echo()
			h.Call = func(_ context.Context, _ string, data json.RawMessage) (json.RawMessage, error) {
				pid, err := strconv.Atoi(string(data))
				if err != nil {
					return nil, err
				}
				group, err := os.ReadFile(filepath.Join("/proc", string(data), "cgroup"))
				if err != nil {
					return nil, err
				}
				fd, err := unix.PidfdOpen(pid, 0)
				if err != nil {
					return nil, err
				}
				seen <- probe{fd, filepath.Base(strings.TrimSpace(string(group)))}
				if mode == "cancel" {
					cancel()
				}
				return json.RawMessage(`{}`), nil
			}
			l := defaults
			l.script = time.Second * 2
			out, err := new(Review).run(ctx, []string{exe, "-test.run=^TestDescendantPeer$", "--", mode}, json.RawMessage(`{}`), h, l)
			requireIsolation(t, err)
			var p probe
			select {
			case p = <-seen:
			default:
				t.Fatalf("no live descendant observed: %v", err)
			}
			defer unix.Close(p.fd)
			if n, e := unix.Poll([]unix.PollFd{{Fd: int32(p.fd), Events: unix.POLLIN}}, 500); e != nil || n != 1 {
				t.Fatalf("descendant survived: %v", e)
			}
			if !strings.HasPrefix(p.leaf, "margo-ptc-") {
				t.Fatal(p.leaf)
			}
			if _, e := os.Stat(filepath.Join(os.Getenv("MARGO_PTC_CGROUP"), p.leaf)); !os.IsNotExist(e) {
				t.Fatalf("leaf not removed: %v", e)
			}
			switch mode {
			case "success":
				if err != nil || string(out) != "{}" {
					t.Fatalf("lost result: %s %v", out, err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "timeout":
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			}
		})
	}
}
