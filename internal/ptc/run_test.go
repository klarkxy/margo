package ptc

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func checkJSON(t *testing.T, got json.RawMessage, want string) {
	t.Helper()
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestRunExample321(t *testing.T) {
	const code = `const hits = grep({pattern: "NewClient[(]", glob: "**/*.go"}).items;
const ranges = hits.filter(h => !h.path.endsWith("_test.go"))
  .slice(0, 16).map(h => ({
    path: h.path, start_line: Math.max(1, h.line - 4), end_line: h.line + 6
  }));
if (ranges.length) {
  const blocks = read_files({files: ranges}).items;
  emit(blocks.filter(b => b.ok && b.text.includes("timeout")));
} else {
  emit([]);
}`
	host := func(name string, args json.RawMessage) (json.RawMessage, error) {
		switch name {
		case "grep":
			checkJSON(t, args, `{"pattern":"NewClient[(]","glob":"**/*.go"}`)
			return json.RawMessage(`{"items":[{"path":"a.go","line":2},{"path":"a_test.go","line":5},{"path":"b.go","line":10}]}`), nil
		case "read_files":
			checkJSON(t, args, `{"files":[{"path":"a.go","start_line":1,"end_line":8},{"path":"b.go","start_line":6,"end_line":16}]}`)
			return json.RawMessage(`{"items":[{"ok":true,"text":"timeout"},{"ok":true,"text":"other"}]}`), nil
		default:
			t.Fatalf("unexpected tool %q", name)
			return nil, nil
		}
	}
	got, err := Run(Request{Code: code}, host)
	if err != nil || got.Partial || len(got.Emits) != 1 {
		t.Fatalf("result %+v, error %v", got, err)
	}
	checkJSON(t, got.Emits[0], `[{"ok":true,"text":"timeout"}]`)
	for _, failed := range []string{"grep", "read_files"} {
		t.Run(failed, func(t *testing.T) {
			got, e := Run(Request{Code: `store("seen",true);emit(1);` + code}, func(name string, args json.RawMessage) (json.RawMessage, error) {
				if name == failed {
					return nil, errors.New("private")
				}
				return host(name, args)
			})
			if e != nil || !got.Partial || !reflect.DeepEqual(got.Failed, []string{failed}) || len(got.Emits) != 2 || string(got.Stores["seen"]) != "true" {
				t.Fatalf("partial=%+v err=%v", got, e)
			}
			checkJSON(t, got.Emits[0], `1`)
			checkJSON(t, got.Emits[1], `[]`)
		})
	}
}

func TestRunIsolation(t *testing.T) {
	got, err := Run(Request{
		Inputs: json.RawMessage(`{"files":["a.go","b.txt"]}`),
		Code: `const {files} = inputs;
		globalThis.marker = 1; Array.prototype.marker = 2;
		store("paths", files.filter(p => /\.go$/.test(p)));
		emit(load("paths")); emit([]);`,
	}, nil)
	if err != nil || len(got.Emits) != 2 {
		t.Fatalf("result %+v, error %v", got, err)
	}
	checkJSON(t, got.Stores["paths"], `["a.go"]`)
	checkJSON(t, got.Emits[0], `["a.go"]`)
	checkJSON(t, got.Emits[1], `[]`)

	got, err = Run(Request{Code: `emit([typeof marker, typeof [].marker, typeof require, typeof process, typeof fetch])`}, nil)
	if err != nil || len(got.Emits) != 1 || len(got.Stores) != 0 {
		t.Fatalf("result %+v, error %v", got, err)
	}
	checkJSON(t, got.Emits[0], `["undefined","undefined","undefined","undefined","undefined"]`)
}

func TestRunErrors(t *testing.T) {
	for _, tc := range []struct{ code, kind string }{
		{`const x = 1`, "no_output"},
		{`const x = ;`, "syntax"},
		{`throw new Error("private detail")`, "runtime"},
		{`new Promise(() => {})`, "async"},
		{`const a = {}; a.self = a; emit(a)`, "value"},
		{`emit(() => 1)`, "value"},
		{`emit("x".repeat(1048576))`, "limit"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			got, err := Run(Request{Code: "store('draft', 1);\n" + tc.code}, nil)
			if err == nil || err.Kind != tc.kind || len(got.Stores) != 0 {
				t.Fatalf("result %+v, error %+v", got, err)
			}
			if (tc.kind == "syntax" || tc.kind == "runtime") && (err.Line != 2 || err.Column < 1) {
				t.Fatalf("missing location on line 2: %+v", err)
			}
		})
	}
}

