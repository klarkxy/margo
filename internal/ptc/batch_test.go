package ptc

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestBatchSnapshot(t *testing.T) {
	const code = `const q={tool:'grep',args:{}}; emit(batch([q,{tool:'blame',args:{path:'a'}},q,q]))`
	calls := 0
	got, e := RunWithBatch(Request{Code: code}, nil, func(name string, raw json.RawMessage) (json.RawMessage, error) {
		calls++
		if name != "batch" {
			t.Fatal(name)
		}
		checkJSON(t, raw, `[{"tool":"grep","args":{}},{"tool":"blame","args":{"path":"a"}},{"tool":"grep","args":{}},{"tool":"grep","args":{}}]`)
		return json.RawMessage(`[{}, {"data":{"line":2}}, {"data":null}, {}]`), nil
	})
	if e != nil || calls != 1 || !got.Partial || !slices.Equal(got.Failed, []string{"grep", "grep"}) || len(got.Emits) != 1 {
		t.Fatalf("%+v %v calls=%d", got, e, calls)
	}
	checkJSON(t, got.Emits[0], `[{"ok":false,"items":[]},{"line":2},null,{"ok":false,"items":[]}]`)
}

func TestBatchRejectsBeforeDispatch(t *testing.T) {
	unexpected := func(name string, raw json.RawMessage) (json.RawMessage, error) {
		t.Fatalf("unexpected %s", name)
		return nil, nil
	}
	for _, tc := range []struct{ expr, kind string }{
		{`[q,{tool:'batch',args:{}}]`, "value"},
		{`[q,{tool:'grep',args:[]}]`, "value"},
		{`[q,{tool:'grep',args:null}]`, "value"},
		{`[q,{tool:'grep'}]`, "value"},
		{`[{tool:'grep',get args(){batch([q]);return {}}}]`, "value"},
		{`[{tool:'grep',get args(){grep({});return {}}}]`, "value"},
		{`Array(17).fill(q)`, "limit"},
	} {
		for _, batch := range []Host{nil, unexpected} {
			_, e := RunWithBatch(Request{Code: `const q={tool:'grep',args:{}};emit(batch(` + tc.expr + `))`}, unexpected, batch)
			if e == nil || e.Kind != tc.kind {
				t.Fatalf("%s: %v", tc.expr, e)
			}
		}
	}
}

func TestBatchReply(t *testing.T) {
	for _, reply := range []string{`null`, `[]`, `[null]`, `[{"other":1}]`, `[{},{}]`, `[`} {
		got, e := RunWithBatch(Request{Code: `emit(1);batch([{tool:'grep',args:{}}])`}, nil, func(string, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(reply), nil })
		if e == nil || e.Kind != "value" || len(got.Emits) != 0 {
			t.Fatalf("%s: %+v %v", reply, got, e)
		}
	}
}

func TestParseBatchBudget(t *testing.T) {
	const item = `{"tool":"grep","args":{}}`
	raw := `[` + strings.Repeat(item+`,`, 15) + item + `]`
	raw += strings.Repeat(" ", (1<<20)-32-len(raw))
	if items, err := ParseBatch(json.RawMessage(raw)); err != nil || len(items) != 16 {
		t.Fatal(err)
	}
	for _, over := range []string{raw + " ", `[` + strings.Repeat(item+`,`, 16) + item + `]`} {
		if _, err := ParseBatch(json.RawMessage(over)); !errors.Is(err, ErrBudget) {
			t.Fatal(err)
		}
	}
}
