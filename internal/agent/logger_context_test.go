package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/klarkxy/margo/internal/llm"
)

// contextLogger records the kinds it is asked to log.
type contextLogger struct {
	kinds []string
}

func (l *contextLogger) Log(kind string, value any) {
	l.kinds = append(l.kinds, kind)
}

// contextTool keeps the logger it finds in the context of its call.
type contextTool struct {
	logger Logger
}

func (t *contextTool) Name() string        { return "read_file" }
func (t *contextTool) Description() string { return "read_file description" }
func (t *contextTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`)
}

func (t *contextTool) Call(ctx context.Context, args json.RawMessage) (string, error) {
	t.logger = LoggerFromContext(ctx)
	return "file text", nil
}

func TestLoggerFromContext(t *testing.T) {
	if got := LoggerFromContext(context.Background()); got != nil {
		t.Fatalf("logger = %v, want nil", got)
	}
	logger := &contextLogger{}
	ctx := WithLogger(context.Background(), logger)
	if got := LoggerFromContext(ctx); got != logger {
		t.Fatalf("logger = %v, want the logger of the context", got)
	}
}

func TestRunPutsLoggerInContext(t *testing.T) {
	streamer := &fakeStreamer{responses: [][]llm.Event{
		toolEvents("read_file", `{"path": "a.go"}`),
		textEvents("done", "stop"),
	}}
	tool := &contextTool{}
	cfg := runCfg()
	cfg.Tools = []Tool{tool}
	cfg.Logger = &contextLogger{}
	if _, err := Run(context.Background(), streamer, cfg, nil); err != nil {
		t.Fatalf("run: %v", err)
	}
	if tool.logger == nil {
		t.Fatal("the tool found no logger in the context")
	}
}
