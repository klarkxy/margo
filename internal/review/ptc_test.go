package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/source"
	"github.com/klarkxy/margo/internal/tools"
)

type fakeExecutor struct {
	probes, calls int
	reason        string
	fail          bool
}

func (f *fakeExecutor) Probe(context.Context) error {
	f.probes++
	if f.reason != "" {
		return errors.New(f.reason)
	}
	return nil
}
func (f *fakeExecutor) Reason() string { return f.reason }
func (f *fakeExecutor) Execute(_ context.Context, _ json.RawMessage, _ ptcworker.Host, state map[string]json.RawMessage) (ptc.Result, error) {
	f.calls++
	if f.fail {
		f.reason = "worker isolation lost"
		return ptc.Result{}, errors.New(f.reason)
	}
	if f.calls == 1 {
		return ptc.Result{Stores: map[string]json.RawMessage{"key": json.RawMessage(`42`)}, Emits: []json.RawMessage{json.RawMessage(`true`)}}, nil
	}
	return ptc.Result{Emits: []json.RawMessage{state["key"]}}, nil
}

func checkCatalog(t *testing.T, req llm.Request, common CommonPrompts, enabled bool) {
	t.Helper()
	native := tools.All(tools.Env{Outputs: &agent.OutputStore{}})
	want := common.System
	if enabled {
		native = append(native, &scriptTool{})
		want += "\n\n" + template("ptc.md")
	}
	if req.System != want || strings.Contains(req.System, "run_code") != enabled || len(req.Tools) != len(native) {
		t.Fatalf("wrong system or catalog for enabled=%v, tools=%d", enabled, len(req.Tools))
	}
	for i, tool := range native {
		got := req.Tools[i]
		if got.Name != tool.Name() || got.Description != tool.Description() || string(got.Schema) != string(tool.Schema()) {
			t.Fatalf("tool %d = %s, want %s", i, got.Name, tool.Name())
		}
	}
	parts := req.Messages[0].Parts
	if len(parts) < 2 || parts[0].Text != common.Repository || parts[1].Text != common.Change || !parts[1].Cache {
		t.Fatal("changed repository/change prefix or missing L2 cache mark")
	}
}

func TestPTCCatalog(t *testing.T) {
	in := surveyTestInput(t)
	common := BuildCommon(in, "zh")
	var ids []string
	for _, mode := range []string{"off", "on", "unavailable"} {
		f := &fakeExecutor{}
		if mode == "unavailable" {
			f.reason = "no isolation"
		}
		s := &surveyRoleStreamer{}
		result, err := Run(t.Context(), Options{Input: in, Client: s, Model: "fake", PTC: mode != "off", PTCSession: &PTCSession{executor: f}})
		if err != nil || len(s.requests) != 4 || result.PTC.Enabled != (mode == "on") || result.PTC.Reason != f.reason || result.PTC.Requested != (mode != "off") || (f.probes == 0) != (mode == "off") {
			t.Fatalf("%s: %+v %v probes=%d", mode, result.PTC, err, f.probes)
		}
		data, err := os.ReadFile(filepath.Join(result.LogDir, "ptc.json"))
		var status PTCStatus
		if err != nil || json.Unmarshal(data, &status) != nil || status != result.PTC {
			t.Fatalf("status %s %v", data, err)
		}
		for _, req := range s.requests {
			checkCatalog(t, req, common, mode == "on")
			if !reflect.DeepEqual(req.Tools, s.requests[0].Tools) {
				t.Fatal("catalog drift")
			}
		}
		ids = append(ids, s.requests[0].SessionID)
	}
	if ids[0] == ids[1] || ids[0] != ids[2] {
		t.Fatalf("effective mode fingerprints %v", ids)
	}
}

