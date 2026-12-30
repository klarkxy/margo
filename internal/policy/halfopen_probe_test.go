package policy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/llm"
)

func TestAdmitFirstCandidateScopedToSingleMemberDoesNotBlockPeerHalfOpen(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const (
		epA    = "p1/member-a"
		epB    = "p2/member-b"
		epGood = "p3/healthy"
	)

	// Put both member A and member B into half-open simultaneously.
	for i := range 3 {
		ts := at.Add(time.Duration(i) * time.Minute)
		set.Record(epA, ErrClassProviderTransient, ts)
		set.Record(epB, ErrClassProviderTransient, ts)
	}
	readyAt := at.Add(2*time.Minute + 5*time.Minute + time.Second)

	// Pool [epGood, epB]: admitting on healthy epGood claims NO lease and leaves epB free.
	admGood := set.AdmitFirstCandidate([]string{epGood, epB}, "att-good", readyAt)
	if !admGood.Allowed || admGood.Lease.Valid() {
		t.Fatalf("healthy first candidate should admit without probe lease: %+v", admGood)
	}
	if set.ProbeBlockedForCandidates([]string{epB}, readyAt) {
		t.Fatal("binding to healthy member must not block half-open peer B")
	}

	// Pool [epA, epB]: att-1 claims ONLY epA, leaving epB unclaimed for att-2.
	adm1 := set.AdmitFirstCandidate([]string{epA, epB}, "att-1", readyAt)
	if !adm1.Allowed || !adm1.Lease.Valid() || adm1.Lease.Endpoint != epA {
		t.Fatalf("att-1 expected probe lease on %s, got %+v", epA, adm1)
	}
	if set.ProbeBlockedForCandidates([]string{epA, epB}, readyAt) {
		t.Fatal("claiming epA must not probe-block pool when epB is still unclaimed")
	}
	if !set.IsAvailableFor(epB, "att-2", readyAt) {
		t.Fatal("epB must remain available for att-2 while att-1 probes epA")
	}

	// att-2 atomically claims ONLY epB.
	adm2 := set.AdmitFirstCandidate([]string{epA, epB}, "att-2", readyAt)
	if !adm2.Allowed || !adm2.Lease.Valid() || adm2.Lease.Endpoint != epB {
		t.Fatalf("att-2 expected probe lease on %s, got %+v", epB, adm2)
	}
	if !set.ProbeBlockedForCandidates([]string{epA, epB}, readyAt) {
		t.Fatal("pool must be probe-blocked once both half-open members have active probes")
	}
	if adm3 := set.AdmitFirstCandidate([]string{epA, epB}, "att-3", readyAt); adm3.Allowed {
		t.Fatalf("att-3 must not be admitted while both half-open members are claimed: %+v", adm3)
	}
}

