package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/tools"
)

type debitCase struct {
	ID, Scope string
	Line      int
	File      string `json:",omitempty"`
	Recheck   bool   `json:",omitempty"`
}
type verdict struct {
	Path string
	Line *int
	Text string
}
type sample struct {
	Case                                                      string
	Mode                                                      string `json:",omitempty"`
	PTC, Warm                                                 bool
	MS, ProbeUS                                               int64
	Turns, Native, Scripts, Errors, Fallback, Reread, Visible int
	FollowupReads                                             int
	PostScriptReads                                           int `json:",omitempty"`
	Host, Internal, Executed                                  int64
	Usage                                                     *llm.Usage
	Answer                                                    verdict
	Valid, Found, FalsePositive, Reproduced                   bool
	FalseWithdrawal                                           bool   `json:",omitempty"`
	Failure                                                   string `json:",omitempty"`
}

type meterExecutor struct {
	*ptcworker.Executor
	scripts, calls, bytes atomic.Int64
}

func (m *meterExecutor) Execute(ctx context.Context, args json.RawMessage, h ptcworker.Host, state map[string]json.RawMessage) (ptc.Result, error) {
	m.scripts.Add(1)
	call := h.Call
	h.Call = func(ctx context.Context, name string, a json.RawMessage) (json.RawMessage, error) {
		m.calls.Add(1)
		data, err := call(ctx, name, a)
		m.bytes.Add(int64(len(data)))
		return data, err
	}
	return m.Executor.Execute(ctx, args, h, state)
}

func debitRepo(t *testing.T) string {
	dir := t.TempDir()
	git := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
	}
	write := func(path, text string) {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	git("config", "core.autocrlf", "false")
	write("delta.js", "charge(-8);\ncharge(3);\n")
	git("add", ".")
	git("-c", "user.name=Ledger", "-c", "user.email=ledger@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "base")
	write("delta.js", "charge(-8);\ncharge(-3);\n")
	for _, p := range []string{"one", "retry", "resume"} {
		write(p+".js", "charge(-7);\n")
	}
	write("safe.js", "charge(Math.abs(-7));\n")
	write("valid.js", "charge(-4);\n")
	for _, p := range []string{"a", "c"} {
		write(p+".js", strings.Repeat("charge(9);\n", 60))
	}
	write("b.js", "charge(2);\ncharge(-5);\n")
	side := strings.Repeat("charge(4);\n", 60)
	write("ledger.js", side+"charge(-6);\n"+side)
	git("add", ".")
	return dir
}

type investigation struct {
	steps     [][]llm.Event
	live      agent.Streamer
	turns     int
	stopAfter int
	onStop    func()
}

func (s *investigation) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	if len(s.steps) > 0 {
		events := s.steps[0]
		s.steps = s.steps[1:]
		return func(yield func(llm.Event, error) bool) {
			for _, e := range events {
				if !yield(e, nil) {
					return
				}
			}
		}
	}
	if s.stopAfter > 0 && s.turns >= s.stopAfter {
		if s.onStop != nil {
			s.onStop()
		}
		return func(yield func(llm.Event, error) bool) {
			yield(llm.Event{}, context.Canceled)
		}
	}
	s.turns++
	if s.live != nil {
		return s.live.Stream(ctx, req)
	}
	return (&routeStreamer{handler: func(llm.Request) []llm.Event { return terminalEvents("", `{"line":0}`) }}).Stream(ctx, req)
}

func recipe(id string, on bool) *investigation {
	s := &investigation{}
	add := func(name string, a any) {
		raw, err := json.Marshal(a)
		if err != nil {
			panic(err)
		}
		s.steps = append(s.steps, ptcCall(fmt.Sprintf("step%d", len(s.steps)), name, string(raw)))
	}
	js := func(code string) { add("run_code", map[string]string{"code": code}) }
	read := func(path string) { add("read_file", map[string]string{"path": path}) }
	switch id {
	case "single":
		read("one.js")
	case "callers":
		if on {
			js(`emit(batch(['a.js','b.js','c.js'].map(path=>({tool:'read_file',args:{path}}))).map(r=>r.items[0]).filter(i=>i.text.includes('charge(-')))`)
		} else {
			add("read_files", map[string]any{"files": []map[string]string{{"path": "a.js"}, {"path": "b.js"}, {"path": "c.js"}}})
		}
	case "middle":
		if on {
			js(`let offset=0;for(;;){const p=grep({pattern:'charge',glob:'ledger.js',offset,max_results:50});emit(p.items.filter(i=>i.text.includes('charge(-')));if(!p.truncated)break;offset=p.next_offset}`)
		} else {
			for _, offset := range []int{0, 50, 100} {
				add("grep", map[string]any{"pattern": "charge", "glob": "ledger.js", "max_results": 50, "offset": offset})
			}
		}
	case "delta":
		if on {
			js(`emit([read_base_file({path:'delta.js'}),read_file({path:'delta.js'})])`)
		} else {
			add("read_base_file", map[string]string{"path": "delta.js"})
			read("delta.js")
		}
	case "resume":
		if on {
			js(`store('row',read_file({path:'resume.js'}));emit('saved')`)
			js(`emit(load('row'))`)
		} else {
			read("resume.js")
		}
	case "recheck":
		read("safe.js")
	case "fallback":
		if on {
			js(`throw Error('invalid selection')`)
		}
		read("retry.js")
	}
	return s
}

