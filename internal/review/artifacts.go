package review

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/store"
)

const DefaultMaxDebugFileBytes int64 = 10 << 20 // 10 MiB per debug JSONL stream

type ArtifactsOptions struct {
	Debug             bool
	MaxDebugFileBytes int64
}

type Artifacts struct {
	Dir               string
	Debug             bool
	maxDebugFileBytes int64
	loggers           map[string]*JSONLLogger
	releaseActive     func()
	mu                sync.Mutex
}

type JSONLLogger struct {
	file      *os.File
	maxBytes  int64
	written   int64
	truncated bool
	mu        sync.Mutex
}

func NewArtifacts() (*Artifacts, error) {
	return NewArtifactsWithOptions(ArtifactsOptions{})
}

func NewArtifactsWithOptions(opts ArtifactsOptions) (*Artifacts, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, err
	}
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	logsRoot := filepath.Join(cache, "logs")
	if err := os.MkdirAll(logsRoot, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(logsRoot, 0o700)
	dir := filepath.Join(logsRoot, fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(random[:])))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	maxBytes := opts.MaxDebugFileBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDebugFileBytes
	}
	releaseActive := store.AcquireLogDir(dir)
	return &Artifacts{
		Dir:               dir,
		Debug:             opts.Debug,
		maxDebugFileBytes: maxBytes,
		loggers:           map[string]*JSONLLogger{},
		releaseActive:     releaseActive,
	}, nil
}

func (a *Artifacts) Logger(name string) (*JSONLLogger, error) {
	if a == nil || !a.Debug {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if logger, ok := a.loggers[name]; ok {
		return logger, nil
	}
	path := filepath.Join(a.Dir, name+".jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	maxBytes := a.maxDebugFileBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDebugFileBytes
	}
	logger := &JSONLLogger{file: file, maxBytes: maxBytes}
	a.loggers[name] = logger
	return logger, nil
}

func (a *Artifacts) Close() {
	if a == nil {
		return
	}
	a.mu.Lock()
	for _, logger := range a.loggers {
		_ = logger.file.Close()
	}
	release := a.releaseActive
	a.releaseActive = nil
	a.mu.Unlock()
	if release != nil {
		release()
	}
}

func (l *JSONLLogger) Log(kind string, value any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.truncated {
		return
	}
	record := map[string]any{"type": kind, "time": time.Now().Format(time.RFC3339Nano), "value": value}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	data = append(data, '\n')
	if l.maxBytes > 0 && l.written+int64(len(data)) > l.maxBytes {
		l.truncated = true
		marker, merr := json.Marshal(map[string]any{
			"type": "truncated",
			"time": time.Now().Format(time.RFC3339Nano),
			"value": map[string]any{
				"reason":    "max_debug_file_bytes reached",
				"max_bytes": l.maxBytes,
			},
		})
		if merr == nil {
			_, _ = l.file.Write(append(marker, '\n'))
		}
		return
	}
	n, _ := l.file.Write(data)
	l.written += int64(n)
}

func (a *Artifacts) WriteJSON(name string, value any) error {
	if a == nil {
		return nil
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(a.Dir, name), data, 0o600)
}

// WriteDebugJSON writes JSON artifacts only when debug logging is explicitly enabled.
func (a *Artifacts) WriteDebugJSON(name string, value any) error {
	if a == nil || !a.Debug {
		return nil
	}
	return a.WriteJSON(name, value)
}

type AgentUsage struct {
	Usage           llm.Usage `json:"usage"`
	CacheHitRate    float64   `json:"cache_hit_rate"`
	ReasoningTokens int       `json:"reasoning_tokens,omitempty"`
	ReasoningShare  float64   `json:"reasoning_share,omitempty"`
}

type UsageReport struct {
	Agents          map[string]AgentUsage `json:"agents"`
	Total           llm.Usage             `json:"total"`
	CacheHitRate    float64               `json:"cache_hit_rate"`
	ReasoningTokens int                   `json:"reasoning_tokens,omitempty"`
	ReasoningShare  float64               `json:"reasoning_share,omitempty"`
}
