//go:build windows || linux

package ptcworker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/ptc"
)

func TestP09(t *testing.T) {
	binary := os.Getenv("MARGO_PTC_BINARY")
	if binary == "" {
		t.Skip("set MARGO_PTC_BINARY to the built cmd/margo")
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("wireVersion", func(t *testing.T) {
		var input bytes.Buffer
		if err := writeFrame(&input, frame{Version: version, Kind: "run", Request: 1, Data: json.RawMessage(`{"code":"emit(true)"}`)}); err != nil {
			t.Fatal(err)
		}
		input.Bytes()[4]++
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, Entry)
		cmd.Dir, cmd.Env, cmd.Stdin = t.TempDir(), []string{}, &input
		out, err := cmd.Output()
		if err == nil || ctx.Err() != nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || len(out) != 0 {
			t.Fatalf("incompatible worker replied %q, exit %v", out, err)
		}
	})
	t.Run("disabled", func(t *testing.T) { p09Review(t, binary, false, false, 1) })
	if runtime.GOOS == "linux" && os.Getenv("MARGO_PTC_CGROUP") == "" {
		t.Run("fallback", func(t *testing.T) { p09Review(t, binary, true, false, 1) })
	}
	t.Run("isolated", func(t *testing.T) {
		command := []string{binary, Entry}
		var review Review
		run := func(code string) (json.RawMessage, error) {
			input, err := json.Marshal(scriptRequest{Code: &code})
			if err != nil {
				t.Fatal(err)
			}
			return review.run(t.Context(), command, input, probeHost(), defaults)
		}
		out, err := run("emit(true)")
		requireIsolation(t, err)
		if err != nil {
			t.Fatalf("worker probe %s: %v", out, err)
		}
		t.Run("probe", func(t *testing.T) { p09Probe(t, binary) })
		t.Run("parallelPRs", func(t *testing.T) {
			for _, n := range []int{1, 2} {
				t.Run(strconv.Itoa(n), func(t *testing.T) { t.Parallel(); p09Review(t, binary, true, true, n) })
			}
		})
		t.Run("parallel", func(t *testing.T) { p09Parallel(t, command) })
		for _, tc := range []struct {
			code string
			want error
		}{
			{"store('n',1);throw 1", ErrScript},
			{"store('n',1);emit('x'.repeat(300000))", ErrBudget},
			{"while(true){}", ErrBudget},
		} {
			if out, err := run(tc.code); !errors.Is(err, tc.want) || out != nil {
				t.Fatalf("%s returned %s, %v", tc.code, out, err)
			}
		}
		out, err = run("emit(load('n') === undefined)")
		var result ptc.Result
		if err != nil || json.Unmarshal(out, &result) != nil || len(result.Emits) != 1 || string(result.Emits[0]) != "true" {
			t.Fatalf("recovery after failed scripts: %s, %v", out, err)
		}
	})
}

