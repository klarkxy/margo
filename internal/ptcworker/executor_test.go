package ptcworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == Entry {
		if Main() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestExecutor(t *testing.T) {
	e := NewExecutor()
	ctx := t.Context()
	err := e.Probe(ctx)
	requireIsolation(t, err)
	if err != nil || e.review.Stats().Success != 1 {
		t.Fatalf("probe: %v, %+v", err, e.review.Stats())
	}
	if _, err := e.Execute(ctx, []byte(`{"code":"emit(1)"}`), Host{}, nil); err == nil || e.Reason() != "" {
		t.Fatalf("missing host: %v, %q", err, e.Reason())
	}
	badHost := echo()
	denied := errors.New("invalid read")
	badHost.Validate = func(context.Context, string, json.RawMessage) error { return denied }
	for _, tc := range []struct {
		args string
		want error
	}{
		{`{}`, ErrScript},
		{`{"code":"store('bad',1); throw 1"}`, ErrScript},
		{`{"code":"emit('x'.repeat(300000))"}`, ErrBudget},
	} {
		out, err := e.Execute(ctx, []byte(tc.args), badHost, nil)
		if !errors.Is(err, tc.want) || len(out.Stores) != 0 || e.Reason() != "" {
			t.Fatalf("%s: %v, reason %q", tc.args, err, e.Reason())
		}
	}
	if out, err := e.Execute(ctx, []byte(`{"code":"emit(read_file({}))"}`), badHost, nil); err != nil || !out.Partial || len(out.Failed) != 1 || out.Failed[0] != "read_file" || len(out.Emits) != 1 || string(out.Emits[0]) != `{"ok":false,"items":[]}` || e.Reason() != "" {
		t.Fatalf("denied read: %+v %v", out, err)
	}
	state := map[string]json.RawMessage{"n": []byte(`4`)}
	args := []byte(`{"state":{"n":99},"inputs":{"add":2},"code":"store('sum',load('n')+inputs.add);load('missing');emit(load('sum'));emit(batch([{tool:'read_file',args:{}}]))"}`)
	out, err := e.Execute(ctx, args, badHost, state)
	if err != nil || len(out.Emits) != 2 || string(out.Emits[0]) != "6" || string(out.Emits[1]) != `[{"ok":false,"items":[]}]` ||
		!out.Partial || !out.Missing || len(out.Failed) != 1 || out.Failed[0] != "read_file" ||
		len(out.Stores) != 1 || string(out.Stores["sum"]) != "6" || len(state) != 1 {
		t.Fatalf("result: %+v, %v", out, err)
	}
	if s := e.review.Stats(); s.Calls != 2 || s.State != 1 || s.ScriptErrors != 1 || s.Exhausted != 1 {
		t.Fatalf("shared usage: %+v", s)
	}
}

func TestExecutorUnavailable(t *testing.T) {
	e := NewExecutor()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.Probe(ctx); !errors.Is(err, context.Canceled) || e.Reason() != "" {
		t.Fatalf("canceled: %v, %q", err, e.Reason())
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for _, key := range []string{"TMP", "TEMP", "TMPDIR"} {
		t.Setenv(key, missing)
	}
	if err := e.Probe(t.Context()); !errors.Is(err, ErrIsolation) || e.Reason() != ErrIsolation.Error() {
		t.Fatalf("startup: %v, %q", err, e.Reason())
	}
	before := e.review.Stats()
	if err := e.Probe(t.Context()); !errors.Is(err, ErrIsolation) || before != e.review.Stats() {
		t.Fatalf("retried: %v, %+v", err, e.review.Stats())
	}
}

func TestExecutorMissingEmit(t *testing.T) {
	e := NewExecutor()
	ctx := t.Context()
	err := e.Probe(ctx)
	requireIsolation(t, err)
	if err != nil {
		t.Fatal(err)
	}
	before := e.review.Stats()
	out, err := e.Execute(ctx, []byte(`{"code":"store('k',99)"}`), echo(), nil)
	if !errors.Is(err, ErrNoEmit) || !errors.Is(err, ErrScript) || len(out.Stores) != 0 || e.Reason() != "" {
		t.Fatalf("missing emit: %+v %v %s", out, err, e.Reason())
	}
	mid := e.review.Stats()
	out, err = e.Execute(ctx, []byte(`{"code":"emit(1)"}`), echo(), nil)
	after := e.review.Stats()
	if err != nil || len(out.Emits) != 1 || string(out.Emits[0]) != "1" || mid.ScriptErrors != before.ScriptErrors+1 || mid.IPC <= before.IPC || after.IPC <= mid.IPC || after.Success != before.Success+1 {
		t.Fatalf("retry: %v stats %+v -> %+v -> %+v", err, before, mid, after)
	}
}

func TestExecutorReplyClassification(t *testing.T) {
	e := NewExecutor()
	out, err := e.decodeResult([]byte(`{"Emits":[],"Stores":{"k":99}}`))
	if !errors.Is(err, ErrNoEmit) || len(out.Stores) != 0 || e.Reason() != "" {
		t.Fatalf("empty emits: %+v %v", out, err)
	}
	if _, err = e.decodeResult([]byte(`{"Emits":`)); !errors.Is(err, ErrIsolation) || e.Reason() == "" {
		t.Fatalf("corrupt reply: %v", err)
	}
	if _, err = e.Execute(t.Context(), []byte(`{"code":"emit(1)"}`), echo(), nil); !errors.Is(err, ErrIsolation) {
		t.Fatalf("breaker reopened: %v", err)
	}
}