func TestRunSizeLimits(t *testing.T) {
	const script = `emit(1)`
	code := script + strings.Repeat(" ", (64<<10)-len(script))
	if _, err := Run(Request{Code: code}, nil); err != nil {
		t.Fatalf("64 KiB script: %v", err)
	}
	for _, req := range []Request{
		{Code: code + " "},
		{Code: script, Inputs: json.RawMessage(`{"x":"` + strings.Repeat("x", 1<<20) + `"}`)},
	} {
		if _, err := Run(req, nil); err == nil || err.Kind != "limit" {
			t.Fatalf("oversize request: %v", err)
		}
	}
}

func TestRunPartialAndRollback(t *testing.T) {
	host := func(name string, args json.RawMessage) (json.RawMessage, error) {
		if name == "grep" {
			return nil, errors.New("private host detail")
		}
		return json.RawMessage(`{"items":[7]}`), nil
	}
	const code = `const [a,b] = batch([{tool:'grep',args:{}},{tool:'read_files',args:{}}]);
	store('count', b.items.length); emit([a.ok,b.items]);`
	got, err := Run(Request{Code: code}, host)
	if err != nil || !got.Partial || len(got.Failed) != 1 || got.Failed[0] != "grep" || len(got.Emits) != 1 {
		t.Fatalf("result %+v, error %v", got, err)
	}
	checkJSON(t, got.Emits[0], `[false,[7]]`)
	checkJSON(t, got.Stores["count"], `1`)
	got, err = Run(Request{Code: code + `throw new Error()`}, host)
	if err == nil || err.Kind != "runtime" || len(got.Emits) != 0 || len(got.Stores) != 0 {
		t.Fatalf("failed script leaked result %+v, error %v", got, err)
	}
}

func TestBoundary(t *testing.T) {
	for _, tc := range []struct{ code, kind string }{
		{`function recurse(){recurse()} recurse()`, "limit"},
		{`let a=1; for(let i=0;i<33;i++) a=[a]; emit(a)`, "limit"},
		{`let a='x'.repeat(600000); emit(a);emit(a)`, "limit"},
		{`emit(1); new Promise(()=>{})`, "async"},
		{`emit(1); Promise.reject('private')`, "runtime"},
		{`emit(1);throw {toString(){throw 'private'}}`, "runtime"},
		{`emit([undefined])`, "value"}, {`emit(Symbol('private'))`, "value"}, {`emit(1n)`, "value"}, {`emit(Infinity)`, "value"}, {`emit(/private/)`, "value"},
		{`batch([{tool:'private',args:{}}])`, "value"},
		{`batch([{tool:'grep',args:{}},{tool:'grep',args:{}}])`, "limit"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			got, e := Run(Request{Code: tc.code}, func(name string, _ json.RawMessage) (json.RawMessage, error) {
				if name != "grep" {
					t.Fatal(name)
				}
				return json.RawMessage(`"` + strings.Repeat("a", 600000) + `"`), nil
			})
			if e == nil || e.Kind != tc.kind || strings.Contains(e.Error(), "private") || len(got.Emits) != 0 {
				t.Fatalf("err=%v, emits=%d", e, len(got.Emits))
			}
		})
	}
	for _, raw := range []string{strings.Repeat("[", 33) + strings.Repeat("]", 33), `{"n":1e999}`, `{`} {
		if _, e := Run(Request{Inputs: json.RawMessage(raw), Code: `emit(1)`}, nil); e == nil {
			t.Fatal("accepted invalid input")
		}
	}
}