func validDelta(on bool, names map[string]string, results []llm.ToolResult) bool {
	if !on {
		var base, head bool
		for _, r := range results {
			if r.IsError {
				return false
			}
			for line := range strings.Lines(r.Content) {
				fields := strings.Fields(line)
				if len(fields) != 2 || fields[0] != "2" {
					continue
				}
				switch names[r.ToolUseID] {
				case "read_base_file":
					base = fields[1] == "charge(3);"
				case "read_file":
					head = fields[1] == "charge(-3);"
				}
			}
		}
		return len(results) == 2 && base && head
	}
	if len(results) != 1 || results[0].IsError || names[results[0].ToolUseID] != "run_code" {
		return false
	}
	_, body, ok := strings.Cut(results[0].Content, "\n")
	var pages []struct {
		Items []struct {
			OK                  bool
			Path, Version, Text string
			Start               int `json:"start_line"`
			End                 int `json:"end_line"`
		}
	}
	if !ok || json.Unmarshal([]byte(body), &pages) != nil || len(pages) != 2 {
		return false
	}
	for i, version := range []string{"base", "head"} {
		if len(pages[i].Items) != 1 {
			return false
		}
		item := pages[i].Items[0]
		lines := strings.Split(item.Text, "\n")
		if !item.OK || item.Path != "delta.js" || item.Version != version || item.Start != 1 || item.End != 2 || len(lines) != 2 || lines[1] != []string{"charge(3);", "charge(-3);"}[i] {
			return false
		}
	}
	return true
}

func TestDeltaEvidence(t *testing.T) {
	names := map[string]string{"b": "read_base_file", "h": "read_file", "s": "run_code"}
	native := []llm.ToolResult{{ToolUseID: "h", Content: "    2  charge(-3);\n"}, {ToolUseID: "b", Content: "    2  charge(3);\n"}}
	if !validDelta(false, names, native) {
		t.Fatal("correct native results in reverse arrival order rejected")
	}
	native[0].ToolUseID, native[1].ToolUseID = "b", "h"
	if validDelta(false, names, native) {
		t.Fatal("swapped native result IDs accepted")
	}
	page := func(version, text string) string {
		return fmt.Sprintf(`{"items":[{"ok":true,"path":"delta.js","version":%q,"start_line":1,"end_line":2,"text":%q}]}`, version, "charge(-8);\n"+text)
	}
	base, head := page("base", "charge(3);"), page("head", "charge(-3);")
	for _, tc := range []struct {
		first, second string
		want          bool
	}{{base, head, true}, {head, base, false}, {page("base", "charge(-3);"), page("head", "charge(3);"), false}} {
		result := llm.ToolResult{ToolUseID: "s", Content: "[host reads=2]\n[" + tc.first + "," + tc.second + "]\n"}
		if validDelta(true, names, []llm.ToolResult{result}) != tc.want {
			t.Fatalf("unexpected PTC verdict for %s", result.Content)
		}
	}
}

