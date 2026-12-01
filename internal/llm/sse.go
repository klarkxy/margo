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

func sseMessages(r io.Reader) <-chan sseResult {
	out := make(chan sseResult, 8)
	go func() {
		defer close(out)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 32*1024*1024)
		var event string
		var data []string
		flush := func() bool {
			if len(data) == 0 && event == "" {
				return true
			}
			out <- sseResult{Message: sseMessage{Event: event, Data: strings.Join(data, "\n")}}
			event = ""
			data = nil
			return true
		}
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				flush()
				continue
			}
			if strings.HasPrefix(line, ":") {
				out <- sseResult{Keepalive: true}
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
		if len(data) != 0 || event != "" {
			flush()
		}
		if err := sc.Err(); err != nil {
			out <- sseResult{Err: err}
		}
	}()
	return out
}
