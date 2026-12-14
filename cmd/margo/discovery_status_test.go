package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/api"
)

func TestDiscovery_T25CoverageStatus(t *testing.T) {
	var out bytes.Buffer
	now := time.Now()
	status := api.Status{Health: &api.DaemonHealth{LastSuccessfulPollAt: &now}}
	printDiscoveryCoverage(&out, status, api.WatchInventory{})
	if !strings.Contains(out.String(), "Last full coverage: unknown") || !strings.Contains(out.String(), "pending probes: unknown") {
		t.Fatal(out.String())
	}
	status.InventoryVersion = "a"
	status.Health.LastFullCoverageAt = &now
	out.Reset()
	printDiscoveryCoverage(&out, status, api.WatchInventory{InventoryVersion: "a", State: "partial", Summary: api.WatchSummary{Success: 1, Blocked: 2, RateLimited: 3, Failed: 4, NotAttempted: 5, PendingProbes: 6}})
	if !strings.Contains(out.String(), "success: 1, blocked: 2, rate limited: 3, failed: 4, not attempted: 5; pending probes: 6") {
		t.Fatal(out.String())
	}
}
