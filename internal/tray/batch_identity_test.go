package tray

import (
	"net/http"
	"slices"
	"testing"

	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/engine"
)

func TestBatchHandoffRecoversByIDOnly(t *testing.T) {
	for _, mode := range []string{"fast", "restarting", "coalesced", "other-account"} {
		t.Run(mode, func(t *testing.T) {
			a, f := batchApp()
			owner := a.identity()
			a.prs.batch = batchView{}
			f.status.HandoffID = "first"
			f.index = engine.BatchIndex{Account: owner, IDs: []string{"one", "two"}}
			for _, id := range f.index.IDs {
				f.receipts[id] = engine.BatchProgress{Account: owner, BatchID: id}
			}
			pollBatches(t, a)
			a.nextBatch(true)
			settleBatch(t, a)
			b := &a.prs.batch
			b.open = true
			if b.id != "two" || !slices.Equal(b.others, []string{"one"}) {
				t.Fatal("failed to establish a rotated selection")
			}
			gen := a.snap.generation
			if mode == "restarting" || mode == "coalesced" {
				f.status.Readiness = api.DaemonRestarting
				if _, err := a.Refresh(t.Context()); err != nil {
					t.Fatal(err)
				}
				if mode == "restarting" {
					a.drain()
					if b.open || b.tracking() || a.canAct() || a.batchOnline() || a.canCheckAccount() || !a.summary.queueUnknown {
						t.Fatal("retiring service still accepts actions or shows previous work")
					}
				}
			}
			f.status.HandoffID, f.status.Readiness = "replacement", api.DaemonReady
			// A known ID must still recover on services without discovery.
			f.indexErr = &api.Error{Status: http.StatusNotFound}
			f.receipts["two"] = engine.BatchProgress{BatchID: "two", Account: owner, Stopped: true}
			if mode == "other-account" {
				f.config.ActiveGitHubUser, f.config.Config.GitHub.User, f.inventory.Login = "bob", "bob", "bob"
				f.auth = api.GitHubAuthStatus{VerifiedLogin: "bob", ActiveUser: "bob", ConfiguredUser: "bob"}
			}
			if _, err := a.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			// The replacement is known to the poller before the UI drains.
			a.retryBatch("stop")
			if a.isBusy("batch") || a.canAct() || a.batchOnline() {
				t.Fatal("the old frame could still stop work")
			}
			settleBatch(t, a)
			if a.snap.generation == gen || b.open || b.pending.BatchID != "" || len(f.commits)+len(f.stops) != 0 {
				t.Fatal("handoff reused a preview, action or service generation")
			}
			if mode == "other-account" {
				if b.tracking() || len(b.others) != 0 || len(a.resumeBatches.IDs) != 0 || !slices.Equal(f.reads, []string{"one", "two"}) {
					t.Fatalf("recovered a foreign batch: %+v, reads=%v", b, f.reads)
				}
				return
			}
			if b.id != "two" || b.progress.BatchID != "two" || !b.progress.Stopped || !slices.Equal(b.others, []string{"one"}) ||
				!slices.Equal(f.reads, []string{"one", "two", "two"}) {
				t.Fatalf("did not verify the original selection: %+v, reads=%v", b, f.reads)
			}
			a.nextBatch(true)
			settleBatch(t, a)
			if b.progress.BatchID != "one" || !slices.Equal(b.others, []string{"two"}) {
				t.Fatal("lost the second receipt")
			}
		})
	}
}

func TestBatchQueuedIdentitySwitchFencesActions(t *testing.T) {
	for _, action := range []string{"commit", "stop"} {
		t.Run(action, func(t *testing.T) {
			a, f := batchApp()
			if action == "stop" {
				a.retryBatch("commit")
				settleBatch(t, a)
			}
			n := len(f.commits)
			f.config.ActiveGitHubUser, f.config.Config.GitHub.User, f.inventory.Login = "bob", "bob", "bob"
			f.inventory.InventoryVersion, f.status.InventoryVersion = "inv-bob", "inv-bob"
			f.auth = api.GitHubAuthStatus{ActiveUser: "bob", ConfiguredUser: "bob", VerifiedLogin: "bob"}
			f.index = engine.BatchIndex{Account: "bob", IDs: []string{"sample"}}
			f.receipts["sample"] = engine.BatchProgress{Account: "bob", BatchID: "sample"}
			if _, err := a.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			a.retryBatch(action)
			if a.isBusy("batch") || a.batchOnline() {
				t.Fatal("queued switch admitted an old-frame action")
			}
			settleBatch(t, a)
			if a.batchOnline() || a.prs.batch.tracking() || len(f.reads) > 0 || a.snap.queueStats().counts != nil {
				t.Fatal("unconfirmed account admitted receipts or current counts")
			}
			pollBatches(t, a)
			b := a.prs.batch
			if b.progress.Account != "bob" || b.open || b.pending.BatchID != "" || len(f.stops) != 0 ||
				len(f.commits) != n || !slices.Equal(f.reads, []string{"sample"}) {
				t.Fatalf("same ID inherited the old account's action: %+v", b)
			}
		})
	}
}
