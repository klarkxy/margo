package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
)

func ptcCP(turn int) agent.TurnCheckpoint {
	return agent.TurnCheckpoint{Model: "a", CompletedTurns: turn, Messages: []llm.Message{{Role: "user"}}}
}

func startPTC(t *testing.T, c *checkpointCoordinator, name string) (*agent.PTCTurn, func(context.Context, agent.TurnCheckpoint) error) {
	t.Helper()
	tx, accept, err := c.beginPTC(name, 0, "a", "read", 0)
	if err != nil {
		t.Fatal(err)
	}
	return tx, accept
}

func script(code string) func(context.Context, map[string]json.RawMessage) (ptc.Result, error) {
	return func(_ context.Context, values map[string]json.RawMessage) (ptc.Result, error) {
		r, e := ptc.RunWithState(ptc.Request{Code: code}, nil, values)
		if e != nil {
			return ptc.Result{}, e
		}
		return r, nil
	}
}

func runPTC(t *testing.T, tx *agent.PTCTurn, call int, code, want string) {
	t.Helper()
	out, hint, err := tx.Invoke(t.Context(), call, script(code))
	if err != nil || hint != "" || len(out) != 1 || string(out[0]) != want {
		t.Fatalf("call %d got %s %q %v", call, out, hint, err)
	}
}

func TestPTCCheckpointRetainsOutputs(t *testing.T) {
	dir := t.TempDir()
	key, id := strings.Repeat("a", 64), strings.Repeat("A", 26)
	path := filepath.Join(dir, key+"."+id+".tmp")
	if err := os.WriteFile(path, []byte("active"), 0600); err != nil {
		t.Fatal(err)
	}
	store := NewCheckpointStore(dir)
	c := newCheckpointCoordinator(store, key, "a", false)
	c.outputs = agent.ResumeOutputs(dir, key, "head", map[string]agent.ResultSource{id: {Head: "head"}})
	tx, accept := startPTC(t, c, "one")
	runPTC(t, tx, 1, `store('k',1);emit(0)`, "0")
	if err := accept(t.Context(), ptcCP(1)); err != nil {
		t.Fatal(err)
	}
	c.outputs.CloseKeeping(c.retained)
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	c = newCheckpointCoordinator(store, key, "a", false)
	if c.cp.Outputs[id].Head != "head" {
		t.Fatal("missing result reference")
	}
	c.clear()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("result still present", err)
	}
}

