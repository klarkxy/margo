package ptcworker

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"github.com/klarkxy/margo/internal/ptc"
)

// Main is the child-only entry point. It owns the process descriptors.
func Main() error {
	if err := closeInherited(); err != nil {
		return err
	}
	return serve(os.Stdin, os.Stdout)
}

// Requests without code retain the original transport probe.
func serve(in io.Reader, out io.Writer) error {
	request, err := readFrame(in)
	if err != nil {
		return err
	}
	if request.Kind != "run" {
		return errProtocol
	}
	var script scriptRequest
	if json.Unmarshal(request.Data, &script) == nil && script.Code != nil {
		return serveScript(in, out, request.Request, script)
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

func serveScript(in io.Reader, out io.Writer, id uint64, req scriptRequest) error {
	var seq uint64
	var transport error
	call := func(name string, args json.RawMessage) (json.RawMessage, error) {
		if transport != nil {
			return nil, transport
		}
		if len(args)+len(name)+header > maxFrame {
			return nil, ptc.ErrBudget
		}
		seq++
		transport = writeFrame(out, frame{Version: version, Request: id, Kind: "call", Call: seq, Tool: name, Data: args})
		if transport != nil {
			return nil, transport
		}
		var reply frame
		reply, transport = readFrame(in)
		if transport != nil {
			return nil, transport
		}
		if reply.Request == id && reply.Call == seq && reply.Kind == "read_error" && ptc.IsReadTool(name) {
			return nil, errReadFailed
		}
		if reply.Request != id || reply.Call != seq || reply.Kind != "result" {
			transport = errProtocol
			return nil, transport
		}
		return reply.Data, nil
	}
	result, failure := ptc.RunBatchState(ptc.Request{Code: *req.Code, Inputs: req.Inputs}, call, call, req.State)
	if transport != nil {
		return transport
	}
	f := frame{Version: version, Request: id, Kind: "done"}
	if failure != nil {
		f.Kind = "script_error"
		if failure.Kind == "limit" || failure.Kind == "budget" {
			f.Kind = "budget"
		}
		f.Data, _ = json.Marshal(failure)
	} else {
		for _, v := range result.Stores {
			if err := writeFrame(out, frame{Version: version, Request: id, Kind: "state", Data: v}); err != nil {
				return err
			}
		}
		data, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if len(data) > maxFrame-header {
			f.Kind = "budget"
			data = []byte(`{}`)
		}
		f.Data = data
	}
	if err := writeFrame(out, f); err != nil {
		return err
	}
	if _, err := readFrame(in); err != io.EOF {
		return errProtocol
	}
	return nil
}