func ptcCall(id, name, args string) []llm.Event {
	return []llm.Event{
		{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: id, Name: name}},
		{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: args}},
		{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
		{Kind: llm.EventDone, StopReason: "tool_use"},
	}
}
func TestPTCTurnsAndFallback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		in := surveyTestInput(t)
		in.Diff.Files = in.Diff.Files[:1]
		if err := os.WriteFile(filepath.Join(in.RepoDir, "extra.go"), []byte("package extra\n"), 0600); err != nil {
			t.Fatal(err)
		}
		f := &fakeExecutor{fail: fail}
		o := Options{Input: in, Model: "fake", PTC: true, PTCSession: &PTCSession{executor: f}}
		var requests []llm.Request
		o.Client = &routeStreamer{handler: func(req llm.Request) []llm.Event {
			requests = append(requests, req)
			o.PTC = false
			switch len(requests) {
			case 1:
				return ptcCall("s1", "run_code", `{"code":"store('key',42);emit(true)"}`)
			case 2:
				if !fail {
					return ptcCall("s2", "run_code", `{"code":"emit(load('key'))"}`)
				}
				return ptcCall("native", "read_file", `{"path":"extra.go"}`)
			default:
				return terminalEvents("", `{"findings":[]}`)
			}
		}}
		res, err := Run(t.Context(), o)
		if err != nil || len(requests) != 3 || f.calls == 0 || !res.PTC.Enabled {
			t.Fatalf("calls=%d requests=%d status=%+v %v", f.calls, len(requests), res.PTC, err)
		}
		for _, req := range requests {
			checkCatalog(t, req, BuildCommon(in, "zh"), true)
		}
		last := func(i int) string { ms := requests[i].Messages; return ms[len(ms)-1].Parts[0].ToolResult.Content }
		if fail {
			if !strings.Contains(last(1), f.reason) || !strings.Contains(last(1), "native") || !strings.Contains(last(2), "package extra") || res.PTC.Reason == "" {
				t.Fatalf("fallback %q %q", last(1), last(2))
			}
		} else if !strings.Contains(last(2), "42") {
			t.Fatal(last(2))
		}
		o.Plan = "groups"
		res, err = Run(t.Context(), o)
		if err != nil || res.PTC.Enabled || f.probes != 1 {
			t.Fatalf("next review %+v %v", res.PTC, err)
		}
		checkCatalog(t, requests[3], BuildCommon(in, "zh"), false)
	}
}

func TestPTCGroupAndRecheck(t *testing.T) {
	in := surveyTestInput(t)
	in.Prior = []source.PriorFinding{{Finding: findingForTest("f1")}}
	common := BuildCommon(in, "zh")
	client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		checkCatalog(t, req, common, true)
		parts := req.Messages[len(req.Messages)-1].Parts
		if strings.Contains(parts[len(parts)-1].Text, "rechecker") {
			return terminalEvents("", `{"rechecks":[{"id":"f1","status":"resolved","note":"fixed"}]}`)
		}
		return terminalEvents("", `{"findings":[]}`)
	}}
	res, err := Run(t.Context(), Options{Input: in, Model: "fake", Plan: "groups", Client: client, PTC: true, PTCSession: &PTCSession{executor: &fakeExecutor{}}})
	if err != nil || len(res.Rechecks) != 1 || res.Rechecks[0].Status != "resolved" || len(res.Agents) < 2 {
		t.Fatalf("%+v %v", res.Agents, err)
	}
}

func TestPTCCheckpointModesAndFailover(t *testing.T) {
	in := surveyTestInput(t)
	common := BuildCommon(in, "zh")
	o := Options{Input: in, Model: "primary", Checkpoints: NewCheckpointStore(t.TempDir()), RetryIncomplete: true}
	f := &fakeExecutor{}
	o.PTCSession = &PTCSession{executor: f}
	for _, enabled := range []bool{false, true} {
		s := &checkpointTestStreamer{failD2Turn2: true, protocol: llm.ProtocolAnthropic}
		o.PTC = enabled
		o.Client = s
		if _, err := Run(t.Context(), o); err == nil || s.surveyCalls != 1 || s.planCalls != 1 || s.d1Calls != 1 {
			t.Fatalf("mode %v reused a different checkpoint: survey=%d planner=%d d1=%d err=%v", enabled, s.surveyCalls, s.planCalls, s.d1Calls, err)
		}
		for _, req := range s.requests {
			checkCatalog(t, req, common, enabled)
		}
	}
	backup := &checkpointTestStreamer{protocol: llm.ProtocolOpenAIResponses}
	o.Client = backup
	o.Model = "backup"
	o.RetryIncomplete = false
	if _, err := Run(t.Context(), o); err != nil || len(backup.requests) != 2 || backup.surveyCalls != 0 || backup.planCalls != 0 || backup.d1Calls != 0 || f.probes != 1 {
		t.Fatalf("failover: requests=%d probes=%d err=%v", len(backup.requests), f.probes, err)
	}
	for _, req := range backup.requests {
		checkCatalog(t, req, common, true)
	}
}

