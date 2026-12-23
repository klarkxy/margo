package review

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/tools"
)

type ptcExecutor interface {
	Probe(context.Context) error
	Execute(context.Context, json.RawMessage, ptcworker.Host, map[string]json.RawMessage) (ptc.Result, error)
	Reason() string
}

type PTCStatus struct {
	Requested bool   `json:"requested"`
	Enabled   bool   `json:"enabled"`
	Reason    string `json:"reason,omitempty"`
}

// PTCSession spans all model attempts of one review. Its zero value is ready to use.
type PTCSession struct {
	once     sync.Once
	executor ptcExecutor
	status   PTCStatus
}

func (o *Options) preparePTC(ctx context.Context) PTCStatus {
	if !o.PTC {
		o.executor = nil
		return PTCStatus{}
	}
	s := o.PTCSession
	if s == nil {
		s = &PTCSession{}
	}
	s.once.Do(func() {
		s.status.Requested = true
		if s.executor == nil {
			s.executor = ptcworker.NewExecutor()
		}
		if err := s.executor.Probe(ctx); err != nil {
			s.status.Reason = s.executor.Reason()
			if errors.Is(err, ptcworker.ErrBusy) {
				s.status.Reason = ptcworker.ErrBusy.Error()
			}
			if s.status.Reason == "" {
				s.status.Reason = "isolation probe failed"
			}
			s.executor = nil
			return
		}
		s.status.Enabled = true
	})
	o.executor = s.executor
	return s.status
}

func writeToolContract(write func(string), enabled bool) {
	catalog := tools.All(tools.Env{Outputs: &agent.OutputStore{}})
	if enabled {
		write("ptc")
		write(ptcworker.ExecutionVersion)
		catalog = append(catalog, &scriptTool{})
	} else {
		write("native")
	}
	for _, t := range catalog {
		write(t.Name())
		write(t.Description())
		write(string(t.Schema()))
	}
}

// Each agent owns one serial stream of script calls. Only the worker budget
// and availability are shared across the review.
type scriptTool struct {
	ptcExecutor
	tx      *agent.PTCTurn
	call    int
	finish  func(bool)
	reserve func(int, int) (func(bool), error)
}

func (*scriptTool) Name() string { return "run_code" }
func (*scriptTool) Description() string {
	return "Combine read-only queries in synchronous JavaScript. Call emit(value) to deliver JSON. Optional inputs are available as inputs."
}
func (*scriptTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","required":["code"],"properties":{"code":{"type":"string"},"inputs":{"type":"object","additionalProperties":true}},"additionalProperties":false}`)
}
func (*scriptTool) Call(context.Context, json.RawMessage) (string, error) {
	return "", errors.New("run_code requires a read host")
}
func (t *scriptTool) FinishPTCCall(accepted bool) {
	if t.finish != nil {
		t.finish(accepted)
		t.finish = nil
	}
}

func (t *scriptTool) ExecutePTC(ctx context.Context, args json.RawMessage, h ptcworker.Host) (ptc.Result, error) {
	if t.tx == nil {
		return ptc.Result{}, agent.ErrPTCTurn
	}
	t.call++
	var result ptc.Result
	finish, hint, err := t.tx.StageCall(ctx, t.call, t.reserve, func(ctx context.Context, state map[string]json.RawMessage) (ptc.Result, error) {
		var err error
		result, err = t.Execute(ctx, args, h, state)
		return result, err
	})
	t.finish = finish
	result.Missing = hint != ""
	return result, err
}

func (o Options) runAgent(ctx context.Context, cp *checkpointCoordinator, name string, client agent.Streamer, cfg agent.RunConfig, initial []llm.Part) (agent.Result, error) {
	if budget, _ := ctx.Value(budgetKey{}).(*timeBudget); budget != nil && cfg.RemainingTime == nil {
		cfg.RemainingTime = budget.remaining
	}
	if o.executor == nil {
		return agent.Run(ctx, client, cfg, initial)
	}
	quota := cp
	if cfg.OnCheckpoint == nil {
		cp = openCheckpoint(nil, o.sessionID, cfg.CheckpointModel, false)
	}
	if quota == nil {
		quota = cp
	}
	defer quota.releasePTC(name)
	tool := &scriptTool{ptcExecutor: o.executor, reserve: func(keys, bytes int) (func(bool), error) { return quota.reservePTC(name, keys, bytes) }}
	cfg.Tools = append(slices.Clip(cfg.Tools), tool)
	var accept func(context.Context, agent.TurnCheckpoint) error
	begin := func(turn int) {
		tool.call = 0
		tool.tx, accept, _ = cp.beginPTC(name, len(cfg.History), cfg.CheckpointModel, ptcworker.ExecutionVersion, turn)
	}
	begin(0)
	cfg.OnCheckpoint = func(next agent.TurnCheckpoint) {
		if accept == nil {
			return
		}
		err := accept(ctx, next)
		if err != nil && quota == cp {
			cp.releasePTC(name)
		}
		if err != nil && cfg.Logger != nil {
			cfg.Logger.Log("ptc_checkpoint_failed", map[string]any{"turn": next.CompletedTurns, "quota": errors.Is(err, agent.ErrPTCQuota)})
		}
		// A failed save leaves the durable snapshot unchanged, but the agent advances.
		begin(next.CompletedTurns + 1)
	}
	return agent.Run(ctx, client, cfg, initial)
}