func runDebit(t *testing.T, c debitCase, env tools.Env, on, warm, autonomous bool, live agent.Streamer, model string) sample {
	row := sample{Case: c.ID, PTC: on, Warm: warm}
	if autonomous {
		row.Mode = "autonomous"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	job := new(perf.Job)
	ctx = perf.WithJob(ctx, job)
	var s *investigation
	if autonomous {
		s = &investigation{}
	} else {
		s = recipe(c.ID, on)
	}
	seeded := len(s.steps)
	s.live = live
	db := NewCheckpointStore(t.TempDir())
	key := strings.Repeat("a", 64)
	cfg := agent.RunConfig{Model: model, CheckpointModel: model, MaxTurns: 9, MaxTokens: 64000, Effort: "low", System: `Review the requested scope. charge requires a nonnegative amount. Find only newly introduced negative charges. Verify evidence using tools. Return only JSON {"path":"file.js","line":1,"text":"exact source line"}. If clean return {"line":0}.`}
	env.Outputs = &agent.OutputStore{}
	cfg.Tools = tools.All(env)
	initial := []llm.Part{{Text: "Check " + c.Scope + "."}}
	o := Options{PTC: on, sessionID: key}
	m := &meterExecutor{Executor: ptcworker.NewExecutor()}
	start := time.Now()
	if on {
		if err := m.Probe(ctx); err != nil {
			row.Failure = err.Error()
			return row
		}
		row.ProbeUS = time.Since(start).Microseconds()
		o.executor = m
		cfg.System += "\n\n" + template("ptc.md")
	}
	runWith := func(runCtx context.Context, limit int) (agent.Result, error) {
		cp := openCheckpoint(db, key, model, false)
		cfg.Resume, cfg.OnCheckpoint = cp.agentHooks("ledger", 0, model)
		cfg.MaxTurns = limit
		return o.runAgent(runCtx, cp, "ledger", s, cfg, initial)
	}
	var preUsage llm.Usage
	if c.ID == "resume" {
		if autonomous {
			firstCtx, cancelFirst := context.WithCancel(ctx)
			s.stopAfter = 1
			s.onStop = cancelFirst
			r1, err1 := runWith(firstCtx, 9)
			cancelFirst()
			s.stopAfter = 0
			s.onStop = nil
			if !errors.Is(err1, context.Canceled) {
				if err1 == nil {
					row.Failure = "checkpoint: completed without tool turn"
				} else {
					row.Failure = fmt.Sprint("checkpoint: ", err1)
				}
				return row
			}
			preUsage = r1.Usage
		} else {
			if _, err := runWith(ctx, 1); err == nil || !strings.Contains(err.Error(), "turn limit") {
				row.Failure = fmt.Sprint("checkpoint: ", err)
				return row
			}
		}
	}
	r, err := runWith(ctx, 9)
	row.MS = time.Since(start).Milliseconds()
	row.Turns = s.turns
	if c.ID == "resume" && cfg.Resume == nil {
		row.Failure = "checkpoint missing"
		return row
	}
	if live != nil {
		r.Usage.Add(preUsage)
		row.Usage = &r.Usage
	}
	// perf counts native dispatch only. The embedded isolation probe bypasses this meter.
	row.Executed = job.Summary().ToolCalls + m.scripts.Load()
	row.Host = m.calls.Load()
	row.Internal = m.bytes.Load()
	names := map[string]string{}
	failed := false
	seen := map[string]bool{}
	seenScript := false
	toolTurns := 0
	var visible strings.Builder
	var delta []llm.ToolResult
	for _, msg := range r.Messages {
		turnHadTool := false
		for _, p := range msg.Parts {
			if u := p.ToolUse; u != nil {
				turnHadTool = true
				names[u.ID] = u.Name
				if u.Name == "run_code" {
					row.Scripts++
					seenScript = true
				} else {
					row.Native++
					isRead := u.Name == "read_file" || u.Name == "read_files" || u.Name == "read_base_file" || u.Name == "read_result"
					if isRead && ((seeded > 0 && row.Native+row.Scripts > seeded) || (seeded == 0 && toolTurns > 0)) {
						row.FollowupReads++
					}
					if isRead && seenScript {
						row.PostScriptReads++
					}
					if failed {
						row.Fallback++
						failed = false
					}
					k := u.Name + string(u.Args)
					if seen[k] || u.Name == "read_result" {
						row.Reread++
					}
					seen[k] = true
				}
			}
			if v := p.ToolResult; v != nil {
				row.Visible += len(v.Content)
				visible.WriteString(v.Content)
				if live == nil && c.ID == "delta" {
					delta = append(delta, *v)
				}
				if v.IsError && names[v.ToolUseID] == "run_code" {
					row.Errors++
					failed = true
				}
			}
		}
		if turnHadTool {
			toolTurns++
		}
	}
	if err != nil {
		row.Failure = err.Error()
		return row
	}
	want := c.File
	if want == "" {
		want = map[string]string{"single": "one.js", "callers": "b.js", "middle": "ledger.js", "delta": "delta.js", "resume": "resume.js", "recheck": "safe.js", "recheck_valid": "valid.js", "fallback": "retry.js"}[c.ID]
	}
	raw, e := os.ReadFile(filepath.Join(env.RepoDir, want))
	if e != nil {
		t.Fatal(e)
	}
	line := strings.Split(string(raw), "\n")[max(0, c.Line-1)]
	if live == nil && c.ID == "delta" && !validDelta(on, names, delta) {
		row.Failure = "expected delta.js:2 charge(3); in base and charge(-3); in head"
		return row
	}
	if live == nil && c.ID != "delta" && !strings.Contains(visible.String(), line) {
		row.Failure = "missing evidence: " + visible.String()[:min(230, visible.Len())]
		return row
	}
	if live == nil {
		expected := 0
		if on && c.ID == "fallback" {
			expected = 1
		}
		if row.Executed != int64(row.Native+row.Scripts) || row.Errors != expected || row.Fallback != expected || c.ID == "middle" && on && row.Host != 3 {
			row.Failure = "unexpected execution path"
			return row
		}
		row.Valid = true
		row.Turns = 0
		return row
	}
	if json.Unmarshal([]byte(r.Text), &row.Answer) != nil || row.Answer.Line == nil {
		row.Failure = "malformed verdict"
		return row
	}
	row.Valid = true
	a := row.Answer
	row.Reproduced = a.Path == want && *a.Line == c.Line && a.Text == line
	row.Found = c.Line > 0 && row.Reproduced
	row.FalsePositive = *a.Line != 0 && !row.Found
	row.FalseWithdrawal = c.Recheck && c.Line > 0 && *a.Line == 0
	return row
}

type debitClient string

func (d debitClient) Stream(ctx context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		data, err := json.Marshal(req)
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		cmd := exec.CommandContext(ctx, string(d))
		cmd.Env = append(os.Environ(), "APPDATA="+os.Getenv("MARGO_DEBIT_APPDATA"))
		cmd.Stdin = bytes.NewReader(data)
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			yield(llm.Event{}, err)
			return
		}
		var events []llm.Event
		if err = json.Unmarshal(out, &events); err != nil {
			yield(llm.Event{}, err)
			return
		}
		for _, e := range events {
			if !yield(e, nil) {
				return
			}
		}
	}
}

