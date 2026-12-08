package service

import (
	"github.com/klarkxy/margo/internal/watch"
)

type Readiness string

const (
	Starting       Readiness = "starting"
	Ready          Readiness = "ready"
	RecoveryFailed Readiness = "recovery_failed"
)

type Health struct {
	Readiness Readiness
	watch.Health
}

type PollSummary = watch.PollSummary

func (s *Service) Health() Health {
	s.mu.Lock()
	readiness := s.readiness
	s.mu.Unlock()
	return Health{Readiness: readiness, Health: s.w.Health()}
}
