package ptc

import "testing"

func TestRunUnhandledRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		line int
	}{
		{"earliest still unhandled", `const p = Promise.reject(0);
Promise.reject(1);
Promise.reject(2);
p.catch(() => {});
emit(1);`, 2},
		{"rejection order", `Promise.resolve().then(() => { throw 1 });
Promise.reject(2);
emit(1);`, 2},
		{"callback registration", `emit(1);
Promise.resolve().then(() => {
  throw {get stack() { emit(undefined) }};
});`, 2},
		{"live frame inside callback", `emit(1);
Promise.resolve().then(() => {
  Promise.reject(1);
});`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Run(Request{Code: tc.code}, nil)
			if err == nil || err.Kind != "runtime" || err.Line != tc.line || err.Column < 1 || len(got.Emits) != 0 {
				t.Fatalf("got %+v, %v, want rollback with runtime error on line %d", got, err, tc.line)
			}
		})
	}
}

func TestRunHandledAndDiscardedPromises(t *testing.T) {
	const code = `const p = Promise.reject(1);
Promise.resolve().then(() => p.catch(() => emit(2)));
new Promise(() => {});
void 0;`
	got, err := Run(Request{Code: code}, nil)
	if err != nil || len(got.Emits) != 1 || string(got.Emits[0]) != "2" {
		t.Fatalf("got %+v, %v, want one emit of 2", got, err)
	}
}