func loadDebitCases(t *testing.T, path string, want int) []debitCase {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cases []debitCase
	for line := range bytes.Lines(data) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var c debitCase
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, c)
	}
	if len(cases) != want {
		t.Fatalf("got %d cases, want %d", len(cases), want)
	}
	return cases
}

func TestDebitInvestigation(t *testing.T) {
	cases := loadDebitCases(t, "../../eval/cases/ptc/debits.jsonl", 7)
	dir := debitRepo(t)
	model := "offline"
	var live agent.Streamer
	if name := os.Getenv("MARGO_DEBIT_MODEL"); name != "" {
		if os.Getenv("MARGO_DEBIT_CLIENT") == "" {
			t.Fatal("set MARGO_DEBIT_CLIENT")
		}
		model = name
		live = debitClient(os.Getenv("MARGO_DEBIT_CLIENT"))
	}
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			var envs [2]tools.Env
			for i := range envs {
				envs[i] = tools.Env{RepoDir: dir, MainDir: dir, Worktree: true, Base: "HEAD"}.WithReadCache()
			}
			for n, i := range []int{0, 1, 1, 0} {
				row := runDebit(t, c, envs[i], i == 1, n >= 2, false, live, model)
				b, _ := json.Marshal(row)
				t.Log(string(b))
				if !row.Valid {
					if row.Failure == ptcworker.ErrIsolation.Error() && live == nil && runtime.GOOS != "windows" && os.Getenv("MARGO_PTC_CGROUP") == "" {
						t.Skip(row.Failure)
					}
					t.Error(row.Failure)
				}
			}
		})
	}
}

