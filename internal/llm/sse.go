package llm

import (
	"bufio"
	"io"
	"strings"
)

type sseMessage struct {
	Event string
	Data  string
}

type sseResult struct {
	Message   sseMessage
	Err       error
	Keepalive bool
}

func sseMessages(r io.Reader, stop <-chan struct{}) <-chan sseResult {
	out := make(chan sseResult, 8)
	go func() {
		defer close(out)
		// Closing the response body unblocks a read, but not a send to
		// a full queue after the consumer has already returned.
		send := func(result sseResult) bool {
			select {
			case out <- result:
				return true
			case <-stop:
				return false
			}
		}
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
		var event string
		var data []string
		flush := func() bool {
			if len(data) == 0 && event == "" {
				return true
			}
			ok := send(sseResult{Message: sseMessage{Event: event, Data: strings.Join(data, "\n")}})
			event = ""
			clear(data)
			data = data[:0]
			return ok
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				if !flush() {
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				if !send(sseResult{Keepalive: true}) {
					return
				}
				continue
			}
			if strings.HasPrefix(line, "event:") {
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
				continue
			}
			if strings.HasPrefix(line, "data:") {
				d := strings.TrimPrefix(line, "data:")
				d = strings.TrimPrefix(d, " ")
				data = append(data, d)
			}
		}
		if !flush() {
			return
		}
		if err := sc.Err(); err != nil {
			send(sseResult{Err: err})
		}
	}()
	return out
}
