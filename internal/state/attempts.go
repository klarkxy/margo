package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func attemptFileName(at time.Time) string {
	return at.UTC().Format("2006-01") + ".jsonl"
}

// AppendAttempt appends one event to the monthly JSONL shard selected by the
// event time in UTC. A truncated final line left by an interrupted write is
// terminated first, so the new event always starts on its own line.
func (s *Store) AppendAttempt(ev AttemptEvent) error {
	if ev.Ev == "" {
		return errors.New("attempt event has no ev")
	}
	if ev.ID == "" {
		return errors.New("attempt event has no id")
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	dir := filepath.Join(s.dir, "attempts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, attemptFileName(ev.At))
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.Size() > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				return err
			}
		}
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	return file.Sync()
}

// ScanAttempts reads every attempt event in file and line order. Lines that
// fail to parse, including a truncated final line, are recorded in the
// report and skipped; only IO errors and fn errors abort the scan. The store
// mutex is held while fn runs, so fn must not call methods on the same Store.
func (s *Store) ScanAttempts(fn func(AttemptEvent) error) (ScanReport, error) {
	start := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var report ScanReport
	dir := filepath.Join(s.dir, "attempts")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		report.Duration = time.Since(start)
		return report, nil
	}
	if err != nil {
		return report, err
	}
	names := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".tmp") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := s.scanAttemptFile(dir, name, fn, &report); err != nil {
			report.Duration = time.Since(start)
			return report, err
		}
		report.Files++
	}
	report.Duration = time.Since(start)
	return report, nil
}

func (s *Store) scanAttemptFile(dir, name string, fn func(AttemptEvent) error, report *ScanReport) error {
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	line := 0
	for scanner.Scan() {
		line++
		var ev AttemptEvent
		if err := json.Unmarshal(scanner.Bytes(), &ev); err != nil {
			report.Skipped = append(report.Skipped, SkippedLine{File: name, Line: line, Reason: err.Error()})
			continue
		}
		report.Events++
		if err := fn(ev); err != nil {
			return err
		}
	}
	return scanner.Err()
}