func TestSnapshots(t *testing.T) {
	for _, name := range []string{"a", "b", "c"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, e := Run(Request{Inputs: json.RawMessage(`{"key":"` + name + `"}`), Code: `
 const a={k:inputs.key}; store('a',a); emit([a,a]); a.k='changed';
 JSON.parse=()=>null; load('a').k='changed'; emit(load('a'));emit(null);
 //# sourceMappingURL=missing.map`}, nil)
			if e != nil || len(got.Emits) != 3 {
				t.Fatal(e)
			}
			obj := `{"k":"` + name + `"}`
			checkJSON(t, got.Emits[0], `[`+obj+`,`+obj+`]`)
			checkJSON(t, got.Emits[1], obj)
			checkJSON(t, got.Emits[2], `null`)
		})
	}
}

func TestUnicodeBoundary(t *testing.T) {
	for _, code := range []string{`store("\uFFFD",1);store("\uD83D",2);emit(1)`, `store("\uFFFD",1);emit(load("\uD83D"))`, `emit("\uDC00")`, `emit({["\uD83D"]:1,["\uFFFD"]:2})`, `emit({["\uD83D"]:1})`, `emit({s:"\uD83D!"})`} {
		if got, e := Run(Request{Code: code}, nil); e == nil || e.Kind != "value" || len(got.Stores) > 0 {
			t.Errorf("%s: %v", code, e)
		}
	}
	for _, raw := range []string{`{"\uD83D":0}`, `["\uDE00"]`, `"\uD83D\uD83D"`} {
		if _, e := Run(Request{Code: `emit(1)`, Inputs: json.RawMessage(raw)}, nil); e == nil || e.Kind != "value" {
			t.Errorf("input %s: %v", raw, e)
		}
		if _, e := Run(Request{Code: `grep({});emit(1)`}, func(string, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(raw), nil }); e == nil || e.Kind != "value" || e.Tool != "grep" {
			t.Errorf("host %s: %v", raw, e)
		}
	}
	const valid = `{"\ud83d\ude00":"\ud83d\ude00","\ufffd":"\\ud800"}`
	got, e := Run(Request{Code: `const k="\ud83d\ude00";store(k,inputs);emit(load(k));emit(grep({}))`, Inputs: json.RawMessage(valid)}, func(string, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(valid), nil })
	if e != nil || len(got.Emits) != 2 {
		t.Fatal(e)
	}
	for _, raw := range got.Emits {
		checkJSON(t, raw, valid)
	}
	checkJSON(t, got.Stores["\U0001F600"], valid)
}

func TestExactPayloadBudget(t *testing.T) {
	for _, n := range []int{maxBytes - 1, maxBytes, maxBytes + 1} {
		raw := json.RawMessage(`"` + strings.Repeat("a", n-2) + `"`)
		for _, code := range []string{`emit('a'.repeat(inputs))`, `grep({});emit(1)`} {
			size, _ := json.Marshal(n - 2)
			_, e := Run(Request{Code: code, Inputs: size}, func(string, json.RawMessage) (json.RawMessage, error) { return raw, nil })
			if (n <= maxBytes && e != nil) || (n > maxBytes && (e == nil || e.Kind != "limit")) {
				t.Errorf("%s bytes=%d: %v", code, n, e)
			}
		}
	}
}

