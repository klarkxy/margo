package policy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestBreakerDetails(t *testing.T) {
	now := time.Now()
	s := NewBreakerSet()
	keys := []string{"first", "second"}
	for range 3 {
		s.RecordErrorForPR(keys[0], &llm.StreamBreakerError{Drops: 2, Cause: &llm.StreamIdleError{Idle: 2 * time.Minute}}, ErrClassProviderStreamBreaker, now, "acme/app#1")
	}
	if len(s.CandidateDetails(keys, now)) != 0 {
		t.Fatal("healthy fallback")
	}
	s.RecordAuthForPR(keys[1], false, now, "acme/app#2")
	ds := s.CandidateDetails(keys, now)
	if len(ds) != 2 || ds[0].Drops != 2 || ds[0].Idle != 2*time.Minute || ds[1].HTTPStatus != 401 {
		t.Fatalf("details: %+v", ds)
	}
	s.RecordLimitForPR(keys[1], &llm.HTTPError{StatusCode: 429, Body: "private text", RetryAfter: 10 * time.Minute}, now, "acme/app#3")
	s.RecordAuth(keys[1], true, now)
	ds = s.CandidateDetails(keys, now)
	if len(ds) != 2 || ds[1].Reason != "rate_limit" || ds[1].PR != "acme/app#3" {
		t.Fatalf("rate limit: %+v", ds)
	}
	data, err := json.Marshal(ds)
	if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "first") {
		t.Fatal("unsafe details")
	}
	if len(s.CandidateDetails(keys, ds[0].Until)) != 0 {
		t.Fatal("expired detail")
	}
}

func TestBreakerSetEndpointStatuses(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	s := NewBreakerSet()
	keyA := "p1/model-a\x00deadbeef"
	keyB := "p2/model-b\x00cafebabe"

	// Healthy initially.
	st := s.EndpointStatuses([]string{keyA, keyB}, now)
	if len(st) != 2 || st[0].State != "healthy" || st[1].State != "healthy" {
		t.Fatalf("initial statuses = %+v", st)
	}

	// Open A while B stays healthy.
	for range 3 {
		s.RecordErrorForPR(keyA, &llm.HTTPError{StatusCode: 503, Body: "secret-upstream-body"}, ErrClassProviderTransient, now, "acme/app#1")
	}
	st = s.EndpointStatuses([]string{keyA, keyB}, now)
	if st[0].State != "open" || st[0].Until.IsZero() || st[0].Cause.HTTPStatus != 503 || st[1].State != "healthy" {
		t.Fatalf("open/healthy statuses = %+v", st)
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-upstream-body") || strings.Contains(string(raw), "deadbeef") {
		t.Fatalf("EndpointStatuses leaked sensitive data: %s", raw)
	}

	// Advance past cooldown -> half_open, then claim probe -> probing.
	after := st[0].Until.Add(time.Second)
	st = s.EndpointStatuses([]string{keyA}, after)
	if st[0].State != "half_open" || st[0].Probing {
		t.Fatalf("half_open status = %+v", st[0])
	}
	adm := s.AdmitEndpoint(keyA, "att-1", after)
	if !adm.Allowed || !adm.Lease.Valid() {
		t.Fatalf("expected half-open probe lease, got %+v", adm)
	}
	st = s.EndpointStatuses([]string{keyA}, after)
	if st[0].State != "probing" || !st[0].Probing {
		t.Fatalf("probing status = %+v", st[0])
	}
}
