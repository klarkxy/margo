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

type Artifacts struct {
	Dir     string
	loggers map[string]*JSONLLogger
	mu      sync.Mutex
}

type JSONLLogger struct {
	file *os.File
	mu   sync.Mutex
}

func NewArtifacts() (*Artifacts, error) {
	cache, err := store.CacheDir()
	if err != nil {
		return nil, err
	}
	var random [4]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "logs", fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), hex.EncodeToString(random[:])))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Artifacts{Dir: dir, loggers: map[string]*JSONLLogger{}}, nil
}

func (a *Artifacts) Logger(name string) (*JSONLLogger, error) {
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
	logger := &JSONLLogger{file: file}
	a.loggers[name] = logger
	return logger, nil
}

func (a *Artifacts) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, logger := range a.loggers {
		_ = logger.file.Close()
	}
}

func (l *JSONLLogger) Log(kind string, value any) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	record := map[string]any{"type": kind, "time": time.Now().Format(time.RFC3339Nano), "value": value}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	_, _ = l.file.Write(append(data, '\n'))
}

func (a *Artifacts) WriteJSON(name string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(a.Dir, name), data, 0o600)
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