func TestPTCWorkerReview(t *testing.T) {
	in := surveyTestInput(t)
	in.Diff.Files = in.Diff.Files[:1]
	for _, name := range []string{"alpha", "beta"} {
		if err := os.WriteFile(filepath.Join(in.RepoDir, name+".go"), []byte("package "+name+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := &sequenceStreamer{responses: [][]llm.Event{
		ptcCall("a", "run_code", `{"code":"const r=batch(inputs.paths.map(path=>({tool:'read_file',args:{path}})));store('paths',r.map(p=>p.items[0].path));emit(r.length)","inputs":{"paths":["alpha.go","beta.go"]}}`),
		ptcCall("missing", "run_code", `{"code":"emit(load('absent').length)"}`),
		ptcCall("b", "run_code", `{"code":"emit(load('paths')); load('absent')"}`),
		terminalEvents("", `{"findings":[]}`),
	}}
	res, err := Run(t.Context(), Options{Input: in, Model: "fake", PTC: true, Client: s, Checkpoints: NewCheckpointStore(t.TempDir())})
	if err != nil {
		t.Fatal(err)
	}
	if !res.PTC.Enabled {
		if runtime.GOOS == "windows" {
			t.Fatal(res.PTC)
		}
		t.Skip(res.PTC.Reason)
	}
	if len(s.requests) != 4 {
		t.Fatalf("requests=%d", len(s.requests))
	}
	ms := s.requests[3].Messages
	if !strings.Contains(ms[4].Parts[0].ToolResult.Content, agent.PTCRequery) {
		t.Fatal(ms[4])
	}
	got := ms[len(ms)-1].Parts[0].ToolResult.Content
	if !strings.Contains(got, `["alpha.go","beta.go"]`) || !strings.Contains(got, agent.PTCRequery) {
		t.Fatalf("read=%s load=%s", ms[2].Parts[0].ToolResult.Content, got)
	}
}

type recoveryExecutor struct {
	fakeExecutor
	seen []string
}

func (e *recoveryExecutor) Execute(_ context.Context, _ json.RawMessage, _ ptcworker.Host, state map[string]json.RawMessage) (ptc.Result, error) {
	e.seen = append(e.seen, string(state["k"]))
	value := json.RawMessage(fmt.Sprint(len(e.seen)))
	return ptc.Result{Stores: map[string]json.RawMessage{"k": value}, Emits: []json.RawMessage{json.RawMessage(`true`)}}, nil
}

func TestPTCTransientSaveRecovery(t *testing.T) {
	dir := t.TempDir()
	key := strings.Repeat("c", 64)
	store := NewCheckpointStore(dir)
	open := func() *checkpointCoordinator { return openCheckpoint(store, key, "a", false) }
	c := open()
	worker := &recoveryExecutor{}
	opts := Options{executor: worker}
	check := func(turn int, want string) {
		t.Helper()
		saved, err := store.Load(key)
		if err != nil || saved == nil {
			t.Fatalf("load: %v", err)
		}
		cp := saved.InProgressAgents["one"]
		if cp.Model != "a" || cp.CompletedTurns != turn || cp.PTC == nil || cp.PTC.Turn != turn || string(cp.PTC.Values["k"]) != want || cp.ToolCalls["run_code"] != turn || cp.PriorUsage.Output != turn {
			t.Fatalf("unexpected checkpoint at turn %d: %+v", turn, cp)
		}
	}
	run := func(n int) {
		t.Helper()
		resume, save := c.agentHooks("one", 0, "a")
		cfg := agent.RunConfig{Model: "a", CheckpointModel: "a", Resume: resume, OnCheckpoint: save}
		count := 0
		client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
			count++
			if len(req.Tools) != 1 || req.Tools[0].Name != "run_code" {
				t.Fatal("catalog changed")
			}
			if n == 3 {
				switch count {
				case 2:
					check(1, "1")
					c.store = NewCheckpointStore(filepath.Join(dir, key+".json"))
				case 3:
					check(1, "1")
					c.store = store
				}
			}
			if count > n {
				return terminalEvents("", "done")
			}
			events := ptcCall(fmt.Sprint(len(req.Messages)), "run_code", `{"code":"emit(true)"}`)
			return append([]llm.Event{{Kind: llm.EventUsage, Usage: &llm.Usage{Output: 1}}}, events...)
		}}
		_, err := opts.runAgent(t.Context(), c, "one", client, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	run(3)
	if !reflect.DeepEqual(worker.seen, []string{"", "1", "1"}) {
		t.Fatalf("worker snapshots after failed save: %q", worker.seen)
	}
	check(3, "3")
	c = open()
	run(1)
	if !reflect.DeepEqual(worker.seen, []string{"", "1", "1", "3"}) {
		t.Fatalf("worker snapshots after restart: %q", worker.seen)
	}
	check(4, "4")
}

// rejectedOutput simulates worker output that cannot cross the JSON transport.
type rejectedOutput struct {
	fakeExecutor
	raw json.RawMessage
}

func (e *rejectedOutput) Execute(_ context.Context, args json.RawMessage, _ ptcworker.Host, state map[string]json.RawMessage) (ptc.Result, error) {
	var req ptc.Request
	if err := json.Unmarshal(args, &req); err != nil {
		return ptc.Result{}, err
	}
	result, err := ptc.RunWithState(req, nil, state)
	if err != nil {
		return ptc.Result{}, err
	}
	if string(result.Stores["k"]) == "99" {
		result.Emits = []json.RawMessage{e.raw}
	}
	return result, nil
}

func TestPTCRejectedDeliveryRollback(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		raw          json.RawMessage
	}{
		{"workerNUL", "binary", nil},
		{"invalidUTF8", "binary", json.RawMessage{'"', 0xff, '"'}},
		{"budget", "budget", json.RawMessage(`"` + strings.Repeat("a", 1<<20) + `"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("e", 64)
			run := func(start int, scripts ...string) []*llm.ToolResult {
				t.Helper()
				o := Options{PTC: true}
				if tc.raw != nil {
					o.PTCSession = &PTCSession{executor: &rejectedOutput{raw: tc.raw}}
				}
				if status := o.preparePTC(t.Context()); !status.Enabled {
					if runtime.GOOS == "windows" || tc.raw != nil {
						t.Fatal(status)
					}
					t.Skip(status.Reason)
				}
				cp := openCheckpoint(store, key, "a", false)
				resume, save := cp.agentHooks("one", 0, "a")
				client := &sequenceStreamer{}
				for i, code := range scripts {
					args, _ := json.Marshal(ptc.Request{Code: code})
					client.responses = append(client.responses, ptcCall(fmt.Sprint(start+i), "run_code", string(args)))
				}
				client.responses = append(client.responses, terminalEvents("", "done"))
				cfg := agent.RunConfig{Model: "a", CheckpointModel: "a", Resume: resume, OnCheckpoint: save}
				_, err := o.runAgent(t.Context(), cp, "one", client, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
				if err != nil {
					t.Fatal(err)
				}
				var results []*llm.ToolResult
				for _, req := range client.requests[1:] {
					ms := req.Messages
					results = append(results, ms[len(ms)-1].Parts[0].ToolResult)
				}
				return results
			}
			check := func(turn int, want string) {
				t.Helper()
				saved, err := store.Load(key)
				if err != nil || saved == nil {
					t.Fatal(err)
				}
				cp := saved.InProgressAgents["one"]
				if cp.PTC == nil || string(cp.PTC.Values["k"]) != want || cp.CompletedTurns != turn || cp.ToolCalls["run_code"] != turn {
					t.Fatalf("turn %d: snapshot=%+v calls=%v", turn, cp.PTC, cp.ToolCalls)
				}
			}
			const load = `emit(load('k'))`
			got := run(1, `store('k',1);emit(true)`, `store('k',99);emit('hidden');emit('\u0000')`, load)
			if got[0].IsError || !got[1].IsError || !strings.Contains(got[1].Content, tc.reason) || strings.Contains(got[1].Content, "hidden") {
				t.Fatalf("rejection: %+v", got[1])
			}
			if got[2].IsError || !strings.HasSuffix(got[2].Content, "\n1\n") {
				t.Fatalf("next turn: %+v", got[2])
			}
			check(3, "1")
			got = run(4, load, `store('k',2);emit(true)`)
			if got[0].IsError || !strings.HasSuffix(got[0].Content, "\n1\n") || got[1].IsError {
				t.Fatalf("restart: %+v", got[0])
			}
			check(5, "2")
		})
	}
}

func fillPTCExceptLastKey(t *testing.T, c *checkpointCoordinator) {
	t.Helper()
	// Other branches leave exactly one key for this agent.
	for i := range 4 {
		tx, accept := startPTC(t, c, fmt.Sprint(i))
		n := 64
		if i == 3 {
			n--
		}
		runPTC(t, tx, 1, fmt.Sprintf(`for(let i=0;i<%d;i++)store(String(i),0);emit(0)`, n), "0")
		if err := accept(t.Context(), ptcCP(1)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPTCSameTurnRecovery(t *testing.T) {
	for _, tc := range []struct{ name, code, reason string }{
		{"reviewQuota", `store('k',9);store('extra',2);emit(true)`, "storage"},
		{"budget", `store('k',99);emit(true)`, "budget"},
		{"delivery", `store('k',99);emit('\u0000')`, "binary"},
		{"missingEmit", `store('k',99)`, "emit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Options{PTC: true}
			if tc.name == "reviewQuota" {
				o.PTCSession = &PTCSession{executor: &rejectedOutput{}}
			}
			if tc.name == "budget" {
				o.PTCSession = &PTCSession{executor: &rejectedOutput{raw: json.RawMessage(`"` + strings.Repeat("x", 1<<20) + `"`)}}
			}
			if status := o.preparePTC(t.Context()); !status.Enabled {
				if runtime.GOOS == "windows" {
					t.Fatal(status)
				}
				t.Skip(status.Reason)
			}
			store := NewCheckpointStore(t.TempDir())
			key := strings.Repeat("f", 64)
			if tc.name == "reviewQuota" {
				fillPTCExceptLastKey(t, openCheckpoint(store, key, "a", false))
			}
			run := func(scripts ...string) []llm.Part {
				t.Helper()
				c := openCheckpoint(store, key, "a", false)
				resume, save := c.agentHooks("one", 0, "a")
				cfg := agent.RunConfig{Model: "a", CheckpointModel: "a", Resume: resume, OnCheckpoint: save}
				var events []llm.Event
				for i, code := range scripts {
					args, _ := json.Marshal(ptc.Request{Code: code})
					calls := ptcCall(fmt.Sprintf("%d-%d", len(scripts), i), "run_code", string(args))
					for _, ev := range calls[:3] {
						ev.ToolCall.Index = i
						events = append(events, ev)
					}
				}
				events = append(events, llm.Event{Kind: llm.EventDone, StopReason: "tool_use"})
				client := &sequenceStreamer{responses: [][]llm.Event{events, terminalEvents("", "done")}}
				_, err := o.runAgent(t.Context(), c, "one", client, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}})
				if err != nil {
					t.Fatal(err)
				}
				ms := client.requests[1].Messages
				return ms[len(ms)-1].Parts
			}
			const load = `emit(load('k'))`
			parts := run(`store('k',1);emit(true)`, tc.code, load)
			if len(parts) != 3 || parts[0].ToolResult.IsError || !parts[1].ToolResult.IsError {
				t.Fatalf("unexpected results: %+v", parts)
			}
			if got := parts[2].ToolResult; got.IsError || !strings.HasSuffix(got.Content, "\n1\n") {
				t.Fatalf("third call: %+v", got)
			}
			if !strings.Contains(parts[1].ToolResult.Content, tc.reason) {
				t.Fatal(parts[1].ToolResult)
			}
			saved, err := store.Load(key)
			if err != nil || saved == nil {
				t.Fatal(err)
			}
			cp := saved.InProgressAgents["one"]
			if cp.CompletedTurns != 1 || cp.ToolCalls["run_code"] != 3 || cp.PTC == nil || string(cp.PTC.Values["k"]) != "1" {
				t.Fatalf("checkpoint: %+v", cp)
			}
			if got := run(load)[0].ToolResult; got.IsError || !strings.HasSuffix(got.Content, "\n1\n") {
				t.Fatalf("resume: %+v", got)
			}
		})
	}
}

type quotaLogger struct{ failures int }

func (l *quotaLogger) Log(kind string, _ any) {
	if kind == "ptc_checkpoint_failed" {
		l.failures++
	}
}

func TestPTCReviewQuotaReceipt(t *testing.T) {
	for _, failSave := range []bool{false, true} {
		t.Run(fmt.Sprintf("saveFailure=%t", failSave), func(t *testing.T) {
			dir := t.TempDir()
			store := NewCheckpointStore(dir)
			key := strings.Repeat("d", 64)
			c := openCheckpoint(store, key, "a", false)
			fillPTCExceptLastKey(t, c)
			logger := &quotaLogger{}
			o := Options{executor: &rejectedOutput{}}
			run := func(restart bool) {
				resume, save := c.agentHooks("one", 0, "a")
				cfg := agent.RunConfig{Model: "a", CheckpointModel: "a", Resume: resume, OnCheckpoint: save, Logger: logger}
				step := 0
				client := &routeStreamer{handler: func(req llm.Request) []llm.Event {
					step++
					last := req.Messages[len(req.Messages)-1].Parts[0].ToolResult
					call := func(code string) []llm.Event {
						args, _ := json.Marshal(ptc.Request{Code: code})
						return ptcCall(fmt.Sprint(len(req.Messages)), "run_code", string(args))
					}
					if restart && step == 1 {
						return call(`emit([load('k'),load('extra')===undefined])`)
					}
					if !restart {
						switch step {
						case 1:
							return call(`store('k',1);emit(true)`)
						case 2:
							if last.IsError {
								t.Fatal(last)
							}
							if failSave {
								c.store = NewCheckpointStore(filepath.Join(dir, key+".json"))
							}
							return call(`store('k',9);store('extra',2);emit('false success')`)
						case 3:
							c.store = store
							saved, err := store.Load(key)
							if err != nil || saved == nil {
								t.Fatal(err)
							}
							prior := saved.InProgressAgents["one"]
							if failSave {
								if prior.CompletedTurns != 1 {
									t.Fatal("failed save advanced checkpoint")
								}
							} else {
								if prior.CompletedTurns != 2 {
									t.Fatal("quota rejection not persisted")
								}
								receipt := prior.Messages[len(prior.Messages)-1].Parts[0].ToolResult
								if receipt == nil || !receipt.IsError || !strings.Contains(receipt.Content, "storage") {
									t.Fatalf("saved receipt: %+v", receipt)
								}
							}
							if !last.IsError || !strings.Contains(last.Content, "native") || !strings.Contains(last.Content, "storage") || strings.Contains(last.Content, "false success") {
								t.Errorf("quota receipt: %+v", last)
							}
							return call(`emit([load('k'),load('extra')===undefined])`)
						}
					}
					if last.IsError || !strings.HasSuffix(last.Content, "\n[1,true]\n") {
						t.Fatalf("restart=%t: %+v", restart, last)
					}
					return terminalEvents("", "done")
				}}
				if _, err := o.runAgent(t.Context(), c, "one", client, cfg, []llm.Part{{Kind: llm.PartText, Text: "task"}}); err != nil {
					t.Fatal(err)
				}
			}
			run(false)
			wantFailures := 0
			if failSave {
				wantFailures = 1
			}
			if logger.failures != wantFailures {
				t.Fatalf("save failures %d", logger.failures)
			}
			c = openCheckpoint(store, key, "a", false)
			cp := c.cp.InProgressAgents["one"]
			if cp.CompletedTurns != 3 || cp.ToolCalls["run_code"] != 3 || cp.PTC == nil || string(cp.PTC.Values["k"]) != "1" {
				t.Fatalf("saved: %+v", cp)
			}
			run(true)
		})
	}
}