func p09Parallel(t *testing.T, command []string) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	first, stop := context.WithCancel(ctx)
	defer stop()
	ready := make(chan int, 2)
	release := make(chan struct{})
	var reviews [2]Review
	var done [2]chan error
	input := json.RawMessage(`{"code":"emit(read_file({path:'x.go'}))"}`)
	for i, parent := range []context.Context{first, ctx} {
		done[i] = make(chan error, 1)
		go func() {
			host := Host{
				Validate: func(_ context.Context, name string, args json.RawMessage) error {
					if name != "read_file" || string(args) != `{"path":"x.go"}` {
						return errProtocol
					}
					return nil
				},
				Call: func(call context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
					ready <- i
					select {
					case <-release:
						return json.RawMessage(strconv.Itoa(i)), nil
					case <-call.Done():
						return nil, call.Err()
					}
				},
			}
			out, err := reviews[i].run(parent, command, input, host, defaults)
			var result ptc.Result
			if err == nil && (json.Unmarshal(out, &result) != nil || len(result.Emits) != 1 || string(result.Emits[0]) != strconv.Itoa(i)) {
				err = fmt.Errorf("review %d got %s", i, out)
			}
			done[i] <- err
		}()
	}
	for range 2 {
		select {
		case <-ready:
		case err := <-done[0]:
			t.Fatalf("first review exited early: %v", err)
		case err := <-done[1]:
			t.Fatalf("second review exited early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if _, err := new(Review).run(ctx, command, input, probeHost(), defaults); !errors.Is(err, ErrBusy) {
		t.Errorf("third concurrent review: %v", err)
	}
	stop()
	if err := <-done[0]; !errors.Is(err, context.Canceled) || reviews[0].Stats().Canceled != 1 {
		t.Errorf("first review: %v, %+v", err, reviews[0].Stats())
	}
	close(release)
	if err := <-done[1]; err != nil || reviews[1].Stats().Success != 1 {
		t.Errorf("second review: %v, %+v", err, reviews[1].Stats())
	}
}

func p09Review(t *testing.T, binary string, requested, enabled bool, number int) {
	var sent, received, rollback atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    []struct{ Function struct{ Name string } }
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Errorf("unexpected model request %s", r.URL.Path)
			http.Error(w, "unexpected request", 400)
			return
		}
		var script, native bool
		for _, tool := range req.Tools {
			script = script || tool.Function.Name == "run_code"
			native = native || tool.Function.Name == "read_file"
		}
		if script != (enabled && !rollback.Load()) || !native {
			t.Errorf("model catalog run_code=%v read_file=%v", script, native)
		}
		for _, msg := range req.Messages {
			if msg.Role == "tool" && strings.Contains(string(msg.Content), "p09-1763") {
				received.Store(true)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if sent.CompareAndSwap(false, true) && enabled && !rollback.Load() {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"p09","type":"function","function":{"name":"run_code","arguments":"{\"code\":\"emit('p09-'+41*43)\"}"}}]}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			text := `{"directions":[{"name":"data flow","focus":"inspect input","questions":["does input reach output?"]},{"name":"errors","focus":"inspect errors","questions":["are errors handled?"]}],"findings":[]}`
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q},\"finish_reason\":\"stop\"}]}\n\n", text)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	home, repo := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(home, "margo"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"ptc":true,"model":"offline/test","providers":[{"name":"offline","protocol":"openai-chat","base_url":"%s/v1","api_key_env":"P09_KEY"}]}`, server.URL)
	if err := os.WriteFile(filepath.Join(home, "margo", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run := func(exe string, args ...string) string {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = repo
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + home, "LOCALAPPDATA=" + home, "XDG_CONFIG_HOME=" + home, "XDG_CACHE_HOME=" + home, "TMPDIR=" + home, "TEMP=" + home, "TMP=" + home, "GIT_CONFIG_NOSYSTEM=1", "P09_KEY=offline", "MARGO_PTC_CGROUP=" + os.Getenv("MARGO_PTC_CGROUP")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", exe, args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("git", "init")
	run("git", "-c", "user.name=Offline", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "x.go"), []byte(fmt.Sprintf("package x\nconst X = %d\n", number)), 0600); err != nil {
		t.Fatal(err)
	}
	run("git", "add", "x.go")
	run("git", "-c", "user.name=Offline", "-c", "user.email=test@example.invalid", "commit", "-m", "head")
	base, head := run("git", "rev-parse", "HEAD^"), run("git", "rev-parse", "HEAD")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != fmt.Sprintf("/repos/local/ledger/pulls/%d", number) {
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected", 400)
			return
		}
		fmt.Fprintf(w, `{"number":%d,"state":"open","base":{"sha":%q,"repo":{"full_name":"local/ledger"}},"head":{"sha":%q}}`, number, base, head)
	}))
	defer api.Close()
	client := gh.Client{BaseURL: api.URL, HTTP: api.Client(), Token: "offline"}
	pr, err := client.GetPR(ctx, "local", "ledger", number)
	if err != nil || !pr.Matches("local", "ledger", number) || pr.BaseSHA != base || pr.HeadSHA != head {
		t.Fatalf("PR fixture %v %v", pr, err)
	}
	args := []string{"review", "--json", "--plan=survey", "--base", pr.BaseSHA, "--head", pr.HeadSHA}
	run(binary, append(args, "--ptc="+strconv.FormatBool(requested))...)
	if !sent.Load() || received.Load() != enabled {
		t.Fatalf("model requested=%v script result received=%v", sent.Load(), received.Load())
	}
	if old := os.Getenv("MARGO_PTC_OLD"); old != "" && enabled && number == 1 {
		rollback.Store(true)
		sent.Store(false)
		received.Store(false)
		run(old, append(args, "--fresh")...)
		if !sent.Load() || received.Load() {
			t.Fatal("old binary failed native review")
		}
	}
}

// Measure isolated process creation separately from the full script round trip.
func p09Probe(t *testing.T, binary string) {
	items := make([]map[string]any, 121)
	for i := range items {
		text := "charge(4);"
		if i == 60 {
			text = "charge(-6);"
		}
		items[i] = map[string]any{"path": "ledger.js", "line": i + 1, "text": text}
	}
	filterReq, err := json.Marshal(map[string]any{
		"code":   "emit(inputs.items.filter(i => i.text.includes('charge(-')))",
		"inputs": map[string]any{"items": items},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, probe := range []struct {
		name string
		data json.RawMessage
	}{
		{"minimal", json.RawMessage(`{"code":"emit(true)"}`)},
		{"filter121", filterReq},
	} {
		t.Run(probe.name, func(t *testing.T) {
			for range 3 {
				var in, out bytes.Buffer
				if err := writeFrame(&in, frame{Version: version, Kind: "run", Request: 1, Data: probe.data}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, binary, Entry)
				cmd.Dir = t.TempDir()
				cmd.Env = []string{}
				cmd.Stdin = &in
				cmd.Stdout = &out
				start := time.Now()
				box, err := startLimited(cmd)
				started := time.Since(start)
				if err != nil {
					t.Fatal(err)
				}
				err = cmd.Wait()
				elapsed := time.Since(start)
				peak, peakErr := p09Peak(box)
				closeErr := box.Close()
				reply, frameErr := readFrame(&out)
				if err != nil || peakErr != nil || closeErr != nil || frameErr != nil || reply.Kind != "done" || peak == 0 {
					t.Fatalf("probe %v peak %d %v close %v frame %s %v", err, peak, peakErr, closeErr, reply.Kind, frameErr)
				}
				t.Logf("probe=%s start_us=%d roundtrip_us=%d peak_bytes=%d", probe.name, started.Microseconds(), elapsed.Microseconds(), peak)
			}
		})
	}
}
