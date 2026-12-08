package service

import (
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/watch"
)

func lockedPullJSON() string {
	return strings.Replace(prJSON(1, "me", "OWNER", "aaa", false), `"draft":false`, `"draft":false,"locked":true`, 1)
}

func TestPollerLockedPullIneligibleWithoutWriteAccess(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + lockedPullJSON() + "]")
	f.svc.w.UpdateDebugState(func(st *watch.DebugState) {
		st.RepoAccess = map[string]gh.RepoAccess{"o/r": {Repo: "o/r", WriteReview: gh.AccessUndetermined, CheckedAt: f.now()}}
	})
	f.poll(t)
	pull, err := f.db.GetPull("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if pull.Eligible {
		t.Fatalf("locked pull without confirmed write access must not be eligible: %#v", pull)
	}
	f.advance(4 * time.Minute)
	f.poll(t)
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 0 {
		t.Fatalf("locked pull must not enqueue jobs: %#v", jobs)
	}
}

func TestPollerLockedPullEligibleWithWriteAccess(t *testing.T) {
	f := newFixture(t, "mine")
	f.pulls.Store("[" + lockedPullJSON() + "]")
	f.pulls.Store("[" + lockedPullJSON() + "]")
	f.graphql.Store(`{"data":{"viewer":{"login":"me"},"repository":{"nameWithOwner":"o/r","isPrivate":true,"viewerPermission":"WRITE","pullRequests":{"totalCount":1}}}}`)
	f.poll(t)
	pull, err := f.db.GetPull("o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !pull.Eligible {
		t.Fatalf("locked pull with write access stays eligible: %#v", pull)
	}
}