func TestConcurrentAdmitEndpointGrantsExactlyOneHalfOpenProbeLease(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const ep = "p1/contended"

	for i := range 3 {
		set.Record(ep, ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	readyAt := at.Add(2*time.Minute + 5*time.Minute + time.Second)
	wantGen := set.Generation(ep)

	const racers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	var winners atomic.Int32
	leases := make([]ProbeLease, racers)
	allowed := make([]bool, racers)

	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			adm := set.AdmitEndpoint(ep, fmt.Sprintf("att-%d", idx), readyAt)
			allowed[idx] = adm.Allowed
			leases[idx] = adm.Lease
			if adm.Allowed {
				winners.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("concurrent AdmitEndpoint winners = %d, want exactly 1", got)
	}
	var won ProbeLease
	for i := range racers {
		if allowed[i] {
			won = leases[i]
		} else if leases[i].Valid() {
			t.Fatalf("rejected racer %d received non-empty lease %+v", i, leases[i])
		}
	}
	if !won.Valid() || won.Endpoint != ep || won.Generation != wantGen {
		t.Fatalf("winner lease = %+v, want endpoint=%s generation=%d", won, ep, wantGen)
	}
}

func TestValidatedTurnSuccessClearsHalfOpenAndRespectsGenerationAndAuthoritativeDeadline(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const ep = "p1/model"

	// 1. Transient half-open clears immediately on matching generation.
	for i := range 3 {
		set.Record(ep, ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	readyAt := at.Add(2*time.Minute + 5*time.Minute + time.Second)
	adm := set.AdmitEndpoint(ep, "att-1", readyAt)
	if !adm.Allowed || !adm.Lease.Valid() {
		t.Fatalf("expected half-open probe lease, got %+v", adm)
	}
	if !set.ProbeBlockedForCandidates([]string{ep}, readyAt) {
		t.Fatal("endpoint should be probe-blocked before turn validation")
	}

	// Validated turn on matching generation clears half-open and probe immediately.
	if !set.RecordValidatedTurnSuccess(ep, adm.Generation, readyAt.Add(time.Second)) {
		t.Fatal("expected RecordValidatedTurnSuccess to report availability change")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, readyAt.Add(time.Second)) {
		t.Fatal("validated turn must clear half-open probe gate")
	}
	if next := set.AdmitEndpoint(ep, "att-2", readyAt.Add(time.Second)); !next.Allowed || next.Lease.Valid() {
		t.Fatalf("recovered endpoint should admit without probe lease, got %+v", next)
	}

	// 2. Newer generation failure ignores stale validated turn success.
	failAt := readyAt.Add(2 * time.Minute)
	staleGen := set.Generation(ep)
	set.RecordLimit(ep, &llm.HTTPError{StatusCode: 403, Body: "Insufficient user balance"}, failAt)
	if set.RecordValidatedTurnSuccess(ep, staleGen, failAt.Add(time.Minute)) {
		t.Fatal("stale generation validated turn must not change breaker")
	}
	if set.IsHealthy(ep, failAt.Add(time.Minute)) {
		t.Fatal("stale validated turn must not clear newer quota breaker")
	}

	// 3. Unexpired authoritative scheduled reset must NEVER be cleared by validated turn.
	resetAt := failAt.Add(6 * time.Hour)
	schedErr := &llm.HTTPError{
		StatusCode:    429,
		RetryAfter:    6 * time.Hour,
		RetryAfterAt:  resetAt,
		ExplicitReset: true,
	}
	set.RecordLimit(ep, schedErr, failAt.Add(2*time.Minute))
	schedGen := set.Generation(ep)
	if set.RecordValidatedTurnSuccess(ep, schedGen, failAt.Add(time.Hour)) {
		t.Fatal("validated turn must not clear unexpired authoritative deadline")
	}
	if got := set.OpenUntil(ep, failAt.Add(time.Hour)); !got.Equal(resetAt) {
		t.Fatalf("authoritative deadline altered: got %v, want %v", got, resetAt)
	}

	// Once past resetAt, matching-generation validated turn closes half-open cleanly.
	postReset := resetAt.Add(time.Second)
	admPost := set.AdmitEndpoint(ep, "att-post", postReset)
	if !admPost.Allowed || !admPost.Lease.Valid() || admPost.Generation != schedGen {
		t.Fatalf("expected post-reset half-open probe lease at gen %d, got %+v", schedGen, admPost)
	}
	if !set.RecordValidatedTurnSuccess(ep, admPost.Generation, postReset.Add(time.Second)) {
		t.Fatal("post-reset validated turn should close half-open breaker")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, postReset.Add(time.Second)) || !set.IsHealthy(ep, postReset.Add(time.Second)) {
		t.Fatal("post-reset validated turn did not clear half-open state")
	}

	// 4. Validated turn does NOT clear independent auth cooldown.
	authAt := postReset.Add(time.Minute)
	set.RecordAuth(ep, false, authAt)
	authGen := set.Generation(ep)
	if set.RecordValidatedTurnSuccess(ep, authGen, authAt.Add(10*time.Second)) {
		t.Fatal("validated turn must not report clearing auth cooldown")
	}
	if got := set.OpenUntil(ep, authAt.Add(10*time.Second)); !got.Equal(authAt.Add(DefaultAuthCooldown)) {
		t.Fatalf("auth cooldown altered by validated turn: got %v, want %v", got, authAt.Add(DefaultAuthCooldown))
	}
}

func TestStaleProbeLeaseReleaseIsNoOpAcrossGenerations(t *testing.T) {
	set := NewBreakerSet()
	at := testNow
	const ep = "p1/flaky"

	for i := range 3 {
		set.Record(ep, ErrClassProviderTransient, at.Add(time.Duration(i)*time.Minute))
	}
	ready1 := at.Add(2*time.Minute + 5*time.Minute + time.Second)
	adm1 := set.AdmitEndpoint(ep, "att-1", ready1)
	if !adm1.Allowed || !adm1.Lease.Valid() {
		t.Fatalf("expected first probe lease, got %+v", adm1)
	}

	// A newer failure advances generation and opens a fresh 10m cooldown.
	set.Record(ep, ErrClassProviderTransient, ready1.Add(time.Second))
	ready2 := ready1.Add(time.Second + 10*time.Minute + time.Second)

	// Re-acquiring even with the same attemptID or a new attemptID gets a newer generation.
	adm2 := set.AdmitEndpoint(ep, "att-1", ready2)
	if !adm2.Allowed || !adm2.Lease.Valid() || adm2.Lease.Generation <= adm1.Lease.Generation {
		t.Fatalf("expected newer generation probe lease, old=%+v new=%+v", adm1.Lease, adm2.Lease)
	}

	// Stale release from older generation must be a safe no-op.
	if set.ReleaseProbeLease(adm1.Lease) {
		t.Fatal("stale generation lease release must return false")
	}
	if !set.ProbeBlockedForCandidates([]string{ep}, ready2) {
		t.Fatal("stale release cleared active newer-generation probe lease")
	}

	// Auth failure also advances generation so old auth leases cannot clear newer probes.
	authAt := ready2.Add(time.Second)
	set.RecordAuth(ep, false, authAt)
	afterAuth := authAt.Add(DefaultAuthCooldown + time.Second)
	admAuth := set.AdmitEndpoint(ep, "att-auth", afterAuth)
	if !admAuth.Allowed || !admAuth.Lease.Valid() || admAuth.Lease.Generation <= adm2.Lease.Generation {
		t.Fatalf("expected newer generation after auth failure, prev=%+v auth=%+v", adm2.Lease, admAuth.Lease)
	}
	if set.ReleaseProbeLease(adm2.Lease) {
		t.Fatal("stale pre-auth lease release must be a no-op")
	}
	if !set.ProbeBlockedForCandidates([]string{ep}, afterAuth) {
		t.Fatal("stale pre-auth lease release cleared active auth probe")
	}

	// Matching generation release succeeds cleanly without clearing unexpired authoritativeUntil.
	if !set.ReleaseProbeLease(admAuth.Lease) {
		t.Fatal("matching generation release should succeed")
	}
	if set.ProbeBlockedForCandidates([]string{ep}, afterAuth) {
		t.Fatal("released probe should no longer block next probe")
	}

	// A sub-threshold transient failure that advances generation without
	// clearing the active probe must still allow releasing that active lease.
	const epSub = "p1/subthreshold"
	set.RecordRateLimit(epSub, at, time.Minute)
	subReady := at.Add(time.Minute + time.Second)
	subAdm := set.AdmitEndpoint(epSub, "att-sub", subReady)
	if !subAdm.Allowed || !subAdm.Lease.Valid() {
		t.Fatalf("expected half-open lease on %s, got %+v", epSub, subAdm)
	}
	// Single transient failure (< threshold 3, no prior tripCooldown) bumps generation
	// without re-opening or clearing probeID/probeGen.
	set.Record(epSub, ErrClassProviderTransient, subReady.Add(time.Second))
	if set.Generation(epSub) <= subAdm.Lease.Generation {
		t.Fatal("expected sub-threshold failure to advance generation")
	}
	if !set.ReleaseProbeLease(subAdm.Lease) {
		t.Fatal("releasing active probe lease after sub-threshold generation bump should succeed")
	}
	if set.ProbeBlockedForCandidates([]string{epSub}, subReady.Add(time.Second)) {
		t.Fatal("probe lease remained stuck after release")
	}
}