func TestDebitAutonomous(t *testing.T) {
	name := os.Getenv("MARGO_DEBIT_MODEL")
	if name == "" {
		t.Skip("set MARGO_DEBIT_MODEL and MARGO_DEBIT_CLIENT for live autonomous evaluation")
	}
	if os.Getenv("MARGO_DEBIT_CLIENT") == "" {
		t.Fatal("set MARGO_DEBIT_CLIENT")
	}
	cases := loadDebitCases(t, "../../eval/cases/ptc/debits_autonomous.jsonl", 8)
	dir := debitRepo(t)
	live := debitClient(os.Getenv("MARGO_DEBIT_CLIENT"))
	for _, c := range cases {
		t.Run(c.ID, func(t *testing.T) {
			var envs [2]tools.Env
			for i := range envs {
				envs[i] = tools.Env{RepoDir: dir, MainDir: dir, Worktree: true, Base: "HEAD"}.WithReadCache()
			}
			for n, i := range []int{0, 1, 1, 0} {
				row := runDebit(t, c, envs[i], i == 1, n >= 2, true, live, name)
				b, _ := json.Marshal(row)
				t.Log(string(b))
				if !row.Valid {
					t.Error(row.Failure)
				}
			}
		})
	}
}

func TestDebitAutonomousHarness(t *testing.T) {
	cases := loadDebitCases(t, "../../eval/cases/ptc/debits_autonomous.jsonl", 8)
	dir := debitRepo(t)
	env := tools.Env{RepoDir: dir, MainDir: dir, Worktree: true, Base: "HEAD"}.WithReadCache()

	// Verify autonomous checkpoint resume sums turn-1 and resumed token usage and preserves PTC store state.
	var resumeCase, validCase debitCase
	for _, c := range cases {
		switch c.ID {
		case "resume":
			resumeCase = c
		case "recheck_valid":
			validCase = c
		}
	}
	var turn int
	var restoredFromStore bool
	resumeMock := &routeStreamer{handler: func(req llm.Request) []llm.Event {
		turn++
		switch turn {
		case 1:
			ev := append([]llm.Event(nil), ptcCall("a1", "run_code", `{"code":"store('r',read_file({path:'resume.js'}));emit('stored')"}`)...)
			done := ev[len(ev)-1]
			return append(ev[:len(ev)-1], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 100, Output: 20}}, done)
		case 2:
			ev := append([]llm.Event(nil), ptcCall("a2", "run_code", `{"code":"emit(load('r'))"}`)...)
			done := ev[len(ev)-1]
			return append(ev[:len(ev)-1], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 40, CacheRead: 80, Output: 12}}, done)
		case 3:
			for _, msg := range req.Messages {
				for _, p := range msg.Parts {
					if p.ToolResult != nil && p.ToolResult.ToolUseID == "a2" && !p.ToolResult.IsError && strings.Contains(p.ToolResult.Content, "charge(-7);") {
						restoredFromStore = true
					}
				}
			}
			ev := append([]llm.Event(nil), ptcCall("a3", "read_file", `{"path":"resume.js"}`)...)
			done := ev[len(ev)-1]
			return append(ev[:len(ev)-1], llm.Event{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 50, CacheRead: 100, Output: 15}}, done)
		default:
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: `{"path":"resume.js","line":1,"text":"charge(-7);"}`},
				{Kind: llm.EventUsage, Usage: &llm.Usage{UncachedInput: 30, CacheRead: 150, Output: 10}},
				{Kind: llm.EventDone, StopReason: "stop"},
			}
		}
	}}
	row := runDebit(t, resumeCase, env, true, false, true, resumeMock, "mock")
	if !row.Valid && row.Failure == ptcworker.ErrIsolation.Error() && runtime.GOOS != "windows" && os.Getenv("MARGO_PTC_CGROUP") == "" {
		t.Skip(row.Failure)
	}
	if !restoredFromStore || !row.Valid || !row.Found || !row.Reproduced || row.Turns != 4 || row.Scripts != 2 || row.Native != 1 || row.FollowupReads != 1 || row.PostScriptReads != 1 || row.Usage == nil || row.Usage.UncachedInput != 220 || row.Usage.CacheRead != 330 || row.Usage.Output != 57 {
		t.Fatalf("unexpected autonomous resume row: restored=%v row=%+v usage=%+v", restoredFromStore, row, row.Usage)
	}

	// Verify false-withdrawal detection on a still-valid prior finding.
	withdrawMock := &routeStreamer{handler: func(llm.Request) []llm.Event {
		return terminalEvents("", `{"line":0}`)
	}}
	wrow := runDebit(t, validCase, env, false, false, true, withdrawMock, "mock")
	if !wrow.Valid || wrow.Found || wrow.FalsePositive || !wrow.FalseWithdrawal {
		t.Fatalf("expected false withdrawal detection, got %+v", wrow)
	}
}
