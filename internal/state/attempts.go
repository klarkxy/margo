package state

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func attemptFileName(at time.Time) string {
	return at.UTC().Format("2006-01") + ".jsonl"
}

func (s *Store) AppendAttempt(ev AttemptEvent) error {
	if ev.Ev == "" {
		return errors.New("attempt event has no ev")
	}
	if ev.ID == "" {
		return errors.New("attempt event has no id")
	}
	if ev.At.IsZero() {
		return errors.New("attempt event has zero timestamp")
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
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return statErr
	}
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	payload := data
	if info.Size() > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], info.Size()-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			payload = make([]byte, 1+len(data))
			payload[0] = '\n'
			copy(payload[1:], data)
		}
	}
	if _, err := file.Write(payload); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	closed = true
	if err := file.Close(); err != nil {
		return err
	}
	if created {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}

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
		if entry.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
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
		raw := bytes.TrimSpace(scanner.Bytes())
		if len(raw) == 0 {
			continue
		}
		var ev AttemptEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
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

func ValidAttemptID(id string) bool {
	if strings.HasPrefix(id, "legacy-") {
		digits := strings.TrimPrefix(id, "legacy-")
		if digits == "" {
			return false
		}
		for _, c := range digits {
			if c < '0' || c > '9' {
				return false
			}
		}
		return true
	}
	return validHexID(id, 21)
}

// Request IDs use the same millisecond prefix as attempts, with 8 random bytes.
func ValidRequestID(id string) bool { return validHexID(id, 29) }

func validHexID(id string, size int) bool {
	if len(id) != size {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
