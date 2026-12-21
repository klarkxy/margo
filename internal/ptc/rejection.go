package ptc

import "github.com/dop251/goja"

type rejectionContext struct {
	vm   *goja.Runtime
	last goja.StackFrame
}

func (c *rejectionContext) Grab() any {
	for _, f := range c.vm.CaptureCallStack(0, nil) {
		if pos := f.Position(); pos.Filename == "script.js" && pos.Line > 0 {
			return f
		}
	}
	return goja.StackFrame{}
}

func (c *rejectionContext) Resumed(site any) {
	c.last = site.(goja.StackFrame)
}

// goja rejects the derived promise after Exited, once the callback stack is gone.
func (c *rejectionContext) Exited() {}

func trackRejections(vm *goja.Runtime) func() *Error {
	type rejection struct {
		order int
		err   *Error
	}
	pending := make(map[*goja.Promise]rejection)
	var order int
	ctx := &rejectionContext{vm: vm}
	vm.SetAsyncContextTracker(ctx)
	vm.SetPromiseRejectionTracker(func(p *goja.Promise, op goja.PromiseRejectionOperation) {
		if op == goja.PromiseRejectionHandle {
			delete(pending, p)
			return
		}
		frames := vm.CaptureCallStack(0, nil)
		err := failure("runtime", append(frames, ctx.last))
		order++
		pending[p] = rejection{order, err}
	})
	return func() *Error {
		var first rejection
		for _, r := range pending {
			if first.err == nil || r.order < first.order {
				first = r
			}
		}
		return first.err
	}
}
