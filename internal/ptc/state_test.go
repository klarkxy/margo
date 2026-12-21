package ptc

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRunWithState(t *testing.T) {
	first, err := Run(Request{Code: `globalThis.marker=1; store('a',{n:1}); store('b',null); emit(1)`}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RunWithState(Request{Code: `
		load('a').n=99;
		emit([typeof marker, typeof state, inputs, load('a'), load('b')]);
		store('a',2); emit(load('a'))`}, nil, first.Stores)
	if err != nil || got.Missing || len(got.Stores) != 1 || len(got.Emits) != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	checkJSON(t, got.Emits[0], `["undefined","undefined",{},{"n":1},null]`)
	checkJSON(t, got.Emits[1], `2`)
	checkJSON(t, first.Stores["a"], `{"n":1}`)
	checkJSON(t, got.Stores["a"], `2`)
	if raw, e := json.Marshal(got); e != nil || strings.Contains(string(raw), `"Missing"`) {
		t.Fatalf("%s, %v", raw, e)
	}
	got, err = Run(Request{Code: `emit(load('a')===undefined); store('a',3); emit(load('a'))`}, nil)
	if err != nil || !got.Missing || got.Partial || len(got.Emits) != 2 {
		t.Fatalf("%+v, %v", got, err)
	}
	checkJSON(t, got.Emits[0], `true`)
	checkJSON(t, got.Emits[1], `3`)
}

func TestStoreMissOnFailure(t *testing.T) {
	for _, code := range []string{`emit(load('x'))`, `load('x').value`, `load('x'); Promise.reject(1)`, `load('x')`} {
		r, err := Run(Request{Code: code}, nil)
		if err == nil || !err.Missing || len(r.Stores) != 0 {
			t.Fatalf("%s: %v", code, err)
		}
	}
}

func TestValidateStore(t *testing.T) {
	key := strings.Repeat("é", 64)
	value := `"` + strings.Repeat("x", 65534) + `"`
	deep := strings.Repeat("[", 32) + strings.Repeat("]", 32)
	for _, raw := range []string{value, deep, `null`, `{"n":1.1}`} {
		if err := ValidateStore(key, json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", key + "x", "private\xff"} {
		if err := ValidateStore(bad, json.RawMessage(`1`)); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{"", value + " ", "[" + deep + "]", `1 2`, `{"private":1e999}`, `{"private":`, "\"\xff\""} {
		if err := ValidateStore("private-key", json.RawMessage(raw)); err == nil || strings.Contains(err.Error(), "private") {
			t.Fatalf("length %d: %v", len(raw), err)
		}
	}
}

func TestScriptStoreLimits(t *testing.T) {
	const fill = `for(let i=0;i<64;i++) store(String(i),i);`
	got, err := Run(Request{Code: fill + `store('0',7); emit(load('0'))`}, nil)
	if err != nil || len(got.Stores) != 64 {
		t.Fatal(err)
	}
	checkJSON(t, got.Stores["0"], `7`)
	got, err = Run(Request{Code: `store('é'.repeat(64),'x'.repeat(65534)); emit(1)`}, nil)
	if err != nil || len(got.Stores) != 1 {
		t.Fatal(err)
	}
	for _, tc := range []struct{ code, kind string }{
		{fill + `store('extra',0)`, "limit"},
		{`store('a','x'.repeat(65535))`, "limit"},
		{`load('é'.repeat(65))`, "limit"},
		{`store('é'.repeat(65),0)`, "limit"},
		{`load('')`, "value"},
		{`store('\ud800',0)`, "value"},
		{`store('a',Infinity)`, "value"},
		{`let a=0; for(let i=0;i<33;i++) a=[a]; store('a',a)`, "limit"},
	} {
		got, err := Run(Request{Code: `emit(1);` + tc.code}, nil)
		if err == nil || err.Kind != tc.kind || len(got.Stores) != 0 || len(got.Emits) != 0 {
			t.Fatalf("%s: %v", tc.code, err)
		}
	}
}
