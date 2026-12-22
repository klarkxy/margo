// Package ptcworker owns the private, single-execution Margo worker protocol.
package ptcworker

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

const (
	version  = 1
	maxFrame = 1 << 20
	header   = 19 // version, kind, request and call (uint64 each), tool byte length
)

var errProtocol = errors.New("invalid PTC worker message")

// The index is the wire tag. Append new tags only within a compatible version.
var kinds = [...]string{"run", "call", "result", "cancel", "done", "state", "script_error", "budget", "read_error"}

type frame struct {
	Version       uint8
	Request, Call uint64
	Kind, Tool    string
	Data          json.RawMessage
}

func (f frame) valid() bool {
	if f.Version != version || f.Request == 0 || len(f.Tool) > 255 || !utf8.ValidString(f.Tool) {
		return false
	}
	if f.Kind == "read_error" {
		return f.Call != 0 && f.Tool == "" && len(f.Data) == 0
	}
	if f.Kind == "cancel" {
		return f.Tool == "" && len(f.Data) == 0
	}
	if !utf8.Valid(f.Data) || !json.Valid(f.Data) {
		return false
	}
	switch f.Kind {
	case "run", "done", "state", "script_error", "budget":
		return f.Call == 0 && f.Tool == ""
	case "call":
		return f.Call != 0 && f.Tool != ""
	case "result":
		return f.Call != 0 && f.Tool == ""
	}
	return false
}

func readFrame(r io.Reader) (frame, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return frame{}, err
	}
	n := binary.BigEndian.Uint32(size[:])
	if n < header || n > maxFrame {
		return frame{}, errProtocol
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return frame{}, io.ErrUnexpectedEOF
	}
	end := header + int(b[18])
	if end > len(b) || int(b[1]) >= len(kinds) {
		return frame{}, errProtocol
	}
	f := frame{Version: b[0], Kind: kinds[b[1]], Request: binary.BigEndian.Uint64(b[2:]), Call: binary.BigEndian.Uint64(b[10:]), Tool: string(b[header:end]), Data: b[end:]}
	if !f.valid() {
		return frame{}, errProtocol
	}
	return f, nil
}

func writeFrame(w io.Writer, f frame) error {
	n := header + len(f.Tool) + len(f.Data)
	if n > maxFrame || !f.valid() {
		return errProtocol
	}
	b := make([]byte, 4+n)
	binary.BigEndian.PutUint32(b, uint32(n))
	b[4] = f.Version
	for tag, k := range kinds {
		if k == f.Kind {
			b[5] = byte(tag)
			break
		}
	}
	binary.BigEndian.PutUint64(b[6:], f.Request)
	binary.BigEndian.PutUint64(b[14:], f.Call)
	b[22] = byte(len(f.Tool))
	copy(b[23:], f.Tool)
	copy(b[23+len(f.Tool):], f.Data)
	written, err := w.Write(b)
	if err == nil && written != len(b) {
		return io.ErrShortWrite
	}
	return err
}
