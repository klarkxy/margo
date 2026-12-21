package ptcworker

import (
	"context"
	"io"
	"os"
)

// Main is the child-only entry point. It owns the process descriptors.
func Main() error {
	if err := closeInherited(); err != nil {
		return err
	}
	return serve(os.Stdin, os.Stdout)
}

// serve runs only in the disposable child. The probe exercises both pipes
// without evaluating scripts or looking up any service state.
func serve(in io.Reader, out io.Writer) error {
	request, err := readFrame(in)
	if err != nil {
		return err
	}
	if request.Kind != "run" {
		return errProtocol
	}
	call := frame{Version: version, Request: request.Request, Kind: "call", Call: 1, Tool: "probe", Data: request.Data}
	if err := writeFrame(out, call); err != nil {
		return err
	}
	f, err := readFrame(in)
	if err != nil {
		return err
	}
	if f.Request != request.Request || f.Call != call.Call {
		return errProtocol
	}
	if f.Kind == "cancel" {
		return context.Canceled
	}
	if f.Kind != "result" {
		return errProtocol
	}
	if err := writeFrame(out, frame{Version: version, Request: f.Request, Kind: "done", Data: f.Data}); err != nil {
		return err
	}
	if _, err := readFrame(in); err != io.EOF {
		return errProtocol
	}
	return nil
}