func TestPTCCheckpointRetry(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store := NewCheckpointStore(dir)
	key := strings.Repeat("a", 64)
	open := func() *checkpointCoordinator { return newCheckpointCoordinator(store, key, "a", false) }
	c := open()
	tx, accept := startPTC(t, c, "one")
	runPTC(t, tx, 1, `store('k',1);emit(0)`, "0")
	runPTC(t, tx, 2, `store('k',load('k')+1);emit(load('k'))`, "2")
	if saved, err := store.Load(key); err != nil || saved != nil {
		t.Fatal("unaccepted writes persisted", err)
	}
	if err := accept(ctx, ptcCP(1)); err != nil {
		t.Fatal(err)
	}
	if err := accept(ctx, ptcCP(1)); !errors.Is(err, agent.ErrPTCTurn) {
		t.Fatal("duplicate accepted", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(dir, key+".json"))
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatal("checkpoint permissions", err)
		}
	}
	resume, _ := c.agentHooks("one", 0, "a")
	if resume == nil || resume.PTC != nil || len(resume.ToolCalls) != 0 {
		t.Fatal("private state or synthetic evidence leaked")
	}
	tx, _ = startPTC(t, c, "one")
	runPTC(t, tx, 1, `store('k',99);emit(1)`, "1")
	c = open() // Interrupted before the round was accepted.
	for _, failure := range []error{context.Canceled, context.DeadlineExceeded, agent.ErrPTCQuota, errors.New("worker exited"), nil} {
		tx, accept = startPTC(t, c, "one")
		runPTC(t, tx, 1, `emit(load('k'));store('k',3)`, "2")
		worker := script(`store('k',4);throw Error()`)
		if failure != nil {
			worker = func(_ context.Context, values map[string]json.RawMessage) (ptc.Result, error) {
				values["k"][0] = '8'
				return ptc.Result{Stores: values}, failure
			}
		}
		if _, _, err := tx.Invoke(ctx, 2, worker); err == nil {
			t.Fatal("failed script succeeded")
		}
		if err := accept(ctx, ptcCP(2)); err == nil {
			t.Fatal("failed transaction accepted")
		}
	}
	tx, accept = startPTC(t, c, "one")
	runPTC(t, tx, 1, `store('k',8);emit(0)`, "0")
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := accept(canceled, ptcCP(2)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	tx, accept = startPTC(t, c, "one")
	runPTC(t, tx, 1, `store('k',9);emit(0)`, "0")
	c.store = NewCheckpointStore(filepath.Join(dir, key+".json"))
	if err := accept(ctx, ptcCP(2)); err == nil {
		t.Fatal("save should fail")
	}
	c.store = store
	tx, accept = startPTC(t, c, "one")
	runPTC(t, tx, 1, `emit(load('k'));store('k',5)`, "2")
	if err := accept(ctx, ptcCP(2)); err != nil {
		t.Fatal(err)
	}
	c = open()
	tx, accept = startPTC(t, c, "one")
	runPTC(t, tx, 1, `emit(load('k'))`, "5")
	c.clear()
	if err := accept(ctx, ptcCP(3)); err == nil {
		t.Fatal("late commit after cleanup")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestPTCScope(t *testing.T) {
	ctx := t.Context()
	store := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("b", 64)
	c := newCheckpointCoordinator(store, key, "a", false)
	for i, name := range []string{"one", "two"} {
		tx, accept := startPTC(t, c, name)
		runPTC(t, tx, 1, fmt.Sprintf(`store('k',%d);emit(0)`, i), "0")
		if err := accept(ctx, ptcCP(1)); err != nil {
			t.Fatal(err)
		}
	}
	for i, name := range []string{"one", "two"} {
		tx, _ := startPTC(t, c, name)
		runPTC(t, tx, 1, `emit(load('k'))`, fmt.Sprint(i))
	}
	missing := func(c *checkpointCoordinator, name, endpoint, scope string) {
		t.Helper()
		tx, _, err := c.beginPTC(name, 0, endpoint, scope, 0)
		if err != nil {
			t.Fatal(err)
		}
		out, hint, err := tx.Invoke(ctx, 1, script(`emit(load('k')===undefined)`))
		if err != nil || string(out[0]) != "true" || hint != agent.PTCRequery {
			t.Fatal(out, hint, err)
		}
		if _, hint, err := tx.Invoke(ctx, 2, script(`emit(load('k'))`)); err == nil || hint != agent.PTCRequery {
			t.Fatal(hint, err)
		}
	}
	missing(c, "one", "b", "read")
	missing(c, "one", "a", "narrow")
	missing(c, "three", "a", "read")
	for _, change := range []string{"branch", "input", "version", "turn", "legacy"} {
		other := newCheckpointCoordinator(store, key, "a", false)
		cp := other.cp.InProgressAgents["one"]
		switch change {
		case "branch":
			cp = other.cp.InProgressAgents["two"]
		case "input":
			other.cp.Key = strings.Repeat("c", 64)
		case "version":
			cp.PTC.Version++
		case "turn":
			cp.PTC.Turn++
		case "legacy":
			cp.PTC = nil
		}
		other.cp.InProgressAgents["one"] = cp
		missing(other, "one", "a", "read")
	}
	c.recordReviewerDone("one", "one", nil, nil, AgentReport{})
	c = newCheckpointCoordinator(store, key, "a", false)
	missing(c, "one", "a", "read")
	tx, _ := startPTC(t, c, "two")
	runPTC(t, tx, 1, `emit(load('k'))`, "1")
	missing(newCheckpointCoordinator(store, key, "a", true), "two", "a", "read")
}

func TestPTCReviewLimits(t *testing.T) {
	for _, fill := range []string{`for(let i=0;i<64;i++)store(String(i),0);emit(0)`, `for(let i=0;i<4;i++)store(String(i),'x'.repeat(65533));emit(0)`} {
		c := openCheckpoint(nil, "input", "a", false)
		for i := range 4 {
			tx, accept := startPTC(t, c, fmt.Sprint(i))
			runPTC(t, tx, 1, fill, "0")
			if err := accept(t.Context(), ptcCP(1)); err != nil {
				t.Fatal(err)
			}
		}
		tx, _ := startPTC(t, c, "0")
		if _, _, err := tx.Invoke(t.Context(), 1, script(`store('extra',1);emit(0)`)); !errors.Is(err, agent.ErrPTCQuota) {
			t.Fatal(err)
		}
		tx, accept := startPTC(t, c, "extra")
		runPTC(t, tx, 1, `store('k',1);emit(0)`, "0")
		if err := accept(t.Context(), ptcCP(1)); !errors.Is(err, agent.ErrPTCQuota) {
			t.Fatal(err)
		}
		c.recordReviewerDone("0", "0", nil, nil, AgentReport{})
		tx, accept = startPTC(t, c, "extra")
		runPTC(t, tx, 1, `store('k',1);emit(0)`, "0")
		if err := accept(t.Context(), ptcCP(1)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPTCLegacyAndInvalidWorker(t *testing.T) {
	store := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("c", 64)
	c := newCheckpointCoordinator(store, key, "a", false)
	_, save := c.agentHooks("one", 0, "a")
	save(ptcCP(1))
	c = newCheckpointCoordinator(store, key, "a", false)
	for _, raw := range []string{`1e999`, `1 2`, `"` + strings.Repeat("x", 65535) + `"`} {
		tx, accept := startPTC(t, c, "one")
		_, _, err := tx.Invoke(t.Context(), 1, func(context.Context, map[string]json.RawMessage) (ptc.Result, error) {
			return ptc.Result{Emits: []json.RawMessage{json.RawMessage(`1`)}, Stores: map[string]json.RawMessage{"k": json.RawMessage(raw)}}, nil
		})
		if err == nil || accept(t.Context(), ptcCP(2)) == nil {
			t.Fatal("invalid worker data committed")
		}
	}
	tx, accept := startPTC(t, c, "one")
	_, hint, err := tx.Invoke(t.Context(), 1, script(`store('k',load('k')??42);emit(0)`))
	if err != nil || hint != agent.PTCRequery {
		t.Fatal(hint, err)
	}
	if err := accept(t.Context(), ptcCP(2)); err != nil {
		t.Fatal(err)
	}
	c = newCheckpointCoordinator(store, key, "a", false)
	tx, _ = startPTC(t, c, "one")
	runPTC(t, tx, 1, `emit(load('k'))`, "42")
}

func TestPTCTypedNilWorkerError(t *testing.T) {
	c := openCheckpoint(nil, "input", "a", false)
	tx, accept := startPTC(t, c, "one")
	_, _, err := tx.Invoke(t.Context(), 1, func(context.Context, map[string]json.RawMessage) (ptc.Result, error) {
		return ptc.Result{}, (*ptc.Error)(nil)
	})
	if !errors.Is(err, agent.ErrPTCTurn) || accept(t.Context(), ptcCP(1)) == nil {
		t.Fatal("ambiguous worker result accepted")
	}
}

func TestPTCConcurrentRetry(t *testing.T) {
	c := openCheckpoint(nil, "input", "a", false)
	results := make(chan error, 2)
	start := make(chan struct{})
	for i := range 2 {
		tx, accept := startPTC(t, c, "one")
		runPTC(t, tx, 1, fmt.Sprintf(`store('k',%d);emit(1)`, i), "1")
		go func() { <-start; results <- accept(t.Context(), ptcCP(1)) }()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil && second != nil || first == nil && second == nil {
		t.Fatal(first, second)
	}
	tx, accept := startPTC(t, c, "one")
	if _, _, err := tx.Invoke(t.Context(), 2, script(`emit(0)`)); !errors.Is(err, agent.ErrPTCTurn) {
		t.Fatal(err)
	}
	if err := accept(t.Context(), ptcCP(2)); err == nil {
		t.Fatal("out of order call committed")
	}
}

func TestPTCConcurrentQuotaReservation(t *testing.T) {
	for _, byBytes := range []bool{false, true} {
		t.Run(fmt.Sprintf("bytes=%t", byBytes), func(t *testing.T) {
			c := openCheckpoint(nil, "input", "a", false)
			keys, size := 1, 2
			for i := range 4 {
				tx, accept := startPTC(t, c, fmt.Sprint(i))
				n := 64
				if i == 3 {
					n--
				}
				code := fmt.Sprintf(`for(let i=0;i<%d;i++)store(String(i),0);emit(0)`, n)
				if byBytes {
					n = 4
					if i == 3 {
						n--
					}
					size = 65536
					code = fmt.Sprintf(`for(let i=0;i<%d;i++)store(String(i),'x'.repeat(65533));emit(0)`, n)
				}
				runPTC(t, tx, 1, code, "0")
				if err := accept(t.Context(), ptcCP(1)); err != nil {
					t.Fatal(err)
				}
			}
			type reservation struct {
				finish func(bool)
				err    error
			}
			results := make(chan reservation, 2)
			for _, name := range []string{"left", "right"} {
				go func() { finish, err := c.reservePTC(name, keys, size); results <- reservation{finish, err} }()
			}
			a, b := <-results, <-results
			if a.err != nil {
				a, b = b, a
			}
			if a.err != nil || !errors.Is(b.err, agent.ErrPTCQuota) {
				t.Fatalf("competing reservations: %v %v", a.err, b.err)
			}
			a.finish(false)
			finish, err := c.reservePTC("retry", keys, size)
			if err != nil {
				t.Fatal(err)
			}
			finish(true)
			if _, err := c.reservePTC("other", 1, 2); !errors.Is(err, agent.ErrPTCQuota) {
				t.Fatalf("lost pending reservation: %v", err)
			}
			c.releasePTC("retry")
			if _, err := c.reservePTC("other", 1, 2); err != nil {
				t.Fatal(err)
			}
		})
	}
}
