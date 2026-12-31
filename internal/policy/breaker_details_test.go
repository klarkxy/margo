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