func TestEmitCallOrder(t *testing.T) {
	got, e := Run(Request{Code: `emit({get x(){emit(2);return 1}})`}, nil)
	if e != nil || len(got.Emits) != 2 {
		t.Fatal(e)
	}
	checkJSON(t, got.Emits[0], `{"x":1}`)
	checkJSON(t, got.Emits[1], `2`)
}
func TestPublicNames(t *testing.T) {
	if _, e := Run(Request{Code: `throw 1`}, nil); e == nil || strings.Contains(e.Error(), "  ") {
		t.Fatalf("%v", e)
	}
	got, e := Run(Request{Code: `emit([emit.name,grep.name,String(load).includes("github.com")])`}, nil)
	if e != nil {
		t.Fatal(e)
	}
	checkJSON(t, got.Emits[0], `["emit","grep",false]`)
}

func TestCaughtGetterException(t *testing.T) {
	got, e := Run(Request{Code: `try {emit({get x(){emit(2);throw 3}})}catch{} emit(4)`}, nil)
	if e != nil || len(got.Emits) != 2 {
		t.Fatalf("%+v %v", got, e)
	}
	checkJSON(t, got.Emits[0], `2`)
	checkJSON(t, got.Emits[1], `4`)
}

func TestHostPanicPropagates(t *testing.T) {
	marker := errors.New("host panic")
	defer func() {
		if recover() != marker {
			t.Fatal("expected original host panic")
		}
	}()
	Run(Request{Code: `try{grep({})}catch{emit(1)}`}, func(string, json.RawMessage) (json.RawMessage, error) { panic(marker) })
}

func TestCumulativeExactBudget(t *testing.T) {
	half := json.RawMessage(`"` + strings.Repeat("a", maxBytes/2-2) + `"`)
	host := func(string, json.RawMessage) (json.RawMessage, error) { return half, nil }
	const code = `emit(grep({}));emit(grep({}));`
	if got, e := Run(Request{Code: code}, host); e != nil || len(got.Emits) != 2 {
		t.Fatalf("%d emits, %v", len(got.Emits), e)
	}
	for _, more := range []string{`emit(0)`, `grep({})`} {
		if got, e := Run(Request{Code: code + more}, host); e == nil || e.Kind != "limit" || len(got.Emits) != 0 {
			t.Fatalf("%s: %v", more, e)
		}
	}
}

func TestBatchRejectsAliasesBeforeDispatch(t *testing.T) {
	for _, item := range []string{
		`{tool:'grep',Tool:'read_files',args:{}}`, `{Tool:'read_files',tool:'grep',args:{}}`,
		`{tool:'grep',args:{id:1},Args:{id:2}}`, `{tool:'grep',Args:{id:2},args:{id:1}}`,
		`{tool:'grep',tOoL:'read_files',args:{}}`, `{aRGs:{},args:{},tool:'grep'}`,
		`{TOOL:'grep',args:{}}`, `{tool:'grep',ARGS:{}}`,
	} {
		t.Run(item, func(t *testing.T) {
			var calls []string
			got, e := Run(Request{Code: `store('draft',1);emit(1);batch([{tool:'grep',args:{}},` + item + `])`}, func(name string, args json.RawMessage) (json.RawMessage, error) {
				calls = append(calls, name+string(args))
				return json.RawMessage(`{}`), nil
			})
			if e == nil || e.Kind != "value" || e.Tool != "batch" || len(calls) != 0 || !reflect.DeepEqual(got, Result{}) {
				t.Fatalf("calls=%v result=%+v error=%v", calls, got, e)
			}
		})
	}
}

func TestBatchExactFields(t *testing.T) {
	var calls []string
	got, e := Run(Request{Code: `emit(batch([{args:{Tool:1},tool:'read_files'},{tool:'grep',args:{Args:2}}]))`}, func(name string, args json.RawMessage) (json.RawMessage, error) {
		calls = append(calls, name)
		return args, nil
	})
	if e != nil || !reflect.DeepEqual(calls, []string{"read_files", "grep"}) || len(got.Emits) != 1 {
		t.Fatalf("calls=%v error=%v", calls, e)
	}
	checkJSON(t, got.Emits[0], `[{"Tool":1},{"Args":2}]`)
}
